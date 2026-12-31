package http

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/memoryindex"
)

func StartMemoryIndexWorker(cfg APIConfig, interval time.Duration, workers int) func() {
	ctx, cancel := context.WithCancel(context.Background())
	if cfg.MemoryIndexOutbox == nil || cfg.MemoryIndexOutbox.Paused {
		return cancel
	}
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	if workers <= 0 {
		workers = 2
	}
	// No worker may claim while a startup retry can still reset running jobs.
	recoverQueue := sync.OnceFunc(func() {
		persistMemoryIndexTransition(ctx, func(ctx context.Context) error {
			_, err := cfg.MemoryIndexOutbox.RecoverRunning(ctx)
			return err
		})
	})
	lazy := cfg.Collections != nil && cfg.Collections.Lazy()
	var wg sync.WaitGroup
	var schedule func(string)
	if lazy && cfg.PersonalMemoryWriter != nil {
		// Only one background operation can wait for or hold SQLite's
		// writer. Foreground requests bypass this queue. Embedding
		// remains parallel and neither queue holds a SQL connection.
		cfg.indexWriter = make(chan struct{}, 1)
		schedule = startGraphMaintenance(ctx, &wg, cfg.Collections.CompactStale)
	}
	if lazy {
		startLazyMemoryReconcile(ctx, cfg, &wg, interval)
	} else {
		_, _ = enqueueMissingMemoryVectors(ctx, cfg, nil)
	}
	// Claims are atomic, but a newer attempt may overlap an old HTTP call.
	// Keep the pool bounded because each embed also needs HNSW insertion.
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recoverQueue()
			if ctx.Err() != nil {
				return
			}
			if lazy && workers == 1 && cfg.MemoryIndexOutbox.CommitSignal() != nil {
				runCommittedIndexJobs(ctx, cfg, schedule, interval)
				return
			}
			t := time.NewTicker(interval)
			defer t.Stop()
			var budget indexBudget
			delay := interval
			for {
				if runIndexJob(ctx, cfg, schedule, &budget) {
					delay = interval
					continue // drain backlog without waiting for the next tick
				}
				budget = indexBudget{}
				if lazy {
					// Keep the configured cadence while draining. Back off empty claims only.
					t.Reset(delay)
					if delay < 2*time.Second {
						delay *= 2
						if delay > 2*time.Second {
							delay = 2 * time.Second
						}
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				case <-cfg.PersonalMemoryReady:
					budget.lastWrite = time.Now()
					delay = interval
				}
			}
		}()
	}
	// Stop cancels and waits for the worker pool to exit so shutdown never
	// closes the database under an in-flight embedding write (finding H8,
	// 2026-09-03 review). Idempotent via sync.Once.
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			if lazy {
				cfg.Collections.SetBeforeSearchHook(nil)
			}
			wg.Wait()
		})
	}
}

const memoryWriteBurst = 4 * time.Millisecond

// runCommittedIndexJobs is for a single consumer with a commit hook on
// every writer. Shared databases and worker pools keep their polling path.
func runCommittedIndexJobs(ctx context.Context, cfg APIConfig, schedule func(string), interval time.Duration) {
	commits := cfg.MemoryIndexOutbox.CommitSignal()
	var budget indexBudget
	for ctx.Err() == nil {
		// Consume our own claim/finish notifications before the fresh SQL
		// snapshot. A racing commit is either visible or leaves a signal.
		select {
		case <-commits:
		default:
		}
		if runIndexJob(ctx, cfg, schedule, &budget) {
			continue
		}
		budget = indexBudget{}
		next, pending, err := cfg.MemoryIndexOutbox.NextClaimAt(ctx)
		var retry <-chan time.Time
		if err != nil || pending {
			wait := time.Until(next)
			if err != nil || wait <= 0 {
				// A claim may have failed. Do not spin on an overdue row.
				wait = interval
				if wait > 2*time.Second {
					wait = 2 * time.Second
				}
			}
			retry = time.After(wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-retry:
		case <-commits:
			// Preserve the foreground burst window. Only the MCP writer
			// signal counts as activity for adaptive encoder pacing.
			select {
			case <-ctx.Done():
				return
			case <-cfg.PersonalMemoryReady:
				budget.lastWrite = time.Now()
			case <-time.After(memoryWriteBurst):
			}
		}
	}
}

// startLazyMemoryReconcile keeps SQL and recovery work out of the search
// path. A slow sweep must not block a request that already holds a SQL fence.
func startLazyMemoryReconcile(ctx context.Context, cfg APIConfig, wg *sync.WaitGroup, interval time.Duration) {
	if interval > 250*time.Millisecond {
		interval = 250 * time.Millisecond
	}
	q := lazyReconcileQueue{db: cfg.DB, pending: make(chan string, 128)}
	cfg.Collections.SetBeforeSearchHook(func(name string) {
		collection, ok := strings.CutPrefix(name, "_memories_")
		if name != "_memories" && (!ok || collection == "") {
			return
		}
		if !ok {
			collection = ""
		}
		if ctx.Err() == nil {
			q.enqueue(collection)
		}
	})
	wg.Go(func() {
		q.run(ctx, interval, func(collection string) bool {
			found, err := enqueueMissingMemoryVectors(ctx, cfg, &collection)
			if err != nil && ctx.Err() == nil {
				log.Printf("[memory-index] lazy reconciliation failed: %v", err)
			}
			return err == nil && found
		})
	})
}

// A nil scope preserves eager startup recovery. An explicit empty scope
// denotes the legacy _memories sidecar, never all projects.
func enqueueMissingMemoryVectors(ctx context.Context, cfg APIConfig, scope *string) (bool, error) {
	if cfg.DB == nil || cfg.Collections == nil || cfg.MemoryIndexOutbox == nil {
		return false, nil
	}
	query := `SELECT id,key,value,owner_id,collection_name FROM memories WHERE superseded_by='' AND valid_until IS NULL`
	var args []any
	if scope != nil {
		query += " AND collection_name=$1"
		args = append(args, *scope)
	}
	rows, err := cfg.DB.QueryContext(ctx, Q(query), args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	type row struct{ id, key, value, owner, collection string }
	var missing []row
	var found bool
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.key, &r.value, &r.owner, &r.collection); err != nil {
			if scope != nil {
				return false, err
			}
			continue
		}
		found = true
		present, err := cfg.Collections.HasRecordChecked(memoryCollectionNameHTTP(r.collection), r.id)
		if err != nil && scope != nil {
			return false, err
		}
		if !present {
			missing = append(missing, r)
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	rows.Close()
	for _, r := range missing {
		// Reconciliation has no source write. Do not re-arm an active claim.
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(r.key+"\x00"+r.value)))
		_, err := cfg.MemoryIndexOutbox.Enqueue(ctx, memoryindex.Job{MemoryID: r.id, Operation: "upsert_vector", Collection: r.collection, OwnerID: r.owner, Digest: digest, Model: cfg.EmbedModel})
		if err != nil && scope != nil {
			return false, err
		}
	}
	return found, nil
}

// memoryIndexMaxAttempts bounds both real-failure retries and breaker
// deferrals: a deferral no longer refunds the attempt, so a job facing a
// permanently unavailable embedding service terminates in dead_letter
// (recoverable via memory_index_retry) instead of parking forever.
const memoryIndexMaxAttempts = 5

// Wait without holding a SQL connection. Keep model calls and retry
// backoff outside the queue so that saves can proceed during both.
func (cfg *APIConfig) lockMemoryWriter(ctx context.Context) (func(), error) {
	unlock, done, err := cfg.writerSlots(ctx)
	if err != nil {
		return nil, err
	}
	return func() { unlock(); done() }, nil
}

// Keep the index slot through sync so a second publisher cannot wait for
// the same WAL while holding the SQLite writer.
func (cfg *APIConfig) writerSlots(ctx context.Context) (unlock, done func(), err error) {
	done = func() {}
	if index := cfg.indexWriter; index != nil {
		select {
		case index <- struct{}{}:
			done = func() { <-index }
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	writer := cfg.PersonalMemoryWriter
	if writer == nil {
		return func() {}, done, nil
	}
	select {
	case writer <- struct{}{}:
		return func() { <-writer }, done, nil
	case <-ctx.Done():
		done()
		return nil, nil, ctx.Err()
	}
}

// One builder per Personal project, including when only one index worker
// is enabled. Drop the key before building so racing writes get a recheck.
func startGraphMaintenance(ctx context.Context, wg *sync.WaitGroup, compact func(string) error) func(string) {
	var pending sync.Map
	wake := make(chan struct{}, 1)
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				pending.Range(func(key, _ any) bool {
					if ctx.Err() != nil {
						return false
					}
					pending.Delete(key)
					if err := compact(key.(string)); err != nil {
						log.Printf("[memory-index] compact stale vectors: %v", err)
					}
					return true
				})
			}
		}
	})
	return func(name string) {
		if _, queued := pending.LoadOrStore(name, true); !queued {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}
}

func runMemoryIndexJob(ctx context.Context, cfg APIConfig) bool {
	return runIndexJob(ctx, cfg, nil, &indexBudget{})
}

func runIndexJob(ctx context.Context, cfg APIConfig, schedule func(string), budget *indexBudget) bool {
	claim := func() (memoryindex.Job, bool) {
		unlock, err := cfg.lockMemoryWriter(ctx)
		if err != nil {
			return memoryindex.Job{}, false
		}
		defer unlock()
		job, ok, err := cfg.MemoryIndexOutbox.Claim(ctx)
		return job, ok && err == nil
	}
	job, ok := claim()
	if !ok {
		return false
	}
	// Personal has a single indexer. Never wait for a batch to fill, and
	// never abandon the first durable claim if the next claim fails.
	first := indexWork{job: job}
	first.err = first.prepare(ctx, cfg)
	duty := cfg.MemoryIndexOutbox.IndexDuty
	if duty == 0 && cfg.indexWriter != nil && first.client != nil && job.Attempts == 1 && first.client.AllowIndexPair() {
		if next, ok := claim(); ok {
			second := indexWork{job: next}
			if first.pair(ctx, cfg, &second) {
				first.finish(ctx, cfg, schedule)
			} else {
				first.embed(ctx, nil)
				first.finish(ctx, cfg, schedule)
				// The second source may have changed during the first HTTP call.
				second = indexWork{job: next}
				second.err = second.prepare(ctx, cfg)
				second.embed(ctx, nil)
			}
			return second.finish(ctx, cfg, schedule)
		}
	}
	if duty <= 0 || first.client == nil {
		first.embed(ctx, nil)
		return first.finish(ctx, cfg, schedule)
	}
	if budget.draining(cfg.PersonalMemoryReady, first.client) && first.reusePublished(cfg) {
		return first.finish(ctx, cfg, schedule)
	}
	// Charge a single encoder request, including admission and transport.
	// Publish before resting. Hold no claim, writer slot or gate while idle.
	start := time.Now()
	first.embed(ctx, nil)
	end := time.Now()
	ok = first.finish(ctx, cfg, schedule)
	if !ok || first.err != nil {
		return ok
	}
	draining := budget.draining(cfg.PersonalMemoryReady, first.client)
	rest := budget.pause(end.Sub(start), duty, !first.client.AllowIndexPair(), draining) - time.Since(end)
	if rest > 0 {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(rest):
		}
	}
	return true
}

// Only the extra pause paid for search can fund a burst. Discard unused
// credit on an empty claim so an idle project cannot accumulate capacity.
type indexBudget struct {
	lastWrite time.Time
	credit    time.Duration
}

func (b *indexBudget) draining(ready <-chan struct{}, client *embed.Client) bool {
	// The wake channel coalesces commits. Sample it while draining, too.
	select {
	case <-ready:
		b.lastWrite = time.Now()
	default:
	}
	const quiet = 250 * time.Millisecond
	return !b.lastWrite.IsZero() && time.Since(b.lastWrite) >= quiet && client.SearchQuietFor(quiet)
}

// A→B→A may leave A published when B was coalesced. Only reuse the live
// vector of the same memory and encoder. Get copies it under the read lock.
// finish still checks the claim, current SQL source and type, and commits WAL.
func (w *indexWork) reusePublished(cfg APIConfig) bool {
	j := w.job
	name := memoryCollectionNameHTTP(j.Collection)
	version := w.client.ContractVersion()
	if j.Attempts != 1 || version == "" || j.Model != w.client.Model() || j.Dimension != w.client.Contract().Dim || !cfg.Collections.Loaded(name) {
		return false
	}
	db, release, err := cfg.Collections.Acquire(name)
	if err != nil {
		return false
	}
	vec, raw, found := db.Get(j.MemoryID)
	release()
	var m map[string]any
	if !found || len(vec) != j.Dimension || json.Unmarshal(raw, &m) != nil {
		return false
	}
	if m["owner_id"] != j.OwnerID || m["memory_id"] != j.MemoryID || m["collection"] != j.Collection ||
		m["embedding_version"] != version || m["key"] != w.key || m["value"] != w.value {
		return false
	}
	for _, v := range vec {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return false
		}
	}
	w.vec = vec
	return true
}

func (b *indexBudget) pause(busy time.Duration, duty int, searching, draining bool) time.Duration {
	base := indexRest(busy, duty, false)
	if draining {
		spend := base
		if spend > b.credit {
			spend = b.credit
		}
		b.credit -= spend
		return base - spend
	}
	rest := indexRest(busy, duty, searching)
	b.credit += rest - base
	const maxCredit = 8 * time.Second
	if b.credit > maxCredit {
		b.credit = maxCredit
	}
	return rest
}

func indexRest(busy time.Duration, duty int, searching bool) time.Duration {
	if searching {
		duty = max(1, duty/2)
	}
	return busy * time.Duration(100-duty) / time.Duration(duty)
}

type indexWork struct {
	job        memoryindex.Job
	key, value string
	client     *embed.Client
	vec        []float32
	err        error
}

// Limit non-preemptible work at the local model to two short inputs.
// Retries run individually so a rejected input cannot poison its peer.
func (w *indexWork) pair(ctx context.Context, cfg APIConfig, other *indexWork) bool {
	a, b := w.job, other.job
	if b.Operation != "upsert_vector" || b.Attempts != 1 || a.OwnerID != b.OwnerID ||
		a.Collection != b.Collection || a.Model != b.Model || a.Dimension != b.Dimension ||
		a.MemoryID == b.MemoryID || other.prepare(ctx, cfg) != nil || other.client == nil ||
		w.client.ContractVersion() != other.client.ContractVersion() ||
		len(w.key)+len(w.value)+len(other.key)+len(other.value) > 1024 {
		return false
	}
	w.embed(ctx, other)
	return true
}

func (w *indexWork) embed(ctx context.Context, other *indexWork) {
	if w.client == nil {
		return
	}
	texts := []string{w.key + " " + w.value}
	if other != nil {
		texts = append(texts, other.key+" "+other.value)
	}
	embedCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	vecs, err := w.client.EmbedTexts(embedCtx, texts)
	w.err = err
	if err == nil {
		w.vec = vecs[0]
	}
	if other != nil {
		other.err = err
		if err == nil {
			other.vec = vecs[1]
		}
	}
}

func (w *indexWork) finish(ctx context.Context, cfg APIConfig, schedule func(string)) bool {
	job, err := w.job, w.err
	var published sql.NullString
	if err == nil {
		err = w.publish(ctx, cfg, &published)
	}
	var blocked *embed.BreakerOpenError
	finished := persistMemoryIndexTransition(ctx, func(ctx context.Context) error {
		unlock, lockErr := cfg.lockMemoryWriter(ctx)
		if lockErr != nil {
			return lockErr
		}
		defer unlock()
		if errors.As(err, &blocked) {
			return cfg.MemoryIndexOutbox.Defer(ctx, job, blocked.RetryAt, memoryIndexMaxAttempts)
		}
		if err == nil && published.Valid {
			return cfg.MemoryIndexOutbox.FinishPublished(ctx, job, published.String)
		}
		return cfg.MemoryIndexOutbox.Finish(ctx, job, err, memoryIndexMaxAttempts, time.Second)
	})
	// Maintenance must not hold a SQL transaction or the Personal writer slot.
	if finished && err == nil && cfg.PersonalMemoryWriter != nil {
		name := memoryCollectionNameHTTP(job.Collection)
		if schedule != nil {
			if cfg.Collections.CompactionDue(name) {
				schedule(name)
			}
		} else if compactErr := cfg.Collections.CompactStale(name); compactErr != nil {
			log.Printf("[memory-index] compact stale vectors: %v", compactErr)
		}
	}
	return finished
}

func persistMemoryIndexTransition(ctx context.Context, transition func(context.Context) error) bool {
	backoff := 10 * time.Millisecond
	for {
		if err := transition(ctx); err == nil {
			return true
		} else {
			log.Printf("[memory-index] queue transition failed: %v", err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		if backoff < time.Second {
			backoff *= 2
		}
	}
}

// ponytail: fixed stripes bound lock memory; split further only if contention is measured.
// Embedding stays outside these locks. Vector publication/deletion for an ID is ordered.
var memoryVectorLocks [64]sync.Mutex

// beginMemoryVectorEffect reserves SQL truth through the native mutation.
// Existing PostgreSQL sources need only a row fence; absent IDs retain the
// table fence to prevent recreation during a native delete. SQLite reserves its writer.
func beginMemoryVectorEffect(ctx context.Context, db *sql.DB, memoryID string) (*sql.Tx, func(), error) {
	ctx, timeout := context.WithTimeout(ctx, 30*time.Second)
	conn, err := db.Conn(ctx)
	if err != nil {
		timeout()
		return nil, nil, err
	}
	txCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	var opts *sql.TxOptions
	if GetDBProvider() == DBSQLite {
		// ncruces maps Serializable to BEGIN IMMEDIATE even for deferred DSNs.
		opts = &sql.TxOptions{Isolation: sql.LevelSerializable}
	}
	tx, err := conn.BeginTx(txCtx, opts)
	release := func() {
		stop()
		if tx != nil {
			_ = tx.Rollback()
		}
		cancel()
		_ = conn.Close()
		timeout()
	}
	fail := func(err error) (*sql.Tx, func(), error) { release(); return nil, nil, err }
	if err != nil {
		return fail(err)
	}
	if opts == nil {
		var lockedID string
		err = tx.QueryRowContext(ctx, "SELECT id FROM memories WHERE id=$1 FOR UPDATE", memoryID).Scan(&lockedID)
		if errors.Is(err, sql.ErrNoRows) {
			// Row locks cannot protect absence. Recheck after acquiring the table
			// fence: a concurrent insertion may have committed while we waited.
			_, err = tx.ExecContext(ctx, "LOCK TABLE memories IN SHARE MODE")
			if err == nil {
				err = tx.QueryRowContext(ctx, "SELECT id FROM memories WHERE id=$1 FOR UPDATE", memoryID).Scan(&lockedID)
				if errors.Is(err, sql.ErrNoRows) {
					err = nil
				}
			}
		}
	}
	if err != nil {
		return fail(err)
	}
	if err = ctx.Err(); err != nil {
		return fail(err)
	}
	if !stop() {
		return fail(ctx.Err())
	}
	return tx, release, nil
}

// Only a lazy Personal worker may release SQLite before fsync. The ID stripe,
// collection lease, index slot and running claim survive the publication.
func (cfg *APIConfig) beginIndexEffect(ctx context.Context, id string) (*sql.Tx, func(), func(), error) {
	unlock, done, err := cfg.writerSlots(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	tx, release, err := beginMemoryVectorEffect(ctx, cfg.DB, id)
	if err != nil {
		unlock()
		done()
		return nil, nil, nil, err
	}
	closeSource := func() {
		if release != nil {
			release()
			unlock()
			release = nil
		}
	}
	var published func()
	if cfg.indexWriter != nil && GetDBProvider() == DBSQLite {
		published = closeSource
	}
	return tx, published, func() { closeSource(); done() }, nil
}

func executeMemoryIndexJob(ctx context.Context, cfg APIConfig, job memoryindex.Job) error {
	return executeIndexEffect(ctx, cfg, job, nil)
}

func executeIndexEffect(ctx context.Context, cfg APIConfig, job memoryindex.Job, publishedType *sql.NullString) error {
	w := indexWork{job: job}
	if err := w.prepare(ctx, cfg); err != nil {
		return err
	}
	w.embed(ctx, nil)
	if w.err != nil {
		return w.err
	}
	return w.publish(ctx, cfg, publishedType)
}

func (w *indexWork) prepare(ctx context.Context, cfg APIConfig) error {
	job := w.job
	if cfg.Collections == nil || cfg.DB == nil {
		return fmt.Errorf("index dependencies unavailable")
	}
	if job.Operation == "delete_vector" {
		return nil
	}
	var key, value, owner, collection string
	err := cfg.DB.QueryRowContext(ctx, Q(`SELECT key,value,owner_id,collection_name FROM memories WHERE id=$1 AND superseded_by='' AND valid_until IS NULL`), job.MemoryID).Scan(&key, &value, &owner, &collection)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(key+"\x00"+value)))
	if digest != job.Digest || owner != job.OwnerID || collection != job.Collection {
		return nil
	}
	if cfg.EmbedClient == nil {
		return fmt.Errorf("embedding/index dependencies unavailable")
	}
	client, err := cfg.EmbedClient.ForCollection(cfg.Collections, memoryCollectionNameHTTP(collection))
	if err != nil {
		return err
	}
	if client.RoutingEnabled() && job.Model != "" && job.Model != client.Model() {
		return fmt.Errorf("queued encoder %q no longer matches collection encoder %q", job.Model, client.Model())
	}
	w.key, w.value, w.client = key, value, client
	return nil
}

func (w *indexWork) publish(ctx context.Context, cfg APIConfig, publishedType *sql.NullString) error {
	job := w.job
	// A repeated save may have re-armed the job while this worker waited.
	// Check under the same source fence as publication, including deletes.
	currentClaim := func(tx *sql.Tx) (bool, error) {
		if publishedType == nil || !cfg.MemoryIndexOutbox.RearmRunning {
			return true, nil
		}
		var current bool
		err := tx.QueryRowContext(ctx, Q(`SELECT EXISTS(SELECT 1 FROM memory_index_jobs
			WHERE id=$1 AND status='running' AND attempts=$2 AND next_run_at=$3 AND memory_id=$4
			AND operation=$5 AND digest=$6 AND collection_name=$7 AND owner_id=$8)`),
			job.ID, job.Attempts, job.NextRunAt, job.MemoryID, job.Operation, job.Digest, job.Collection, job.OwnerID).Scan(&current)
		return current, err
	}
	hash := sha256.Sum256([]byte(job.MemoryID))
	lock := &memoryVectorLocks[int(hash[0])%len(memoryVectorLocks)]
	if job.Operation == "delete_vector" {
		lock.Lock()
		defer lock.Unlock()
		tx, published, release, err := cfg.beginIndexEffect(ctx, job.MemoryID)
		if err != nil {
			return err
		}
		defer release()
		if current, err := currentClaim(tx); err != nil || !current {
			return err
		}
		var owner, collection, superseded string
		var validUntil sql.NullString
		err = tx.QueryRowContext(ctx, Q(`SELECT owner_id,collection_name,superseded_by,CAST(valid_until AS TEXT) FROM memories WHERE id=$1`), job.MemoryID).Scan(&owner, &collection, &superseded, &validUntil)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && (owner != job.OwnerID || collection != job.Collection || superseded == "" && !validUntil.Valid) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		present, err := cfg.Collections.HasRecordChecked(memoryCollectionNameHTTP(job.Collection), job.MemoryID)
		if err != nil && cfg.Collections.Lazy() {
			return err
		}
		if !present {
			if published != nil && job.Attempts > 1 {
				published()
				return cfg.Collections.SyncWAL(memoryCollectionNameHTTP(job.Collection))
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return cfg.Collections.DeletePublished(memoryCollectionNameHTTP(job.Collection), job.MemoryID, published)
	}
	if w.client == nil {
		return nil // inactive or superseded source
	}
	key, value, client, vec := w.key, w.value, w.client, w.vec
	owner, collection := job.OwnerID, job.Collection
	var typ string
	if job.Dimension > 0 && len(vec) != job.Dimension {
		return fmt.Errorf("embedding dimension %d, want %d", len(vec), job.Dimension)
	}
	hook, err := func() (func(), error) {
		lock.Lock()
		defer lock.Unlock()
		prepareErr := cfg.Collections.PrepareInsert(memoryCollectionNameHTTP(collection))
		tx, published, release, err := cfg.beginIndexEffect(ctx, job.MemoryID)
		if err != nil {
			return nil, err
		}
		defer release()
		if current, err := currentClaim(tx); err != nil || !current {
			return nil, err
		}
		// The embedding input is key/value. Publish the current SQL type.
		err = tx.QueryRowContext(ctx, Q(`SELECT type FROM memories WHERE id=$1 AND key=$2 AND value=$3 AND owner_id=$4 AND collection_name=$5 AND superseded_by='' AND valid_until IS NULL`), job.MemoryID, key, value, owner, collection).Scan(&typ)
		// A stale job is a no-op even if its old collection failed to open.
		if err == nil && prepareErr != nil {
			return nil, prepareErr
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		metadata := map[string]string{"key": key, "value": value, "type": typ, "owner_id": owner, "collection": collection, "memory_id": job.MemoryID}
		if version := client.ContractVersion(); version != "" {
			metadata["embedding_version"] = version
		}
		meta, _ := json.Marshal(metadata)
		hook, err := cfg.Collections.InsertPublished(memoryCollectionNameHTTP(collection), job.MemoryID, vec, meta, client.ContractVersion(), published)
		if err != nil {
			return nil, err
		}
		if !cfg.Collections.HasRecord(memoryCollectionNameHTTP(collection), job.MemoryID) {
			return nil, fmt.Errorf("vector absent after insert")
		}
		if published != nil && publishedType != nil {
			*publishedType = sql.NullString{String: typ, Valid: true}
		}
		return hook, nil
	}()
	if err != nil {
		return err
	}
	if hook != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		hook()
	}
	return nil
}

func memoryCollectionNameHTTP(collection string) string {
	if collection == "" {
		return "_memories"
	}
	return "_memories_" + collection
}
