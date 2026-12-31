//go:build v3bench

package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	mathrand "math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/driver"
	"github.com/stek0v/levara/pkg/bm25"
)

const projectDim = 256

func projectCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// All layouts share byte-identical native and lexical fixtures. Only SQL and
// index placement vary. E opens every index as a bounded eager control.
func projectPaths(root, mode string, id int) (string, string) {
	dir := filepath.Join(root, "projects", collectionName(id), ".levara")
	db := filepath.Join(root, "server.db")
	if mode == "A" || mode == "E" {
		dir = filepath.Join(root, "server", collectionName(id))
	}
	if mode == "C" {
		db = filepath.Join(dir, "project.db")
	}
	return dir, db
}

func projectVectors() [][]float32 {
	rng := mathrand.New(mathrand.NewSource(42))
	v := make([][]float32, 256)
	for i := range v {
		v[i] = gaussianVector(rng, projectDim)
	}
	return v
}

func projectSeed(t *testing.T, path string, count int) {
	projectCheck(t, os.MkdirAll(path, 0700))
	db, err := NewLevara(projectDim, filepath.Join(path, "meta.bin"))
	projectCheck(t, err)
	db.hnsw.randFloat64 = mathrand.New(mathrand.NewSource(43)).Float64
	idx := bm25.NewIndex()
	var batch []BatchItem
	for i, v := range projectVectors()[:count] {
		id := recordID(i)
		text := fmt.Sprintf("marker%d", i)
		batch = append(batch, BatchItem{ID: id, Vector: v, Data: map[string]string{"text": text}})
		idx.Add(id, text, "{}")
	}
	for _, err := range db.BatchInsert(batch) {
		projectCheck(t, err)
	}
	waitV3IndexReady(t, db, 10*time.Second)
	wal, err := os.ReadFile(db.WALPath())
	projectCheck(t, err)
	_, err = writeV3HNSWSnapshot(db, filepath.Join(path, hnswSnapshotFilename), wal)
	projectCheck(t, err)
	projectCheck(t, db.Close())
	projectCheck(t, bm25.SaveSnapshot(filepath.Join(path, "lex.jsonl"), idx))
}

func projectFixture(t *testing.T, root, seeds, mode string, inactive int) {
	for i := 0; i <= inactive; i++ {
		dir, dbPath := projectPaths(root, mode, i)
		projectCheck(t, os.MkdirAll(dir, 0700))
		source := "small"
		count := 1
		if i == 0 {
			source = "active"
			count = 256
		}
		for _, name := range []string{"meta.bin", "meta.bin.wal", hnswSnapshotFilename, "lex.jsonl"} {
			raw, err := os.ReadFile(filepath.Join(seeds, source, name))
			projectCheck(t, err)
			projectCheck(t, os.WriteFile(filepath.Join(dir, name), raw, 0600))
		}
		if mode == "B" || mode == "C" {
			projectCheck(t, os.WriteFile(filepath.Join(dir, "project.id"), []byte(collectionName(i)), 0600))
		}
		db, err := sql.Open("sqlite3", dbPath)
		projectCheck(t, err)
		tx, err := db.Begin()
		projectCheck(t, err)
		if i == 0 || mode == "C" {
			_, err = tx.Exec("CREATE TABLE memories(project TEXT, id TEXT, value TEXT NOT NULL, PRIMARY KEY(project,id))")
			projectCheck(t, err)
		}
		for j := 0; j < count; j++ {
			_, err = tx.Exec("INSERT INTO memories VALUES(?,?,?)", collectionName(i), recordID(j), collectionName(i)+"/"+recordID(j))
			projectCheck(t, err)
		}
		projectCheck(t, tx.Commit())
		projectCheck(t, db.Close())
	}
}

// Probe independent writers and a disconnected working copy on disposable data.
func projectIsolation(t *testing.T, root, mode string) {
	dir, path := projectPaths(root, mode, 0)
	_, other := projectPaths(root, mode, 1)
	writer := func(file string) *sql.DB {
		db, err := sql.Open("sqlite3", "file:"+file+"?mode=rw&_pragma=busy_timeout(0)")
		projectCheck(t, err)
		db.SetMaxOpenConns(1)
		return db
	}
	a, b := writer(path), writer(other)
	_, err := a.Exec("BEGIN IMMEDIATE")
	projectCheck(t, err)
	_, err = b.Exec("BEGIN IMMEDIATE")
	if mode == "C" {
		projectCheck(t, err)
		_, err = b.Exec("ROLLBACK")
		projectCheck(t, err)
	} else if !errors.Is(err, sqlite3.BUSY) {
		t.Fatalf("shared writer: %v", err)
	}
	_, err = a.Exec("ROLLBACK")
	projectCheck(t, err)
	projectCheck(t, a.Close())
	projectCheck(t, b.Close())

	// Withhold the central store. Only the project directory travels.
	moved := t.TempDir()
	if mode != "A" {
		newDir, _ := projectPaths(moved, mode, 0)
		projectCheck(t, os.MkdirAll(filepath.Dir(newDir), 0700))
		projectCheck(t, os.Rename(dir, newDir))
		idx, err := bm25.LoadSnapshot(filepath.Join(newDir, "lex.jsonl"))
		projectCheck(t, err)
		if len(idx.Search("marker0", 1)) != 1 {
			t.Fatal("missing local lexical entry")
		}
	}
	_, local := projectPaths(moved, mode, 0)
	db, err := sql.Open("sqlite3", "file:"+local+"?mode=ro")
	projectCheck(t, err)
	defer db.Close()
	var value string
	err = db.QueryRow("SELECT value FROM memories WHERE project=? AND id=?", collectionName(0), recordID(0)).Scan(&value)
	if mode == "C" {
		projectCheck(t, err)
		if value != collectionName(0)+"/"+recordID(0) {
			t.Fatal("wrong detached row")
		}
	} else if !errors.Is(err, sqlite3.CANTOPEN) {
		t.Fatalf("expected absent central SQL, got %v", err)
	}
}

func TestProjectStorageABC(t *testing.T) {
	if mode := os.Getenv("LEV_PROJECT_CHILD"); mode != "" {
		if !slices.Contains([]string{"A", "B", "C", "E"}, mode) {
			t.Fatal("invalid layout")
		}
		prefix, err := os.Getwd()
		projectCheck(t, err)
		root := filepath.Join(prefix, "work")
		capability := os.NewFile(3, "capability")
		if capability == nil {
			t.Fatal("missing parent capability")
		}
		defer capability.Close()
		projectCheck(t, validateV3BenchRoot(root, prefix, capability))
		measureProject(t, root, mode)
		return
	}
	seeds := t.TempDir()
	checkV3BenchDiskBudget(t, seeds)
	projectSeed(t, filepath.Join(seeds, "active"), 256)
	projectSeed(t, filepath.Join(seeds, "small"), 1)
	for _, n := range []int{1, 100, 500, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			modes := []string{"A", "B", "C"}
			if n <= 100 {
				modes = append(modes, "E")
			}
			dirs := map[string]string{}
			for _, mode := range modes {
				prefix := t.TempDir()
				dirs[mode] = prefix
				token := make([]byte, 32)
				_, err := rand.Read(token)
				projectCheck(t, err)
				projectCheck(t, os.WriteFile(filepath.Join(prefix, ".v3-bench-capability"), []byte(hex.EncodeToString(token)), 0600))
				root := filepath.Join(prefix, "work")
				start := time.Now()
				projectFixture(t, root, seeds, mode, n)
				t.Logf("BUILD %s %d %.3f %d", mode, n, milliseconds(time.Since(start)), directorySize(t, root))
				checkV3BenchDiskBudget(t, root)
			}
			var quality string
			for trial := 0; trial < 3; trial++ {
				for j := range modes {
					mode := modes[(trial+j)%len(modes)]
					cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProjectStorageABC$", "-test.v")
					cmd.Dir = dirs[mode]
					cmd.Env = append(os.Environ(), "LEV_PROJECT_CHILD="+mode)
					capFile, err := os.Open(filepath.Join(cmd.Dir, ".v3-bench-capability"))
					projectCheck(t, err)
					cmd.ExtraFiles = []*os.File{capFile}
					out, err := cmd.CombinedOutput()
					projectCheck(t, capFile.Close())
					if err != nil {
						t.Fatalf("%v: %s", err, out)
					}
					_, row, ok := strings.Cut(string(out), "MEASURE ")
					if !ok {
						t.Fatalf("missing result: %s", out)
					}
					row, _, _ = strings.Cut(row, "\n")
					fields := strings.Fields(row)
					if len(fields) != 9 {
						t.Fatal(row)
					}
					if quality == "" {
						quality = strings.Join(fields[7:], " ")
					}
					if strings.Join(fields[7:], " ") != quality || fields[7] == "0.0000" || fields[8] == "0.00000" {
						t.Fatalf("inconsistent ranking: %s", row)
					}
					t.Logf("RESULT %s %d %d %s", mode, n, trial+1, row)
				}
			}
			if n == 1 {
				for _, mode := range []string{"A", "B", "C"} {
					projectIsolation(t, filepath.Join(dirs[mode], "work"), mode)
				}
			}
		})
	}
}

type projectStore struct {
	native  *Levara
	lexical *bm25.Index
}

func measureProject(t *testing.T, root, mode string) {
	load := func(id int) projectStore {
		dir, _ := projectPaths(root, mode, id)
		if mode == "B" || mode == "C" {
			b, err := os.ReadFile(filepath.Join(dir, "project.id"))
			projectCheck(t, err)
			if string(b) != collectionName(id) {
				t.Fatal("wrong project")
			}
		}
		db, err := openV3SnapshotLevara(projectDim, filepath.Join(dir, "meta.bin"), filepath.Join(dir, hnswSnapshotFilename), false)
		projectCheck(t, err)
		idx, err := bm25.LoadSnapshot(filepath.Join(dir, "lex.jsonl"))
		projectCheck(t, err)
		return projectStore{db, idx}
	}
	sqlOpen := func(id int) *sql.DB {
		_, path := projectPaths(root, mode, id)
		db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
		projectCheck(t, err)
		return db
	}
	verify := func(db *sql.DB, p int, id string) {
		var value string
		err := db.QueryRow("SELECT value FROM memories WHERE project=? AND id=?", collectionName(p), id).Scan(&value)
		projectCheck(t, err)
		if value != collectionName(p)+"/"+id {
			t.Fatal("wrong SQL scope")
		}
	}
	first := func(s projectStore, db *sql.DB, id int, q []float32) {
		hits := s.native.Search(q, 1)
		words := s.lexical.Search("marker0", 1)
		if len(hits) != 1 || hits[0].ID != recordID(0) || len(words) != 1 || words[0].ID != hits[0].ID {
			t.Fatal("missing first hit")
		}
		verify(db, id, hits[0].ID)
	}
	query := projectVectors()[0]
	// Exclude fixture generation and query preparation from the cold read.
	cpu := processCPU(t)
	start := time.Now()
	var eager []projectStore
	if mode == "E" {
		entries, err := os.ReadDir(filepath.Join(root, "server"))
		projectCheck(t, err)
		for i := range entries {
			eager = append(eager, load(i))
		}
	}
	var current projectStore
	if mode == "E" {
		current = eager[0]
	} else {
		current = load(0)
	}
	opened := time.Since(start)
	db := sqlOpen(0)
	first(current, db, 0, query)
	elapsed := time.Since(start)
	cpu = processCPU(t) - cpu
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	rss := peakRSS(t)
	vectors := projectVectors()
	rng := mathrand.New(mathrand.NewSource(44))
	var latency []time.Duration
	var hits int
	var rr float64
	for range 100 {
		q := gaussianVector(rng, projectDim)
		distances := make([]float32, len(vectors))
		order := make([]int, len(vectors))
		for i, v := range vectors {
			order[i] = i
			distances[i] = dist(q, v)
		}
		sort.SliceStable(order, func(i, j int) bool { return distances[order[i]] < distances[order[j]] })
		tick := time.Now()
		result := current.native.Search(q, 10)
		if len(result) != 10 {
			t.Fatal("incomplete search")
		}
		verify(db, 0, result[0].ID)
		latency = append(latency, time.Since(tick))
		seen := make(map[string]bool)
		for k, r := range result {
			if seen[r.ID] {
				t.Fatalf("duplicate hit %s", r.ID)
			}
			seen[r.ID] = true
			if r.ID == recordID(order[0]) {
				rr += 1 / float64(k+1)
			}
			if k < 5 {
				for _, i := range order[:5] {
					if r.ID == recordID(i) {
						hits++
					}
				}
			}
		}
	}
	slices.Sort(latency)
	tick := time.Now()
	if mode == "E" {
		current = eager[1]
	} else {
		projectCheck(t, current.native.Close())
		current = load(1)
	}
	if mode == "C" {
		projectCheck(t, db.Close())
		db = sqlOpen(1)
	}
	first(current, db, 1, query)
	switched := time.Since(tick)
	if current.native.Count() != 1 || current.lexical.Len() != 1 {
		t.Fatal("wrong secondary index")
	}
	if mode == "E" {
		for _, s := range eager {
			projectCheck(t, s.native.Close())
		}
	} else {
		projectCheck(t, current.native.Close())
	}
	projectCheck(t, db.Close())
	fmt.Printf("MEASURE %.4f %.4f %.4f %.4f %.4f %d %d %.4f %.5f\n", milliseconds(opened), milliseconds(elapsed), milliseconds(cpu), milliseconds(percentile(latency, 0.95)), milliseconds(switched), stats.HeapAlloc, rss, float64(hits)/500, rr/100)
}
