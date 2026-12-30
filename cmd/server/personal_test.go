package main

import (
	"database/sql"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/backup"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/memoryindex"

	"github.com/google/uuid"
)

func TestPersonalEmbeddingFlags(t *testing.T) {
	const endpoint = "-embed-endpoint=http://127.0.0.1:9101/v1/embeddings"
	for _, tt := range []struct {
		action  string
		args    []string
		model   string
		dim     int
		invalid bool
	}{
		{"serve", nil, "", 0, false},
		{"serve", []string{endpoint}, embed.GemmaModel, 768, false},
		{"serve", []string{endpoint, "-embed-model=" + embed.E5Model}, embed.E5Model, 768, false},
		{"serve", []string{"-embed-model=custom", endpoint}, "custom", 128, false},
		{"serve", []string{endpoint, "-embed-model="}, "", 0, true},
		{"serve", []string{endpoint, "-embed-dim=128"}, "", 0, true},
		{"serve", []string{"-embed-endpoint=https://example.org"}, "", 0, true},
		{"migrate", []string{endpoint}, "", 0, true},
		{"migrate", []string{endpoint, "-embed-model=" + embed.E5Model}, embed.E5Model, 768, false},
	} {
		var cfg personalEmbedding
		err := cfg.parse(flag.NewFlagSet("personal", flag.ContinueOnError), tt.action, tt.args)
		if (err != nil) != tt.invalid || err == nil && (cfg.model != tt.model || cfg.dim != tt.dim) {
			t.Errorf("%s %v: got %+v, error %v", tt.action, tt.args, cfg, err)
		}
	}
}

func TestPersonalEmbedding(t *testing.T) {
	const local = "http://127.0.0.1:9101/v1/embeddings"
	for _, cfg := range []personalEmbedding{{}, {local, "lab", 128}, {"http://[::1]:9101", "lab", 768}} {
		if err := cfg.validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, cfg := range []personalEmbedding{
		{local, "", 0}, {"", "lab", 0}, {local, " ", 0}, {local, embed.GemmaModel, 128}, {local, embed.E5Model, 128},
		{local, "lab", 256}, {"", "", 768}, {"http://example.org", "lab", 0}, {"http://user@127.0.0.1", "lab", 0},
		{"file:///tmp", "lab", 0}, {local + "?token=no", "lab", 0},
	} {
		if cfg.validate() == nil {
			t.Errorf("accepted %+v", cfg)
		}
	}
	for model, want := range map[string]int{embed.GemmaModel: 768, embed.E5Model: 768, "lab": 128} {
		cfg := personalEmbedding{endpoint: local, model: model}
		if err := cfg.validate(); err != nil || cfg.dim != want {
			t.Fatalf("%s: dim=%d error=%v", model, cfg.dim, err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Error("forwarded embedding request")
			return
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	if _, err := embed.NewClient(server.URL, "lab", 1, 1).WithoutRedirects().EmbedSingle(t.Context(), "test"); err == nil {
		t.Fatal("accepted redirect")
	}
}

func TestPersonalBinding(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "registry.json")
	r, err := loadPersonalRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	old := filepath.Join(root, "old")
	if err = os.Mkdir(old, 0700); err != nil {
		t.Fatal(err)
	}
	if err = r.bind(id, old, false); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(root, "new")
	if err = r.bind(id, moved, true); err == nil {
		t.Fatal("replaced existing project")
	}
	if err = os.Rename(old, moved); err != nil {
		t.Fatal(err)
	}
	if err = r.bind(id, moved, false); err == nil {
		t.Fatal("moved without confirmation")
	}
	if err = r.bind(id, moved, true); err != nil {
		t.Fatal(err)
	}
	if err = r.bind(uuid.NewString(), moved, false); err == nil {
		t.Fatal("replaced project ID")
	}
	r, err = loadPersonalRegistry(path)
	if err != nil || len(r.projects) != 1 || r.projects[id] != moved {
		t.Fatalf("binding did not survive reload: %v", err)
	}
	if err = os.WriteFile(path, []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = loadPersonalRegistry(path); err == nil {
		t.Fatal("invalid registry accepted")
	}
}

func TestPersonalMemoryFilter(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE memories(id TEXT PRIMARY KEY, key TEXT, value TEXT,
		owner_id TEXT, collection_name TEXT, superseded_by TEXT, valid_until TEXT);
		INSERT INTO memories VALUES ('1','k','new','agent','local','',NULL),
		('2','k','new','agent','other','',NULL),('3','k','new','agent','local','4',NULL),
		('4','k','new','agent','local','',NULL)`); err != nil {
		t.Fatal(err)
	}
	filter := personalMemoryFilter(db)
	meta := func(id string) []byte {
		return []byte(`{"memory_id":"` + id + `","key":"k","value":"new","owner_id":"agent"}`)
	}
	hits := []store.VectroRecord{
		{ID: "1", Data: []byte(`{"memory_id":"1","key":"k","value":"old","owner_id":"agent"}`)},
		{ID: "2", Data: meta("2")}, {ID: "3", Data: meta("3")}, {ID: "4", Data: meta("4")},
		{ID: "missing", Data: meta("missing")}, {ID: "1"}, {ID: "1", Data: []byte(`{"memory_id":"1","key":"k","value":"new"}`)},
		{ID: "1", Data: meta("1")},
	}
	if all, err := filter("documents", hits); err != nil || len(all) != len(hits) {
		t.Fatalf("non-memory results changed: %v %v", all, err)
	}
	got, err := filter("_memories_local", hits)
	if err != nil || len(got) != 2 || got[0].ID != "4" || got[1].ID != "1" {
		t.Fatalf("unexpected active candidates: %v %v", got, err)
	}
}

func TestPersonalPendingEncoder(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := memoryindex.NewStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO memory_index_jobs
		(id,memory_id,operation,digest,status,embed_model,embed_dimension,created_at,updated_at)
		VALUES ('1','a','upsert_vector','v1','running','small',128,'',''),
		('2','b','upsert_vector','v2','pending','',0,'','')`); err != nil {
		t.Fatal(err)
	}
	if checkPersonalPendingEncoder(db, "small", 768) == nil || checkPersonalPendingEncoder(db, "other", 128) == nil {
		t.Fatal("accepted a job from an incompatible space")
	}
	if err := checkPersonalPendingEncoder(db, "small", 128); err != nil {
		t.Fatal(err)
	}
}

func TestPersonalDatabaseIdentity(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("LEVARA_PERSONAL_ID", uuid.NewString())
	t.Setenv("LEVARA_PERSONAL_INIT", "0")
	if bindPersonalDB(db) == nil {
		t.Fatal("adopted empty database")
	}
	t.Setenv("LEVARA_PERSONAL_INIT", "1")
	if err = bindPersonalDB(db); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEVARA_PERSONAL_INIT", "0")
	if err = bindPersonalDB(db); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEVARA_PERSONAL_ID", uuid.NewString())
	if bindPersonalDB(db) == nil {
		t.Fatal("accepted another project's database")
	}
}

func TestPersonalTransferCommit(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no Personal writer lock")
	}
	base := t.TempDir()
	id := uuid.NewString()
	source := filepath.Join(base, "old")
	dest := filepath.Join(base, "new")
	dir := filepath.Join(dest, ".levara")
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	lease, err := backup.AcquireWriterLease(data)
	if err != nil {
		t.Fatal(err)
	}
	wal := filepath.Join(data, "levara.db-wal")
	if err := os.WriteFile(wal, []byte("last committed turn"), 0600); err != nil {
		t.Fatal(err)
	}
	sum, err := transferDigest(dir, id, source)
	if err != nil {
		t.Fatal(err)
	}
	ticket := &personalTransfer{Version: 1, ID: id, Source: source, Digest: sum}
	state := filepath.Join(base, "state")
	r, err := loadPersonalRegistry(filepath.Join(state, "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	r.projects[id] = source
	if err = r.adopt(dest, id, true, ticket); !errors.Is(err, backup.ErrSourceActive) {
		t.Fatalf("writer lock: %v", err)
	}
	if err = lease.Close(); err != nil {
		t.Fatal(err)
	}
	// No registry directory. A failed publish must preserve both source binding and bytes.
	if err = r.adopt(dest, id, true, ticket); err == nil || r.projects[id] != source {
		t.Fatal("failed transfer was published")
	}
	if err = os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err = r.adopt(dest, id, true, ticket); err != nil {
		t.Fatal(err)
	}
	// Simulate exit before the first worker, then consumption of the WAL.
	if err = os.Remove(wal); err != nil {
		t.Fatal(err)
	}
	reopened, err := loadPersonalRegistry(r.file)
	if err != nil || reopened.projects[id] != dest {
		t.Fatalf("lost verified root after restart: %v", err)
	}
}

func TestPersonalEvidenceScope(t *testing.T) {
	dir := "/home/lab/.levara"
	for _, suffix := range []string{"data/workspace/projects/lab/main/a.md", "data/uploads/report.bin"} {
		if got := portableEvidence(dir, "file://"+dir+"/"+suffix); got != "file://"+suffix {
			t.Fatal(got)
		}
	}
	for _, uri := range []string{
		"file:///other/.levara/data/workspace/projects/lab/main/a.md",
		"file:///home/lab/.levara/data/workspace/projects/../outside",
		"file:///home/lab/.levara/data/workspace/.kb/audit",
		"file:///home/lab/.levara/data/uploads-old/file",
		"file:///home/lab/.levara/data/levara.db",
		"storage://opaque", "file://data/uploads/report.bin",
	} {
		if got := portableEvidence(dir, uri); got != uri {
			t.Fatalf("unexpected mapping %q to %q", uri, got)
		}
	}
}

func TestPersonalIndexDuty(t *testing.T) {
	for _, v := range []string{"0", "-1", "101", "x"} {
		t.Setenv("LEVARA_PERSONAL_INDEX_DUTY", v)
		if err := runPersonal([]string{"serve", "unexpected"}); err == nil || err.Error() != "LEVARA_PERSONAL_INDEX_DUTY must be an integer from 1 to 100" {
			t.Errorf("duty %q: %v", v, err)
		}
	}
}
