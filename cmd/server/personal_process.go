package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/stek0v/levara/pkg/embed"
)

func personalWorker() bool { return os.Getenv("LEVARA_PERSONAL_SOCKET") != "" }

// Check the selected database before native WAL replay can rebuild metadata.
func verifyPersonalDB() error {
	db, err := sql.Open("sqlite3", "file:data/levara.db?mode=rw")
	if err != nil {
		return err
	}
	defer db.Close()
	return bindPersonalDB(db)
}

// The manifest travels with the directory. A transplanted or empty database
// must not silently acquire the identity of an existing project.
func bindPersonalDB(db *sql.DB) error {
	id := os.Getenv("LEVARA_PERSONAL_ID")
	if _, err := uuid.Parse(id); err != nil {
		return err
	}
	if os.Getenv("LEVARA_PERSONAL_INIT") == "1" {
		if _, err := db.Exec("CREATE TABLE personal_project (singleton INTEGER PRIMARY KEY CHECK(singleton=1), id TEXT NOT NULL)"); err != nil {
			return err
		}
		_, err := db.Exec("INSERT INTO personal_project VALUES (1, ?)", id)
		return err
	}
	var stored string
	if err := db.QueryRow("SELECT id FROM personal_project WHERE singleton=1").Scan(&stored); err != nil {
		return err
	}
	if stored != id {
		return errors.New("project database ID mismatch")
	}
	return nil
}

func listenHTTP(app *fiber.App, addr string, db *sql.DB) error {
	if !personalWorker() {
		return app.Listen(addr)
	}
	if db == nil {
		return errors.New("personal database unavailable")
	}
	var ready int
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM memories LIMIT 1)").Scan(&ready); err != nil {
		return err
	}
	ln, err := net.Listen("unix", os.Getenv("LEVARA_PERSONAL_SOCKET"))
	if err != nil {
		return err
	}
	defer os.Remove(filepath.Dir(ln.Addr().String())) // orphaned empty runtime directory
	defer ln.Close()
	return app.Listener(&personalListener{Listener: ln})
}

// Dial can succeed before fasthttp has registered the listener. Only act
// on supervisor EOF once Shutdown will actually close this listener.
type personalListener struct {
	net.Listener
	once sync.Once
}

func (l *personalListener) Accept() (net.Conn, error) {
	l.once.Do(func() {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			self, _ := os.FindProcess(os.Getpid())
			_ = self.Signal(syscall.SIGTERM)
		}()
	})
	return l.Listener.Accept()
}

type personalProcess struct {
	socket  string
	cmd     *exec.Cmd
	control io.WriteCloser
	done    chan struct{}
	err     error
}

// Older Personal workers exhausted retries against an empty URL. Only repair
// those exact unbound jobs, preserving real provider failures and job IDs.
func resumePersonalIndex(db *sql.DB) error {
	const emptyURL = `batch [0:1]: embedding provider failed: http request: Post "": unsupported protocol scheme ""`
	_, err := db.Exec(`UPDATE memory_index_jobs SET status='pending', attempts=0,
		next_run_at='', last_error='', updated_at=?
		WHERE operation='upsert_vector' AND embed_model='' AND status IN ('failed','dead_letter') AND last_error=?`,
		time.Now().UTC().Format(time.RFC3339Nano), emptyURL)
	return err
}

func startPersonalProcess(dir, id string, init bool, embedding personalEmbedding, idle time.Duration) (*personalProcess, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// Keep the socket short even on macOS and independent of the project path.
	runtimeDir, err := os.MkdirTemp("/tmp", "lv-personal-")
	if err != nil {
		return nil, err
	}
	socket := filepath.Join(runtimeDir, "server.sock")
	// Relative paths avoid SQLite URI interpretation of ?, # and % in the root.
	cmd := exec.Command(exe, "-profile=standalone", "-standalone", "-shards=1",
		"-node-id=personal", "-data-dir=data", "-port=0", "-grpc-port=0",
		"-hnsw-snapshots", "-embed-keepalive-interval=0",
		"-project-idle-timeout="+idle.String(),
		"-mcp-audit-log=-")
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	cmd.Env = []string{"DB_PROVIDER=sqlite", "LEVARA_PROFILE=personal", "LEVARA_MCP_TOOLSET=core",
		"LEVARA_COGNIFY_RESUME=0", "LEVARA_PERSONAL_ID=" + id, "LEVARA_PERSONAL_SOCKET=" + socket,
		"JWT_SECRET=" + uuid.NewString(), "HOME=" + runtimeDir, "TMPDIR=" + runtimeDir}
	if idle > 0 {
		// Limit transient heap growth when replay overlaps indexing.
		cmd.Env = append(cmd.Env, "GOGC=70")
	}
	if init {
		cmd.Env = append(cmd.Env, "LEVARA_PERSONAL_INIT=1")
	} else if embedding.endpoint != "" {
		cmd.Args = append(cmd.Args, "-embed-endpoint="+embedding.endpoint, "-embed-model="+embedding.model, fmt.Sprintf("-dim=%d", embedding.dim))
		// Enable the existing model and dimension checks with a single trusted encoder.
		cmd.Env = append(cmd.Env, "LEVARA_EMBEDDING_ROUTES={}")
		if embedding.model == embed.E5Model {
			switch mode := os.Getenv("LEVARA_PERSONAL_REFINE"); mode {
			case "1", "trace", "hybrid", "hybrid-trace":
				cmd.Env = append(cmd.Env, "LEVARA_PERSONAL_REFINE="+mode)
			}
		}
	}
	if !init && os.Getenv("LEVARA_PERSONAL_REFINE") == "incremental" && (embedding.endpoint == "" || embedding.model == embed.E5Model) {
		cmd.Env = append(cmd.Env, "LEVARA_PERSONAL_REFINE=incremental", "LEVARA_PERSONAL_BM25_IDLE="+idle.String())
	}
	control, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		os.RemoveAll(runtimeDir)
		return nil, err
	}
	p := &personalProcess{socket: socket, cmd: cmd, control: control, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		os.RemoveAll(runtimeDir)
		close(p.done)
	}()
	deadline := time.NewTimer(45 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-p.done:
			return nil, fmt.Errorf("personal server stopped before readiness: %v", p.err)
		case <-deadline.C:
			_ = p.stop()
			return nil, errors.New("personal server startup timeout")
		case <-tick.C:
			if conn, err := net.DialTimeout("unix", socket, time.Second); err == nil {
				conn.Close()
				return p, nil
			}
		}
	}
}

// Wait reaps the process before any new writer is admitted to this root.
func (p *personalProcess) stop() error {
	_ = p.control.Close()
	select {
	case <-p.done:
		return p.err
	case <-time.After(25 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
		return errors.New("personal server did not shut down cleanly")
	}
}
