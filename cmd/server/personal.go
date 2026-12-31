package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/stek0v/levara/pkg/backup"
	"github.com/stek0v/levara/pkg/embed"
)

// A connection to the per-user registry owns exactly one project reference.
// EOF releases it even if the stdio client dies without sending a close.
type personalRequest struct {
	Action   string            `json:"action"`
	Project  string            `json:"project,omitempty"`
	ID       string            `json:"id,omitempty"`
	Move     bool              `json:"move,omitempty"`
	Transfer *personalTransfer `json:"transfer,omitempty"`
}
type personalInfo struct {
	Path    string `json:"path"`
	PID     int    `json:"pid"`
	Clients int    `json:"clients"`
}
type personalReply struct {
	Error    string            `json:"error,omitempty"`
	ID       string            `json:"id,omitempty"`
	Socket   string            `json:"socket,omitempty"`
	Transfer *personalTransfer `json:"transfer,omitempty"`
}

type personalEmbedding struct {
	endpoint, model string
	dim             int
}

func (e *personalEmbedding) validate() error {
	if e.endpoint == "" && e.model == "" && e.dim == 0 {
		return nil
	}
	fixed768 := e.model == embed.GemmaModel || e.model == embed.E5Model
	if e.dim == 0 {
		e.dim = 128
		if fixed768 {
			e.dim = embed.GemmaDimensions
		}
	}
	if e.dim != 128 && e.dim != 768 || fixed768 && e.dim != embed.GemmaDimensions {
		return errors.New("personal -embed-dim must be 128 or 768 (EmbeddingGemma 2 and E5 with role prompts require 768)")
	}
	u, err := url.Parse(e.endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !net.ParseIP(u.Hostname()).IsLoopback() ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || e.model == "" ||
		strings.TrimSpace(e.model) != e.model {
		return errors.New("personal embeddings require a loopback -embed-endpoint and -embed-model")
	}
	return nil
}

const personalDefaultModel = embed.GemmaModel

// Resolve the optional name only for a server with a configured endpoint.
// Offline migrations must always identify their target encoder explicitly.
func (e *personalEmbedding) parse(fs *flag.FlagSet, action string, args []string) error {
	if action == "serve" || action == "migrate" {
		fs.StringVar(&e.endpoint, "embed-endpoint", "", "local embedding API URL (loopback IP only)")
		help := "local embedding model (required for migration)"
		if action == "serve" {
			help = "local embedding model (default with -embed-endpoint: " + personalDefaultModel + ")"
		}
		fs.Func("embed-model", help, func(name string) error {
			if name == "" {
				return errors.New("empty embedding model")
			}
			e.model = name
			return nil
		})
		fs.IntVar(&e.dim, "embed-dim", 0, "embedding dimensions (128 or 768, default 768 for EmbeddingGemma 2 or E5 with role prompts, 128 otherwise)")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if action == "serve" && e.endpoint != "" && e.model == "" {
		e.model = personalDefaultModel
	}
	return e.validate()
}

func runPersonal(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: levara-server personal serve|list|prepare|migrate|mcp [-state directory] [-project directory | -id uuid]")
	}
	fs := flag.NewFlagSet("personal", flag.ContinueOnError)
	state := fs.String("state", "", "private registry directory (default: user config/levara/personal)")
	req := personalRequest{Action: args[0]}
	var idle time.Duration
	if req.Action == "serve" {
		fs.DurationVar(&idle, "project-idle-timeout", 5*time.Minute, "unload inactive named collections after this duration (0 loads all at startup)")
	}
	var memoryMiB int64
	if req.Action == "migrate" {
		fs.Int64Var(&memoryMiB, "memory-mib", 64, "Go memory target for this offline migration in MiB (respects a lower GOMEMLIMIT)")
	}
	fs.StringVar(&req.Project, "project", "", "trusted local project directory")
	fs.StringVar(&req.ID, "id", "", "registered project ID")
	fs.BoolVar(&req.Move, "move", false, "confirm relocation to -project after the old root disappeared")
	receipt := fs.String("transfer", "", "trusted JSON receipt from personal prepare -id UUID")
	var embedding personalEmbedding
	if err := embedding.parse(fs, req.Action, args[1:]); err != nil {
		return err
	}
	if req.Action == "serve" {
		if duty := intEnv("LEVARA_PERSONAL_INDEX_DUTY", -1); os.Getenv("LEVARA_PERSONAL_INDEX_DUTY") != "" && (duty < 1 || duty > 100) {
			return errors.New("LEVARA_PERSONAL_INDEX_DUTY must be an integer from 1 to 100")
		}
	}
	if idle < 0 {
		return errors.New("-project-idle-timeout must be non-negative")
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected personal arguments")
	}
	if *receipt != "" {
		if req.Action != "mcp" || req.Project == "" {
			return errors.New("-transfer requires personal mcp -project")
		}
		raw, err := os.ReadFile(*receipt)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &req.Transfer); err != nil || req.Transfer == nil {
			return errors.New("invalid transfer receipt")
		}
	}
	if *state == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		*state = filepath.Join(base, "levara", "personal")
	}
	if req.Action == "serve" {
		if err := os.MkdirAll(*state, 0700); err != nil {
			return err
		}
	}
	if err := privateDir(*state); err != nil {
		return err
	}
	if req.Action == "migrate" {
		if req.ID == "" || req.Project != "" || req.Move || embedding.dim != 768 {
			return errors.New("personal migrate requires -id, a loopback embedding endpoint and a 768-dimensional target")
		}
		if memoryMiB <= 0 || memoryMiB > math.MaxInt64>>20 {
			return errors.New("invalid migration -memory-mib")
		}
		// This command is a separate offline process. Never change worker or registry GC policy.
		previous := debug.SetMemoryLimit(-1)
		debug.SetMemoryLimit(min(previous, memoryMiB<<20))
		defer debug.SetMemoryLimit(previous)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		receipt, err := migratePersonal(ctx, *state, req.ID, embedding)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(receipt)
	}
	socket := filepath.Join(*state, "registry.sock")
	if req.Action == "serve" {
		return servePersonal(*state, socket, embedding, idle)
	}
	if req.Action != "mcp" && req.Action != "prepare" && req.Action != "list" {
		return errors.New("expected personal serve, list, prepare, migrate or mcp")
	}
	if req.Project != "" {
		root, err := filepath.Abs(req.Project)
		if err != nil {
			return err
		}
		req.Project = root
	}
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err = json.NewEncoder(conn).Encode(req); err != nil {
		return err
	}
	if req.Action == "list" {
		_, err = io.Copy(os.Stdout, conn)
		return err
	}
	dec := json.NewDecoder(conn)
	var opened personalReply
	if err = dec.Decode(&opened); err != nil {
		return err
	}
	if opened.Error != "" {
		return errors.New(opened.Error)
	}
	if req.Action == "prepare" {
		return json.NewEncoder(os.Stdout).Encode(opened.Transfer)
	}
	tr := &http.Transport{MaxIdleConnsPerHost: 1, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", opened.Socket)
	}}
	b := bridge{backend: "http://localhost/mcp", client: &http.Client{Transport: tr, Timeout: 30 * time.Second}}
	go watchParent(os.Getppid())
	finished := make(chan error, 1)
	go func() { finished <- b.run(os.Stdin, os.Stdout) }()
	closed := make(chan error, 1)
	go func() {
		var reply personalReply
		err := dec.Decode(&reply)
		if reply.Error != "" {
			err = errors.New(reply.Error)
		}
		closed <- err
	}()
	select {
	case err := <-finished:
		// The Unix socket belongs to this project session only.
		tr.CloseIdleConnections()
		_, writeErr := conn.Write([]byte{0})
		return errors.Join(err, writeErr, <-closed)
	case err := <-closed:
		return errors.Join(errors.New("personal session ended unexpectedly"), err)
	}
}

func servePersonal(dir, socket string, embedding personalEmbedding, idle time.Duration) error {
	lease, err := backup.AcquireWriterLease(dir)
	if err != nil {
		return err
	}
	defer lease.Close()
	r, err := loadPersonalRegistry(filepath.Join(dir, "registry.json"))
	if err != nil {
		return err
	}
	r.embedding = embedding
	r.idle = idle
	if st, err := os.Lstat(socket); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return errors.New("registry socket path occupied")
		}
		if err = os.Remove(socket); err != nil {
			return err
		}
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer ln.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, func() { ln.Close() })
	var clients sync.WaitGroup
	var firstFailure sync.Once
	var shutdownErr error
	for {
		conn, err := ln.Accept()
		if err != nil {
			stop()
			clients.Wait()
			if errors.Is(err, net.ErrClosed) {
				return shutdownErr
			}
			return errors.Join(err, shutdownErr)
		}
		clients.Go(func() {
			defer conn.Close()
			cancel := context.AfterFunc(ctx, func() { conn.Close() })
			defer cancel()
			if err := r.handle(conn); err != nil && ctx.Err() != nil {
				firstFailure.Do(func() { shutdownErr = err })
			}
		})
	}
}

func (r *personalRegistry) handle(conn net.Conn) error {
	out := json.NewEncoder(conn)
	fail := func(err error) { _ = out.Encode(personalReply{Error: err.Error()}) }
	var req personalRequest
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err := json.NewDecoder(io.LimitReader(conn, 16384)).Decode(&req); err != nil {
		fail(err)
		return nil
	}
	conn.SetDeadline(time.Time{})
	if req.Action == "list" {
		r.mu.Lock()
		list := make(map[string]personalInfo, len(r.projects))
		for id, path := range r.projects {
			info := personalInfo{Path: path}
			if s := r.active[path]; s != nil {
				info.PID = s.pid
				info.Clients = s.refs
			}
			list[id] = info
		}
		r.mu.Unlock()
		_ = out.Encode(list)
		return nil
	}
	if req.Action == "prepare" {
		if req.Project != "" || req.Move || req.Transfer != nil {
			fail(errors.New("use prepare -id UUID only"))
			return nil
		}
		t, err := r.prepare(req.ID)
		if err != nil {
			fail(err)
			return nil
		}
		_ = out.Encode(personalReply{Transfer: t})
		return nil
	}
	if req.Action != "mcp" {
		fail(fmt.Errorf("unknown personal action %q", req.Action))
		return nil
	}
	path, s, err := r.reserve(req)
	if err != nil {
		fail(err)
		return nil
	}
	reply, err := r.open(path, s, req)
	if err != nil {
		releaseErr := r.release(path, s)
		fail(errors.Join(err, releaseErr))
		return releaseErr
	}
	if out.Encode(reply) == nil {
		// Invalidate every attachment if the child dies, even when the
		// client keeps stdin open indefinitely.
		detached := make(chan struct{})
		go func(exited <-chan struct{}) {
			select {
			case <-exited:
				conn.SetReadDeadline(time.Now())
			case <-detached:
			}
		}(s.process.done)
		var closeByte [1]byte
		_, _ = conn.Read(closeByte[:])
		close(detached)
	}
	if err = r.release(path, s); err != nil {
		fail(err)
		return err
	}
	_ = out.Encode(personalReply{})
	return nil
}
