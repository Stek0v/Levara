package store

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stek0v/levara/pkg/embcontract"
	"golang.org/x/sync/singleflight"
)

// ErrDimMismatch is returned by Search when the query vector's dimension
// differs from the collection's. Callers (consolidate, recall) use errors.Is
// to distinguish a genuine embed-incompatible collection from other failures
// and surface it instead of degrading to a silent empty result.
var ErrDimMismatch = errors.New("query dimension mismatch")

// ErrCollectionNotFound identifies operations against a missing collection.
var ErrCollectionNotFound = errors.New("collection not found")

// ErrRecordNotFound identifies operations against a missing record.
var ErrRecordNotFound = errors.New("record not found")

type classifiedError struct {
	cause   error
	message string
}

func (e classifiedError) Error() string { return e.message }
func (e classifiedError) Unwrap() error { return e.cause }

func classifyError(cause error, format string, args ...any) error {
	return classifiedError{cause: cause, message: fmt.Sprintf(format, args...)}
}

// ErrEmbeddingContractMismatch is returned when a write carries an embedding
// version that differs from the target collection's vector-space contract.
var ErrEmbeddingContractMismatch = errors.New("embedding contract mismatch")

const (
	EmbeddingVersionMetaKey  = embcontract.MetadataVersionKey
	EmbeddingContractMetaKey = embcontract.MetadataContractKey
)

type EmbeddingContract = embcontract.Contract

// CollectionMeta stores metadata about a collection's embedding configuration.
// Persisted as collection_meta.json in each collection directory.
type CollectionMeta struct {
	Name              string             `json:"name"`
	EmbeddingModel    string             `json:"embedding_model"`
	EmbeddingDim      int                `json:"embedding_dim"`
	DistanceMetric    string             `json:"distance_metric"` // cosine, l2, dot
	EmbeddingVersion  string             `json:"embedding_version,omitempty"`
	EmbeddingContract *EmbeddingContract `json:"embedding_contract,omitempty"`
	Domain            string             `json:"domain,omitempty"` // optional domain tag for routing (e.g., "medical", "scientific", "legal")
	ArchivedFrom      string             `json:"archived_from,omitempty"`
	ArchiveReason     string             `json:"archive_reason,omitempty"`
	RetentionUntil    string             `json:"retention_until,omitempty"`
	RecordCount       int                `json:"record_count"`
	CreatedAt         string             `json:"created_at"`
	UpdatedAt         string             `json:"updated_at"`
}

const collectionMetaFile = "collection_meta.json"

// validateCollectionName keeps collection identifiers as a single safe path
// component. Collection names are persisted as directories directly below the
// manager root, so separators, traversal components, absolute paths, and NUL
// bytes are never valid identifiers.
func validateCollectionName(name string) error {
	if name == "" {
		return fmt.Errorf("collection name must be non-empty")
	}
	if name == "." || name == ".." || filepath.IsAbs(name) || strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid collection name: %q", name)
	}
	return nil
}

func safeCollectionDir(basePath, name string) (string, error) {
	if err := validateCollectionName(name); err != nil {
		return "", err
	}
	root, err := filepath.Abs(basePath)
	if err != nil {
		return "", fmt.Errorf("resolve collections root: %w", err)
	}
	target, err := filepath.Abs(filepath.Join(root, name))
	if err != nil {
		return "", fmt.Errorf("resolve collection path: %w", err)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("collection path escapes root: %q", name)
	}
	return target, nil
}

func loadCollectionMeta(colDir string) (*CollectionMeta, error) {
	path := filepath.Join(colDir, collectionMetaFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var meta CollectionMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func saveCollectionMeta(colDir string, meta *CollectionMeta) error {
	meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(colDir, collectionMetaFile), data, 0644)
}

// CollectionManager manages multiple Levara instances, one per collection.
// Each collection has its own HNSW index, WAL, Arena, and DiskStore.
type CollectionManager struct {
	filterSearch           func(string, []VectroRecord) ([]VectroRecord, error)
	serializedMemoryWrites bool

	mu            sync.RWMutex
	collections   map[string]*Levara
	metas         map[string]*CollectionMeta
	dim           int
	basePath      string
	hnswCfg       HNSWConfig
	hnswSnapshots bool
	lazy          *lazyState
	// defaultModel is stamped onto collections auto-created via the lazy
	// Insert -> getOrCreate path so they don't end up with an empty
	// embedding_model (findings P2.1). Set from the server's EMBEDDING_MODEL.
	defaultModel    string
	defaultContract EmbeddingContract
	afterInsertHook func(collection, id string, meta any)
	searchGroup     singleflight.Group
}

// CollectionManagerOptions controls optional storage accelerators. HNSW
// snapshots are disabled by default so existing callers retain WAL rebuild
// behavior until they explicitly opt in.
type CollectionManagerOptions struct {
	HNSWSnapshots          bool
	Lazy                   bool
	SerializedMemoryWrites bool // Personal uses one SQLite writer for memory sidecars
}

// NewCollectionManager creates a manager for named collections.
// Existing collections are loaded from disk on startup.
// An optional HNSWConfig can be provided; DefaultHNSWConfig() is used otherwise.
func NewCollectionManager(dim int, basePath string, cfg ...HNSWConfig) (*CollectionManager, error) {
	return NewCollectionManagerWithOptions(dim, basePath, CollectionManagerOptions{}, cfg...)
}

// NewCollectionManagerWithOptions creates a collection manager with explicit
// opt-in storage behavior.
func NewCollectionManagerWithOptions(dim int, basePath string, options CollectionManagerOptions, cfg ...HNSWConfig) (*CollectionManager, error) {
	hnswCfg := DefaultHNSWConfig()
	if len(cfg) > 0 {
		hnswCfg = cfg[0]
	}

	collectionsDir := filepath.Join(basePath, "collections")
	if err := os.MkdirAll(collectionsDir, 0755); err != nil {
		return nil, fmt.Errorf("create collections dir: %w", err)
	}

	cm := &CollectionManager{
		collections:            make(map[string]*Levara),
		metas:                  make(map[string]*CollectionMeta),
		dim:                    dim,
		basePath:               collectionsDir,
		hnswCfg:                hnswCfg,
		hnswSnapshots:          options.HNSWSnapshots,
		serializedMemoryWrites: options.SerializedMemoryWrites,
	}

	if options.Lazy {
		cm.lazy = &lazyState{lastUse: make(map[string]*atomic.Int64)}
	}
	// Load existing collections from disk
	entries, err := os.ReadDir(collectionsDir)
	if err != nil {
		return nil, fmt.Errorf("read collections dir: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			name := e.Name()
			colDir := filepath.Join(collectionsDir, name)

			// Determine dimension: from meta.json if exists, otherwise global default
			colDim := dim
			meta, metaErr := loadCollectionMeta(colDir)
			if options.Lazy {
				if metaErr != nil {
					return nil, fmt.Errorf("read metadata for %q: %w", name, metaErr)
				}
				if meta.Name != name || meta.EmbeddingDim <= 0 || meta.EmbeddingDim > PageSizeBytes/4 {
					return nil, fmt.Errorf("invalid metadata for collection %q", name)
				}
				ensureCollectionContract(meta)
				cm.collections[name] = nil
				cm.metas[name] = meta
				continue
			}
			if metaErr == nil && meta.EmbeddingDim > 0 {
				colDim = meta.EmbeddingDim
			}

			dbPath := filepath.Join(colDir, "meta.bin")
			db, err := cm.openCollection(colDim, dbPath)
			if err != nil {
				fmt.Printf("WARNING: failed to load collection %q (dim=%d): %v\n", name, colDim, err)
				continue
			}
			cm.collections[name] = db

			// Create metadata for legacy collections (no meta.json)
			if metaErr != nil {
				meta = &CollectionMeta{
					Name:           name,
					EmbeddingDim:   colDim,
					DistanceMetric: "cosine",
					RecordCount:    len(db.index),
					CreatedAt:      time.Now().UTC().Format(time.RFC3339),
				}
				_ = saveCollectionMeta(colDir, meta)
			} else {
				ensureCollectionContract(meta)
			}
			meta.RecordCount = len(db.index)
			cm.metas[name] = meta

			fmt.Printf("Loaded collection %q (%d records, dim=%d, model=%s)\n",
				name, len(db.index), meta.EmbeddingDim, meta.EmbeddingModel)
		}
	}

	// Startup validation summary
	dimCounts := make(map[int]int)
	modelCounts := make(map[string]int)
	var warnings []string
	for name, meta := range cm.metas {
		dimCounts[meta.EmbeddingDim]++
		if meta.EmbeddingModel != "" {
			modelCounts[meta.EmbeddingModel]++
		} else {
			modelCounts["(unknown)"]++
		}
		if meta.EmbeddingDim != dim && meta.EmbeddingDim > 0 {
			warnings = append(warnings, fmt.Sprintf("  %s: dim=%d (server=%d)", name, meta.EmbeddingDim, dim))
		}
	}
	if len(cm.metas) > 0 {
		fmt.Printf("Collection summary: %d collections registered\n", len(cm.metas))
		for d, n := range dimCounts {
			fmt.Printf("  dim=%d: %d collections\n", d, n)
		}
		for m, n := range modelCounts {
			fmt.Printf("  model=%s: %d collections\n", m, n)
		}
		if len(warnings) > 0 {
			fmt.Printf("WARNING: %d collections have non-default dimensions:\n", len(warnings))
			for _, w := range warnings {
				fmt.Println(w)
			}
		}
	}

	return cm, nil
}

const hnswSnapshotFilename = "hnsw.snapshot"

func (cm *CollectionManager) openCollection(dim int, dbPath string) (*Levara, error) {
	if !cm.hnswSnapshots {
		return NewLevara(dim, dbPath, cm.hnswCfg)
	}
	snapshotPath := filepath.Join(filepath.Dir(dbPath), hnswSnapshotFilename)
	if _, err := os.Lstat(snapshotPath); errors.Is(err, os.ErrNotExist) {
		return cm.rebuildAndPublishSnapshot(dim, dbPath, snapshotPath)
	} else if err != nil {
		return nil, err
	}
	db, used, err := openV3SnapshotOrRebuild(dim, dbPath, snapshotPath, true, cm.hnswCfg)
	if err != nil {
		return nil, err
	}
	if !used {
		cm.publishSnapshotBestEffort(db, snapshotPath)
	} else if cm.lazy != nil && db.wal.snapshotPrefix < db.walCheckpointBaseline {
		// Short sessions can close before idle eviction. Cover a substantial
		// replayed tail once, while this handle is still private.
		if err := publishWALSnapshot(db, snapshotPath, true); err != nil {
			fmt.Printf("WARNING: failed to refresh HNSW snapshot %q: %v\n", snapshotPath, err)
		}
	}
	return db, nil
}

func (cm *CollectionManager) rebuildAndPublishSnapshot(dim int, dbPath, snapshotPath string) (*Levara, error) {
	db, err := NewLevara(dim, dbPath, cm.hnswCfg)
	if err != nil {
		return nil, err
	}
	if cm.lazy != nil && db.walCheckpointBaseline == 0 {
		// Match the small pages used on reopening an empty snapshot.
		// Set the stride only before the first arena offset exists.
		db.arena.vectorsPerPage = min(db.arena.vectorsPerPage, 256)
	}
	cm.publishSnapshotBestEffort(db, snapshotPath)
	return db, nil
}

func (cm *CollectionManager) publishSnapshotBestEffort(db *Levara, snapshotPath string) {
	err := publishWALSnapshot(db, snapshotPath, false)
	if err != nil {
		fmt.Printf("WARNING: failed to publish HNSW snapshot %q: %v\n", snapshotPath, err)
	}
}

// SetDefaultModel sets the embedding model stamped onto collections created
// through the lazy auto-create path (Create / getOrCreate). Wired from the
// server's EMBEDDING_MODEL after construction so sidecar collections born from
// a memory write carry their embedder instead of an empty string (P2.1).
func (cm *CollectionManager) SetDefaultModel(model string) {
	cm.mu.Lock()
	cm.defaultModel = model
	cm.mu.Unlock()
}

// SetDefaultEmbeddingContract sets the vector-space contract stamped onto
// lazily-created collections and records.
func (cm *CollectionManager) SetDefaultEmbeddingContract(contract EmbeddingContract) {
	cm.mu.Lock()
	cm.defaultContract = contract.Normalized()
	cm.mu.Unlock()
}

// SetAfterInsertHook registers a best-effort callback invoked after successful
// collection writes. The hook runs outside CollectionManager locks and must not
// mutate source records. It is used for temporary embedding migration
// dual-write windows while a shadow ANN index catches up to live traffic.
func (cm *CollectionManager) SetAfterInsertHook(hook func(collection, id string, meta any)) {
	cm.mu.Lock()
	cm.afterInsertHook = hook
	cm.mu.Unlock()
}

func (cm *CollectionManager) afterInsert(collection, id string, meta any) {
	cm.mu.RLock()
	hook := cm.afterInsertHook
	cm.mu.RUnlock()
	if hook != nil {
		hook(collection, id, meta)
	}
}

// Create creates a new collection. Returns error if it already exists.
// It stamps the manager's configured default embedding model so lazily
// auto-created collections don't end up with empty embedder metadata (P2.1).
func (cm *CollectionManager) Create(name string) error {
	cm.mu.RLock()
	model := cm.defaultModel
	cm.mu.RUnlock()
	return cm.CreateWithMeta(name, model, "")
}

// CreateWithMeta creates a collection with embedding model metadata.
func (cm *CollectionManager) CreateWithMeta(name, embeddingModel, distanceMetric string) error {
	return cm.CreateWithDim(name, cm.dim, embeddingModel, distanceMetric)
}

// CreateWithDim creates a collection with a specific dimension (can differ from global default).
func (cm *CollectionManager) CreateWithDim(name string, dim int, embeddingModel, distanceMetric string) error {
	return cm.createWithDim(name, dim, embeddingModel, distanceMetric, nil)
}

// CreateWithContract creates a destination in the requested space or accepts an
// existing one with exactly that contract. It never relabels existing vectors.
func (cm *CollectionManager) CreateWithContract(name string, contract EmbeddingContract) error {
	contract = contract.Normalized()
	if contract.Empty() || contract.Dim <= 0 {
		return fmt.Errorf("%w: collection %q requires an encoder and dimension", ErrEmbeddingContractMismatch, name)
	}
	return cm.createWithDim(name, contract.Dim, contract.Encoder, contract.Metric, &contract)
}

func (cm *CollectionManager) createWithDim(name string, dim int, embeddingModel, distanceMetric string, exact *EmbeddingContract) error {
	colDir, err := safeCollectionDir(cm.basePath, name)
	if err != nil {
		return err
	}
	cm.lockStorage()
	defer cm.unlockStorage()

	if cm.lazy != nil && cm.lazy.closed {
		return os.ErrClosed
	}
	if _, exists := cm.collections[name]; exists {
		if exact != nil {
			m := cm.metas[name]
			version := exact.Fingerprint()
			if m == nil || m.EmbeddingModel != exact.Encoder || m.EmbeddingDim != exact.Dim ||
				!strings.EqualFold(m.DistanceMetric, exact.Metric) || m.EmbeddingVersion != version ||
				m.EmbeddingContract == nil || m.EmbeddingContract.Fingerprint() != version {
				return fmt.Errorf("%w: collection %q already exists in another embedding space", ErrEmbeddingContractMismatch, name)
			}
		}
		return nil
	}

	if dim <= 0 {
		dim = cm.dim
		if embeddingModel == "" {
			embeddingModel = cm.defaultModel
		}
	}

	mkdir := os.MkdirAll
	if cm.lazy != nil {
		mkdir = os.Mkdir
	}
	if err := mkdir(colDir, 0755); err != nil {
		return fmt.Errorf("create collection dir: %w", err)
	}

	dbPath := filepath.Join(colDir, "meta.bin")
	db, err := cm.openCollection(dim, dbPath)
	if err != nil {
		return fmt.Errorf("create collection %q: %w", name, err)
	}

	if distanceMetric == "" {
		distanceMetric = "cosine"
	}
	contract := cm.resolveEmbeddingContractLocked(embeddingModel, dim, distanceMetric)
	if exact != nil {
		contract = *exact
	}
	meta := &CollectionMeta{
		Name:           name,
		EmbeddingModel: embeddingModel,
		EmbeddingDim:   dim,
		DistanceMetric: distanceMetric,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	if !contract.Empty() {
		meta.EmbeddingVersion = contract.Fingerprint()
		meta.EmbeddingContract = &contract
	}
	if err := saveCollectionMeta(colDir, meta); (cm.lazy != nil || exact != nil) && err != nil {
		_ = db.Close()
		return fmt.Errorf("save collection contract: %w", err)
	}
	cm.collections[name] = db
	cm.metas[name] = meta
	cm.trackLocked(name)

	return nil
}

// ResolveEmbeddingContract uses the same configured contract as collection creation.
func (cm *CollectionManager) ResolveEmbeddingContract(model string, dim int, metric string) EmbeddingContract {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return cm.resolveEmbeddingContractLocked(model, dim, metric)
}

func (cm *CollectionManager) resolveEmbeddingContractLocked(model string, dim int, metric string) EmbeddingContract {
	if metric == "" {
		metric = "cosine"
	}
	contract := cm.defaultContract
	if contract.Empty() || contract.Encoder != model || contract.Dim != dim || contract.Metric != strings.ToLower(metric) {
		contract = embcontract.FromEnv(model, dim, metric)
	}
	return contract.Normalized()
}

// Drop removes a collection and its data from disk.
func (cm *CollectionManager) Drop(name string) error {
	colDir, err := safeCollectionDir(cm.basePath, name)
	if err != nil {
		return err
	}
	cm.lockStorage()
	defer cm.unlockStorage()

	db, exists := cm.collections[name]
	if !exists {
		return fmt.Errorf("collection %q not found", name)
	}

	if db != nil {
		err = db.Close()
		if cm.lazy != nil {
			delete(cm.lazy.lastUse, name)
			cm.collections[name] = nil
			if err != nil {
				return err
			}
		}
	}
	delete(cm.collections, name)
	delete(cm.metas, name)

	return os.RemoveAll(colDir)
}

// Rename atomically renames a collection on disk. The collection is briefly
// closed during the rename — readers/writers calling Get/Insert against the
// old name during this window will see "not found" (the maps are updated
// only after the on-disk rename + reopen succeeds). Used by the
// blue-green embed-model migration (see docs/deployment.md
// Phase 4.5) where the shadow collection is promoted to the live name
// in a sub-second window.
func (cm *CollectionManager) Rename(oldName, newName string) error {
	if oldName == newName {
		return fmt.Errorf("source and target names are identical: %q", oldName)
	}
	oldDir, err := safeCollectionDir(cm.basePath, oldName)
	if err != nil {
		return err
	}
	newDir, err := safeCollectionDir(cm.basePath, newName)
	if err != nil {
		return err
	}

	cm.lockStorage()
	defer cm.unlockStorage()

	db, exists := cm.collections[oldName]
	if !exists {
		return fmt.Errorf("collection %q not found", oldName)
	}
	if _, taken := cm.collections[newName]; taken {
		return fmt.Errorf("target collection %q already exists", newName)
	}

	// Belt-and-braces: if the target directory exists on disk but isn't in
	// our in-memory map, we'd happily clobber it with os.Rename. Refuse.
	if _, err := os.Stat(newDir); err == nil {
		return fmt.Errorf("target collection directory %q already exists on disk", newName)
	}

	// Close the live db to release WAL/disk file handles before renaming
	// the directory. If reopen fails after rename, we restore the original
	// state by renaming back — best-effort, since a failure here means the
	// on-disk layout no longer matches the in-memory map.
	if cm.lazy != nil {
		db, err = cm.openLocked(oldName)
		if err != nil {
			return err
		}
		delete(cm.lazy.lastUse, oldName)
	}
	if err := db.Close(); err != nil {
		if cm.lazy != nil {
			cm.collections[oldName] = nil
		}
		return fmt.Errorf("close source for rename: %w", err)
	}
	delete(cm.collections, oldName)

	if err := os.Rename(oldDir, newDir); err != nil {
		// Try to reopen the source under its old name so the manager isn't
		// left with a dangling entry. If this fails too, the caller has a
		// real on-disk problem and needs to restart.
		dbPath := filepath.Join(oldDir, "meta.bin")
		if reopened, rErr := cm.openCollection(db.dim, dbPath); rErr == nil {
			cm.collections[oldName] = reopened
			cm.trackLocked(oldName)
		} else if cm.lazy != nil {
			cm.collections[oldName] = nil
		}
		return fmt.Errorf("rename %q→%q on disk: %w", oldName, newName, err)
	}

	newDbPath := filepath.Join(newDir, "meta.bin")
	reopened, err := cm.openCollection(db.dim, newDbPath)
	if err != nil {
		// Roll back the directory rename. If THAT fails, the collection is
		// stranded under the new on-disk name but absent from the map —
		// the operator will need to restart Levara so NewCollectionManager
		// re-discovers it.
		_ = os.Rename(newDir, oldDir)
		if cm.lazy != nil {
			cm.collections[oldName] = nil
		}
		return fmt.Errorf("reopen %q after rename: %w", newName, err)
	}
	cm.collections[newName] = reopened
	cm.trackLocked(newName)

	// Update meta to reflect the new name. Old meta is removed from the
	// map; the on-disk meta file is re-saved under the new directory.
	if m, ok := cm.metas[oldName]; ok {
		m.Name = newName
		cm.metas[newName] = m
		_ = saveCollectionMeta(newDir, m)
	}
	delete(cm.metas, oldName)

	return nil
}

// List returns sorted collection names.
func (cm *CollectionManager) List() []string {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	names := make([]string, 0, len(cm.collections))
	for name := range cm.collections {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ListByDomain returns collections matching a domain tag. Empty domain returns all.
func (cm *CollectionManager) ListByDomain(domain string) []string {
	if domain == "" {
		return cm.List()
	}
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	domain = strings.ToLower(domain)
	var names []string
	for name := range cm.collections {
		if m, ok := cm.metas[name]; ok && strings.ToLower(m.Domain) == domain {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if names == nil {
		return []string{}
	}
	return names
}

// SetDomain updates the domain tag for a collection.
func (cm *CollectionManager) SetDomain(name, domain string) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if m, ok := cm.metas[name]; ok {
		m.Domain = domain
		if colDir, err := safeCollectionDir(cm.basePath, name); err == nil {
			_ = saveCollectionMeta(colDir, m)
		}
	}
}

// Has checks if a collection exists.
func (cm *CollectionManager) Has(name string) bool {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	_, exists := cm.collections[name]
	return exists
}

// Get returns the Levara instance for a collection.
// Raw handles have no release signal and therefore disable idle eviction.
// Use Acquire for short-lived access.
func (cm *CollectionManager) Get(name string) (*Levara, error) {
	if cm.lazy != nil {
		cm.lockStorage()
		defer cm.unlockStorage()
		db, err := cm.openLocked(name)
		if err == nil {
			delete(cm.lazy.lastUse, name)
		}
		return db, err
	}
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	db, exists := cm.collections[name]
	if !exists {
		return nil, classifyError(ErrCollectionNotFound, "collection %q not found", name)
	}
	return db, nil
}

func (cm *CollectionManager) acquireOrCreate(name string) (*Levara, func(), error) {
	if !cm.Has(name) {
		if err := cm.Create(name); err != nil {
			return nil, nil, err
		}
	}
	return cm.Acquire(name)
}

// GetOrCreateWithDim returns existing collection or creates it with specific dim.
func (cm *CollectionManager) GetOrCreateWithDim(name string, dim int, model string) (*Levara, error) {
	if cm.Has(name) {
		return cm.Get(name)
	}

	if err := cm.CreateWithDim(name, dim, model, "cosine"); err != nil {
		return nil, err
	}
	return cm.Get(name)
}

// Dim returns the dimension of a specific collection (or global default).
func (cm *CollectionManager) Dim(name string) int {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	if meta, ok := cm.metas[name]; ok && meta.EmbeddingDim > 0 {
		return meta.EmbeddingDim
	}
	return cm.dim
}

// DefaultDim returns the global default dimension.
func (cm *CollectionManager) DefaultDim() int {
	return cm.dim
}

// Insert inserts a record into a collection (auto-creates if not exists).
// Validates vector dimension against collection metadata before insert.
func (cm *CollectionManager) Insert(collection, id string, vec []float32, meta interface{}) error {
	return cm.InsertWithVersion(collection, id, vec, meta, "")
}

// InsertWithVersion checks the actual producer's contract even for legacy
// metadata shapes (such as mem0 strings) that cannot store a version field.
func (cm *CollectionManager) InsertWithVersion(collection, id string, vec []float32, meta any, version string) error {
	hook, err := cm.InsertDeferredHookWithVersion(collection, id, vec, meta, version)
	if err != nil {
		return err
	}
	hook()
	return nil
}

// InsertDeferredHook writes the record and returns its best-effort after-insert callback.
// Call it after releasing external locks; keep metadata unchanged until it returns.
func (cm *CollectionManager) InsertDeferredHook(collection, id string, vec []float32, meta interface{}) (func(), error) {
	return cm.InsertDeferredHookWithVersion(collection, id, vec, meta, "")
}

// InsertDeferredHookWithVersion performs the producer check atomically with the write.
func (cm *CollectionManager) InsertDeferredHookWithVersion(collection, id string, vec []float32, meta any, version string) (func(), error) {
	return cm.InsertPublished(collection, id, vec, meta, version, nil)
}

// InsertPublished calls published after updating the native index and appending
// the WAL frame, before waiting for sync. The callback may only release the
// caller's source fence. Durability and the insert hook still require success.
func (cm *CollectionManager) InsertPublished(collection, id string, vec []float32, meta any, version string, published func()) (func(), error) {
	// Pre-check dimension against collection metadata
	cm.mu.RLock()
	m := cm.metas[collection]
	if m == nil {
		m = cm.defaultMetaForVectorLocked(collection, len(vec))
	}
	if version != "" && (m == nil || m.EmbeddingVersion != version) {
		cm.mu.RUnlock()
		return nil, fmt.Errorf("%w: collection %q does not match producer version %q", ErrEmbeddingContractMismatch, collection, version)
	}
	if m != nil && m.EmbeddingDim > 0 && len(vec) != m.EmbeddingDim {
		cm.mu.RUnlock()
		return nil, classifyError(ErrDimMismatch, "dimension mismatch: vector dim=%d, collection %q expects dim=%d (model=%s)",
			len(vec), collection, m.EmbeddingDim, m.EmbeddingModel)
	}
	if err := validateEmbeddingContract(collection, m, meta); err != nil {
		cm.mu.RUnlock()
		return nil, err
	}
	meta = stampEmbeddingMetadata(m, meta)
	cm.mu.RUnlock()

	db, release, err := cm.acquireOrCreate(collection)
	if err != nil {
		return nil, err
	}
	// Keep collection identity and its contract stable through the actual write.

	if cm.collections[collection] != db {
		release()
		return nil, fmt.Errorf("collection %q changed before insert", collection)
	}
	current := cm.metas[collection]
	if version != "" && (current == nil || current.EmbeddingVersion != version) {
		release()
		return nil, fmt.Errorf("%w: collection %q no longer matches producer version %q", ErrEmbeddingContractMismatch, collection, version)
	}
	if embcontract.VersionFromMetadata(meta) != "" && (current == nil || current.EmbeddingVersion == "") {
		release()
		return nil, fmt.Errorf("%w: collection %q has no embedding contract", ErrEmbeddingContractMismatch, collection)
	}
	if err := validateEmbeddingContract(collection, current, meta); err != nil {
		release()
		return nil, err
	}
	err = db.insertPublished(id, vec, meta, published)
	release()
	if err != nil {
		return nil, err
	}
	cm.refreshRecordCount(collection, db)
	return func() { cm.afterInsert(collection, id, meta) }, nil
}

// BatchInsert inserts records into a collection (auto-creates if not exists).
func (cm *CollectionManager) BatchInsert(collection string, records []BatchItem) []error {
	cm.mu.RLock()
	m := cm.metas[collection]
	if m == nil && len(records) > 0 {
		m = cm.defaultMetaForVectorLocked(collection, len(records[0].Vector))
	}
	var expectedVersion string
	if m != nil {
		expectedVersion = m.EmbeddingVersion
	}
	prepared := make([]BatchItem, 0, len(records))
	originalIndexes := make([]int, 0, len(records))
	var errs []error
	for i, r := range records {
		if m != nil && m.EmbeddingDim > 0 && len(r.Vector) != m.EmbeddingDim {
			errs = append(errs, batchError(i, r.ID, classifyError(ErrDimMismatch, "dimension mismatch: vector dim=%d, collection %q expects dim=%d (model=%s)", len(r.Vector), collection, m.EmbeddingDim, m.EmbeddingModel)))
			continue
		}
		if embcontract.VersionFromMetadata(r.Data) != "" && expectedVersion == "" {
			errs = append(errs, batchError(i, r.ID, fmt.Errorf("%w: collection %q has no embedding contract", ErrEmbeddingContractMismatch, collection)))
			continue
		}
		if err := validateEmbeddingContract(collection, m, r.Data); err != nil {
			errs = append(errs, batchError(i, r.ID, err))
			continue
		}
		r.Data = stampEmbeddingMetadata(m, r.Data)
		prepared = append(prepared, r)
		originalIndexes = append(originalIndexes, i)
	}
	cm.mu.RUnlock()
	if len(prepared) == 0 {
		return errs
	}

	db, release, err := cm.acquireOrCreate(collection)
	if err != nil {
		return batchErrorsForAll(records, err)
	}

	current := cm.metas[collection]
	if cm.collections[collection] != db || (expectedVersion != "" && (current == nil || current.EmbeddingVersion != expectedVersion)) {
		release()
		return batchErrorsForAll(records, fmt.Errorf("%w: collection %q changed before batch insert", ErrEmbeddingContractMismatch, collection))
	}
	writeErrors := db.BatchInsert(prepared)
	release()
	for _, itemErr := range writeErrors {
		var failure *BatchError
		if errors.As(itemErr, &failure) && failure.Index >= 0 && failure.Index < len(originalIndexes) {
			original := originalIndexes[failure.Index]
			errs = append(errs, batchError(original, records[original].ID, failure.Err))
		} else {
			errs = append(errs, itemErr)
		}
	}
	sort.SliceStable(errs, func(i, j int) bool {
		var left, right *BatchError
		if !errors.As(errs[i], &left) || !errors.As(errs[j], &right) {
			return false
		}
		return left.Index < right.Index
	})
	cm.refreshRecordCount(collection, db)
	failed := make(map[int]struct{}, len(errs))
	for _, itemErr := range errs {
		var failure *BatchError
		if errors.As(itemErr, &failure) {
			failed[failure.Index] = struct{}{}
		}
	}
	for i, r := range records {
		if _, found := failed[i]; !found {
			cm.afterInsert(collection, r.ID, r.Data)
		}
	}
	return errs
}

func batchErrorsForAll(records []BatchItem, err error) []error {
	errs := make([]error, len(records))
	for i, record := range records {
		errs[i] = batchError(i, record.ID, err)
	}
	return errs
}

// refreshRecordCount updates the cached RecordCount on the collection's meta
// after a write. Uses db.Count() which is thread-safe (holds db.mu.RLock
// internally) instead of reading len(db.index) racily. Without this, GetMeta
// returns stale counts after Delete/BatchInsert/BatchDelete.
func (cm *CollectionManager) refreshRecordCount(collection string, db *Levara) {
	// Replacements usually keep the count. An exclusive waiter here
	// stalls new readers behind other writers still syncing their WAL.
	if cm.lazy != nil {
		cm.mu.RLock()
		m := cm.metas[collection]
		if m == nil || cm.collections[collection] != db {
			cm.mu.RUnlock()
			return
		}
		// A count change must not queue an exclusive registry lock behind
		// all the projects waiting for a write slot.
		if w := db.writes; w != nil {
			w.countMu.Lock()
			m.RecordCount = db.Count()
			w.countMu.Unlock()
			cm.mu.RUnlock()
			return
		}
		current := m.RecordCount == db.Count()
		cm.mu.RUnlock()
		if current {
			return
		}
	}
	// Recheck identity and count after taking the exclusive lock.
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if m, ok := cm.metas[collection]; ok && cm.collections[collection] == db {
		m.RecordCount = db.Count()
	}
}

// SetSearchResultFilter installs a per-caller check at startup. It runs after
// releasing the collection lock, so the callback can safely consult SQL.
func (cm *CollectionManager) SetSearchResultFilter(filter func(string, []VectroRecord) ([]VectroRecord, error)) {
	cm.filterSearch = filter
}

// Search searches within a specific collection. Concurrent identical searches
// share only the in-flight graph traversal; each caller receives its own slice.
func (cm *CollectionManager) Search(collection string, query []float32, topK int) ([]VectroRecord, error) {
	return cm.SearchWithVersion(collection, query, topK, "")
}

// SearchWithVersion holds the selected collection and its metadata together
// during traversal, including across a concurrent rename or model cutover.
func (cm *CollectionManager) SearchWithVersion(collection string, query []float32, topK int, version string) ([]VectroRecord, error) {
	cm.beforeSearch(collection)
	limit := topK
	for {
		hits, err := cm.searchPage(collection, query, limit, version)
		if err != nil || len(hits) == 0 || cm.filterSearch == nil {
			return hits, err
		}
		current, err := cm.filterSearch(collection, hits)
		if err != nil {
			return nil, err
		}
		// Refill a short page once if filtering removed ranked candidates.
		if limit == topK && topK > 0 && topK < 80 && len(hits) == topK && len(current) < topK {
			limit = 80
			continue
		}
		return current[:min(len(current), topK)], nil
	}
}

func (cm *CollectionManager) searchPage(collection string, query []float32, topK int, version string) ([]VectroRecord, error) {
	db, release, err := cm.Acquire(collection)
	if err != nil {
		return nil, err
	}
	defer release()
	if meta := cm.metas[collection]; version != "" && (meta == nil || meta.EmbeddingVersion != version) {
		return nil, fmt.Errorf("%w: collection %q does not match query version %q", ErrEmbeddingContractMismatch, collection, version)
	}
	return cm.searchGraph(db, collection, query, topK, version)
}

func (cm *CollectionManager) searchGraph(db *Levara, collection string, query []float32, topK int, version string) ([]VectroRecord, error) {
	// Guard against a query whose dimension differs from the collection's.
	// Without this, dist()/vek32.Dot panics "slices must be of equal length"
	// with no recover(), crashing the whole process — e.g. a 768-dim embedder
	// querying a 256-dim memory collection (consolidate, recall).
	if len(query) != db.dim {
		return nil, fmt.Errorf("%w: query dim %d != collection %q dim %d", ErrDimMismatch, len(query), collection, db.dim)
	}
	keyHash := sha256.New()
	_, _ = keyHash.Write([]byte(version))
	_, _ = keyHash.Write([]byte{0})
	_, _ = keyHash.Write([]byte(collection))
	// Preserve the key encoding, but feed the hash a block at a time
	// instead of one Write per coordinate.
	var encoded [256]byte
	binary.LittleEndian.PutUint64(encoded[:8], uint64(topK))
	_, _ = keyHash.Write(encoded[:8])
	for block := range slices.Chunk(query, len(encoded)/4) {
		for i, value := range block {
			binary.LittleEndian.PutUint32(encoded[4*i:], math.Float32bits(value))
		}
		_, _ = keyHash.Write(encoded[:4*len(block)])
	}
	value, err, shared := cm.searchGroup.Do(string(keyHash.Sum(nil)), func() (any, error) {
		return db.Search(query, topK), nil
	})
	if err != nil {
		return nil, err
	}
	// Search returns caller-owned records. Only a shared flight needs copies.
	records := value.([]VectroRecord)
	if len(records) == 0 {
		return nil, nil
	}
	if !shared {
		return records[:len(records):len(records)], nil
	}
	records = append([]VectroRecord(nil), records...)
	for i := range records {
		records[i].Data = append(json.RawMessage(nil), records[i].Data...)
	}
	return records, nil
}

// HasRecord reports whether a record with the given id exists in the
// collection's index. This is a synchronous map lookup, NOT a
// vector search — so it reflects the write the instant Insert returns,
// before the async HNSW indexer has linked the node. Used by the memory
// write path to verify a just-inserted vector actually landed.
// Returns false when the collection is absent or the id is unknown.
func (cm *CollectionManager) HasRecord(collection, id string) bool {
	ok, _ := cm.HasRecordChecked(collection, id)
	return ok
}

// Delete removes a record from a collection.
func (cm *CollectionManager) Delete(collection, id string) error {
	return cm.DeletePublished(collection, id, nil)
}

// SyncWAL retries a failed flush when the native delete is already visible.
func (cm *CollectionManager) SyncWAL(collection string) error {
	db, release, err := cm.Acquire(collection)
	if errors.Is(err, ErrCollectionNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	return db.wal.FlushAsync()
}

// DeletePublished uses the same release point as InsertPublished.
func (cm *CollectionManager) DeletePublished(collection, id string, published func()) error {
	db, release, err := cm.Acquire(collection)
	if err != nil {
		return err
	}
	err = db.deletePublished(id, published)
	release()
	if err != nil {
		return err
	}
	cm.refreshRecordCount(collection, db)
	return nil
}

// BatchDelete removes multiple records from a collection.
func (cm *CollectionManager) BatchDelete(collection string, ids []string) []error {
	db, release, err := cm.Acquire(collection)
	if err != nil {
		errs := make([]error, len(ids))
		for i, id := range ids {
			errs[i] = batchError(i, id, err)
		}
		return errs
	}
	errs := db.BatchDelete(ids)
	release()
	cm.refreshRecordCount(collection, db)
	return errs
}

// GetMeta returns metadata for a collection.
func (cm *CollectionManager) GetMeta(name string) *CollectionMeta {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	meta := cm.metas[name]
	if meta == nil {
		return nil
	}
	if db := cm.collections[name]; db != nil && db.writes != nil {
		db.writes.countMu.Lock()
		defer db.writes.countMu.Unlock()
	}
	snapshot := *meta
	if meta.EmbeddingContract != nil {
		contract := *meta.EmbeddingContract
		snapshot.EmbeddingContract = &contract
	}
	return &snapshot
}

// ListWithMeta returns all collections with their metadata.
func (cm *CollectionManager) ListWithMeta() []CollectionMeta {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	result := make([]CollectionMeta, 0, len(cm.metas))
	for _, m := range cm.metas {
		// Refresh record count
		if db := cm.collections[m.Name]; db != nil {
			m.RecordCount = db.Count()
		}
		result = append(result, *m)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// UpdateMeta updates metadata for a collection (e.g., after re-embedding).
func (cm *CollectionManager) UpdateMeta(name string, model, distanceMetric, version string) error {
	cm.lockStorage()
	defer cm.unlockStorage()

	meta, ok := cm.metas[name]
	if !ok {
		return fmt.Errorf("collection %q not found", name)
	}
	if model != "" {
		meta.EmbeddingModel = model
	}
	if distanceMetric != "" {
		meta.DistanceMetric = distanceMetric
	}
	if version != "" {
		meta.EmbeddingVersion = version
	}
	ensureCollectionContract(meta)
	colDir, err := safeCollectionDir(cm.basePath, name)
	if err != nil {
		return err
	}
	return saveCollectionMeta(colDir, meta)
}

// UpdateEmbeddingContract replaces the stored vector-space contract for a
// collection after a successful re-embed or explicit operator metadata update.
func (cm *CollectionManager) UpdateEmbeddingContract(name string, contract EmbeddingContract) error {
	cm.lockStorage()
	defer cm.unlockStorage()

	meta, ok := cm.metas[name]
	if !ok {
		return fmt.Errorf("collection %q not found", name)
	}
	contract = contract.Normalized()
	meta.EmbeddingModel = contract.Encoder
	meta.EmbeddingDim = contract.Dim
	meta.DistanceMetric = contract.Metric
	meta.EmbeddingVersion = contract.Fingerprint()
	meta.EmbeddingContract = &contract
	colDir, err := safeCollectionDir(cm.basePath, name)
	if err != nil {
		return err
	}
	return saveCollectionMeta(colDir, meta)
}

// MarkArchive annotates a renamed collection as a rollback/archive copy.
func (cm *CollectionManager) MarkArchive(name, archivedFrom, reason string, retentionUntil time.Time) error {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	meta, ok := cm.metas[name]
	if !ok {
		return fmt.Errorf("collection %q not found", name)
	}
	meta.ArchivedFrom = archivedFrom
	meta.ArchiveReason = reason
	if !retentionUntil.IsZero() {
		meta.RetentionUntil = retentionUntil.UTC().Format(time.RFC3339)
	}
	colDir, err := safeCollectionDir(cm.basePath, name)
	if err != nil {
		return err
	}
	return saveCollectionMeta(colDir, meta)
}

func ensureCollectionContract(meta *CollectionMeta) {
	if meta == nil {
		return
	}
	if meta.DistanceMetric == "" {
		meta.DistanceMetric = "cosine"
	}
	contract := embcontract.FromEnv(meta.EmbeddingModel, meta.EmbeddingDim, meta.DistanceMetric).Normalized()
	if contract.Empty() {
		return
	}
	if meta.EmbeddingContract == nil {
		meta.EmbeddingContract = &contract
	}
	if meta.EmbeddingVersion == "" {
		meta.EmbeddingVersion = meta.EmbeddingContract.Fingerprint()
	}
}

func validateEmbeddingContract(collection string, meta *CollectionMeta, recordMeta any) error {
	if meta == nil || meta.EmbeddingVersion == "" {
		return nil
	}
	incoming := embcontract.VersionFromMetadata(recordMeta)
	if incoming == "" || incoming == meta.EmbeddingVersion {
		return nil
	}
	return fmt.Errorf("%w: collection %q expects %s, record has %s", ErrEmbeddingContractMismatch, collection, meta.EmbeddingVersion, incoming)
}

func stampEmbeddingMetadata(meta *CollectionMeta, recordMeta any) any {
	if meta == nil || meta.EmbeddingVersion == "" || meta.EmbeddingContract == nil {
		return recordMeta
	}
	if embcontract.VersionFromMetadata(recordMeta) != "" {
		return recordMeta
	}
	return embcontract.StampMetadata(recordMeta, *meta.EmbeddingContract)
}

func (cm *CollectionManager) defaultMetaForVectorLocked(collection string, dim int) *CollectionMeta {
	contract := cm.defaultContract
	if contract.Empty() {
		contract = embcontract.FromEnv(cm.defaultModel, dim, "cosine")
	}
	contract.Dim = dim
	contract = contract.Normalized()
	if contract.Empty() {
		return nil
	}
	return &CollectionMeta{
		Name:              collection,
		EmbeddingModel:    contract.Encoder,
		EmbeddingDim:      dim,
		DistanceMetric:    contract.Metric,
		EmbeddingVersion:  contract.Fingerprint(),
		EmbeddingContract: &contract,
	}
}

// AllRecords returns all (id, vector, metadata) from a collection. Used for re-embedding.
func (cm *CollectionManager) AllRecords(collection string) ([]string, [][]float32, [][]byte, error) {
	db, release, err := cm.Acquire(collection)
	if err != nil {
		return nil, nil, nil, err
	}
	defer release()
	ids := db.AllIDs()
	vecs := make([][]float32, len(ids))
	metas := make([][]byte, len(ids))
	for i, id := range ids {
		vec, meta, ok := db.Get(id)
		if ok {
			vecs[i] = vec
			metas[i] = meta
		}
	}
	return ids, vecs, metas, nil
}

// Close flushes and closes all collections.
func (cm *CollectionManager) Close() error {
	cm.lockStorage()
	defer cm.unlockStorage()

	var firstErr error
	if cm.lazy != nil {
		cm.lazy.closed = true
		clear(cm.lazy.lastUse)
		firstErr, cm.lazy.idleErr = cm.lazy.idleErr, nil
	}
	for name, db := range cm.collections {
		if db == nil {
			continue
		}
		if cm.lazy != nil {
			cm.collections[name] = nil
		}
		if err := db.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("close collection %q: %w", name, err)
		}
	}
	return firstErr
}

// Count returns the number of collections.
func (cm *CollectionManager) Count() int {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return len(cm.collections)
}

// Checkpoint compacts WAL for all collections.
// CheckpointIfWALExceeds compacts every collection whose WAL has grown by more
// than threshold bytes since startup or its last successful checkpoint.
// Standalone deployments have no gRPC/Raft snapshot
// trigger, so without this the append-only WAL grows forever (observed:
// a 3.8 GB chat-imports WAL after a day of churn, and a 13-minute boot
// replaying it). Returns the number of collections compacted.
func (cm *CollectionManager) CheckpointIfWALExceeds(threshold int64) (int, error) {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	compacted := 0
	var errs []error
	for name, db := range cm.collections {
		if db == nil {
			continue
		}
		didCheckpoint, err := db.checkpointIfWALGrewBy(threshold)
		if err != nil {
			errs = append(errs, fmt.Errorf("checkpoint %q: %w", name, err))
			continue
		}
		if didCheckpoint {
			compacted++
		}
	}
	return compacted, errors.Join(errs...)
}

func (cm *CollectionManager) Checkpoint() error {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	var errs []error
	for name, db := range cm.collections {
		if db == nil {
			continue
		}
		if err := db.Checkpoint(); err != nil {
			errs = append(errs, fmt.Errorf("collection %q: %w", name, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("checkpoint errors: %v", errs)
	}
	return nil
}
