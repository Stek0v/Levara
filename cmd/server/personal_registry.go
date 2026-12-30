package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type personalManifest struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
}

type personalRegistry struct {
	embedding personalEmbedding
	idle      time.Duration
	file      string
	mu        sync.Mutex
	projects  map[string]string // UUID -> canonical trusted root, never project content
	active    map[string]*personalSlot
}

type personalSlot struct {
	mu      sync.Mutex // serialize start and final shutdown for this root only
	process *personalProcess
	storage os.FileInfo
	id      string // registry.mu, reserved before any recovery
	refs    int    // registry.mu, includes callers waiting for startup
	pid     int    // registry.mu
}

func loadPersonalRegistry(file string) (*personalRegistry, error) {
	r := &personalRegistry{file: file, projects: make(map[string]string), active: make(map[string]*personalSlot)}
	if st, err := os.Lstat(file); err == nil && !st.Mode().IsRegular() {
		return nil, errors.New("registry must be a regular file")
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &r.projects) != nil || r.projects == nil {
		return nil, errors.New("invalid personal registry")
	}
	paths := make(map[string]bool)
	for id, path := range r.projects {
		if uuid.Validate(id) != nil || !filepath.IsAbs(path) || filepath.Clean(path) != path || paths[path] {
			return nil, errors.New("invalid personal project binding")
		}
		paths[path] = true
	}
	return r, nil
}

// Write on the same filesystem and publish only a complete file.
func writePersonalJSON(path string, value any) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(value)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func syncPersonalDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Only this registry may resume the exact directory it started creating.
// Unknown copies still require the normal transfer receipt.
type personalCreation struct {
	Root      string
	Directory string
}

func (r *personalRegistry) pendingCreation(id string) string {
	return r.file + ".creating-" + id
}

func (r *personalRegistry) createdHere(id, root string, info os.FileInfo) bool {
	data, err := os.ReadFile(r.pendingCreation(id))
	var c personalCreation
	return err == nil && json.Unmarshal(data, &c) == nil &&
		c.Root == root && c.Directory == personalDirectoryID(info)
}

func (r *personalRegistry) createPersonalProject(root string) (string, *personalProcess, error) {
	staging, err := os.MkdirTemp(root, ".levara-init-")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(staging)
	info, err := os.Lstat(staging)
	if err != nil {
		return "", nil, err
	}
	id := uuid.NewString()
	pending := r.pendingCreation(id)
	if err := writePersonalJSON(pending, personalCreation{root, personalDirectoryID(info)}); err != nil {
		return "", nil, err
	}
	if err := syncPersonalDir(filepath.Dir(pending)); err != nil {
		return "", nil, err
	}
	p, err := startPersonalProcess(staging, id, "", true, r.embedding, r.idle)
	if err != nil {
		// Never remove a published directory or its recovery evidence.
		if _, statErr := os.Lstat(staging); statErr == nil {
			_ = os.Remove(pending)
		}
		return "", nil, err
	}
	return id, p, nil
}

// The new worker owns the writer lease from staging through shutdown.
// Publish a complete, closed database before opening the native stores.
// Its working directory follows the rename. All storage paths are relative.
func publishPersonalProject() error {
	staging, err := os.Getwd()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(filepath.Base(staging), ".levara-init-") {
		return errors.New("expected a private Personal staging directory")
	}
	if err := privateDir(staging); err != nil {
		return err
	}
	db := initSQLiteRuntime("data", true).DB
	if db == nil {
		return errors.New("personal staging database unavailable")
	}
	if err := db.Close(); err != nil {
		return err
	}
	for _, path := range []string{"data/bm25", "data/personal/collections", "data/personal/shard_0"} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
	}
	// The empty raw WAL is authoritative. meta.bin is rebuilt on open.
	for path, content := range map[string]string{".gitignore": "*\n", "data/personal/shard_0/meta.bin.wal": ""} {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, writeErr := f.WriteString(content)
		if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	id := os.Getenv("LEVARA_PERSONAL_ID")
	if err := writePersonalJSON("project.json", personalManifest{1, id}); err != nil {
		return err
	}
	if _, err := personalIdentity(staging); err != nil {
		return err
	}
	for _, dir := range []string{"data/personal/shard_0", "data/personal", "data", "."} {
		if err := syncPersonalDir(dir); err != nil {
			return err
		}
	}
	root := filepath.Dir(staging)
	if err := renameNewPersonalProject(staging, filepath.Join(root, ".levara")); err != nil {
		return err
	}
	return syncPersonalDir(root)
}

func personalIdentity(dir string) (string, error) {
	if err := privateDir(dir); err != nil {
		return "", err
	}
	// The embedded stores follow filesystem paths. Reject links before
	// opening anything in this trusted local project.
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !singleLink(info) {
				return fmt.Errorf("hard-linked project file %q", path)
			}
		}
		if d.Type()&os.ModeSymlink != 0 || !d.IsDir() && !d.Type().IsRegular() {
			return fmt.Errorf("unsupported project entry %q", path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, "project.json"))
	if err != nil {
		return "", err
	}
	var m personalManifest
	if json.Unmarshal(data, &m) != nil || m.Version != 1 || uuid.Validate(m.ID) != nil {
		return "", errors.New("invalid or unsupported project manifest")
	}
	for name, dirExpected := range map[string]bool{"data/levara.db": false, "data/.levara-runtime.lock": false, "data/personal/collections": true, "data/personal/shard_0/meta.bin.wal": false} {
		st, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return "", err
		}
		if st.IsDir() != dirExpected || name == "data/levara.db" && st.Size() == 0 {
			return "", fmt.Errorf("invalid project component %q", name)
		}
	}
	return m.ID, nil
}

// Called under registry.mu before startup and again before publication.
func (r *personalRegistry) checkBinding(id, path string, move bool) error {
	for other, slot := range r.active {
		if slot.id == id && other != path {
			return errors.New("project ID active at another path")
		}
	}
	old := r.projects[id]
	if old == path {
		return nil
	}
	if old != "" {
		if !move || r.active[old] != nil {
			return errors.New("ID already registered: close the old project and confirm a move")
		}
		if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
			return errors.New("previous root still exists or cannot be verified")
		}
	}
	for _, other := range r.projects {
		if other == path {
			return errors.New("registered project identity changed")
		}
	}
	return nil
}

func (r *personalRegistry) bind(id, path string, move bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkBinding(id, path, move); err != nil {
		return err
	}
	old := r.projects[id]
	if old == path {
		return nil
	}
	r.projects[id] = path
	if err := writePersonalJSON(r.file, r.projects); err != nil {
		if old == "" {
			delete(r.projects, id)
		} else {
			r.projects[id] = old
		}
		return err
	}
	// The rename already published the new binding. Keep memory in sync
	// with that file even if persisting its directory entry fails.
	return syncPersonalDir(filepath.Dir(r.file))
}

func (r *personalRegistry) reserve(req personalRequest) (string, *personalSlot, error) {
	if (req.Project == "") == (req.ID == "") || req.Move && req.Project == "" {
		return "", nil, errors.New("provide a project directory or a registered ID")
	}
	path := req.Project
	if path != "" {
		if !filepath.IsAbs(path) {
			return "", nil, errors.New("absolute project path required")
		}
		var err error
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return "", nil, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.ID != "" {
		path = r.projects[req.ID]
		if path == "" {
			return "", nil, errors.New("unknown project ID")
		}
	}
	s := r.active[path]
	if s == nil {
		s = &personalSlot{}
		r.active[path] = s
	}
	s.refs++
	return path, s, nil
}

func (r *personalRegistry) open(path string, s *personalSlot, req personalRequest) (personalReply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.mu.Lock()
	known := req.ID
	for id, root := range r.projects {
		if root == path {
			known = id
			break
		}
	}
	r.mu.Unlock()
	dir := filepath.Join(path, ".levara")
	if s.process != nil {
		if req.Transfer != nil || req.Move {
			return personalReply{}, errors.New("cannot import into an active project")
		}
		info, err := os.Lstat(dir)
		if err != nil || !os.SameFile(info, s.storage) {
			return personalReply{}, errors.New("active project directory changed")
		}
		select {
		case <-s.process.done:
			return personalReply{}, errors.New("server exited, close old sessions before reconnecting")
		default:
		}
		return personalReply{ID: known, Socket: s.process.socket}, nil
	}
	root, err := filepath.EvalSymlinks(path)
	if err != nil || root != path || path == "/" {
		return personalReply{}, errors.New("registered root unavailable or changed")
	}
	var p *personalProcess
	if _, err = os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if known != "" || req.Move || req.Transfer != nil {
			return personalReply{}, errors.New("project storage missing, refusing to initialize")
		}
		known, p, err = r.createPersonalProject(path)
		if err != nil {
			return personalReply{}, err
		}
		defer func() {
			if s.process != p {
				_ = p.stop()
			}
		}()
	}
	id, err := personalIdentity(dir)
	if err != nil {
		return personalReply{}, err
	}
	if known != "" && known != id {
		return personalReply{}, errors.New("project ID mismatch")
	}
	if err := r.embedding.checkCollections(dir); err != nil {
		return personalReply{}, err
	}
	s.storage, err = os.Lstat(dir)
	if err != nil {
		return personalReply{}, err
	}
	creating := (p != nil || known == "") && req.Transfer == nil && !req.Move && r.createdHere(id, path, s.storage)
	if p != nil && !creating {
		return personalReply{}, errors.New("new project directory changed during startup")
	}
	if !creating && (known == "" || req.Transfer != nil || req.Move) {
		if err := req.Transfer.validate(id); err != nil {
			return personalReply{}, err
		}
	}
	r.mu.Lock()
	if old := r.projects[id]; old != "" && old != path && (req.Transfer == nil || req.Transfer.Source != old) {
		r.mu.Unlock()
		return personalReply{}, errors.New("transfer source differs from registered root")
	}
	err = r.checkBinding(id, path, req.Move)
	if err == nil {
		s.id = id
	}
	r.mu.Unlock()
	if err != nil {
		return personalReply{}, err
	}
	if req.Transfer != nil {
		if err := r.adopt(path, id, req.Move, req.Transfer); err != nil {
			return personalReply{}, err
		}
	} else if err := r.bind(id, path, false); err != nil {
		return personalReply{}, err
	}
	if creating {
		_ = os.Remove(r.pendingCreation(id))
	}
	if p == nil {
		p, err = startPersonalProcess(dir, id, r.file, false, r.embedding, r.idle)
		if err != nil {
			return personalReply{}, err
		}
	}
	s.process = p
	r.mu.Lock()
	s.pid = p.cmd.Process.Pid
	r.mu.Unlock()
	return personalReply{ID: id, Socket: p.socket}, nil
}

func (r *personalRegistry) release(path string, s *personalSlot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.mu.Lock()
	s.refs--
	last := s.refs == 0
	r.mu.Unlock()
	if !last {
		return nil
	}
	var err error
	if s.process != nil {
		err = s.process.stop()
		s.process = nil
	}
	r.mu.Lock()
	s.pid = 0
	if s.refs == 0 {
		delete(r.active, path)
	}
	r.mu.Unlock()
	return err
}
