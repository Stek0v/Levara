package grpc

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/bm25"
	pb "github.com/stek0v/levara/proto/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLazyReadEvictAndReopen(t *testing.T) {
	cm, err := store.NewCollectionManagerWithOptions(2, t.TempDir(), store.CollectionManagerOptions{Lazy: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()
	svc := NewService(cm, nil, 2)
	dir := t.TempDir()
	disk := bm25.NewSnapshotStore(dir)
	if err := disk.RegisterLazy(svc.BM25Indexes()); err != nil {
		t.Fatal(err)
	}
	svc.SetBM25Store(disk)
	if err := cm.Insert("docs", "one", []float32{1, 0}, nil); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	add := &pb.BM25IndexReq{Collection: "docs", Items: []*pb.IndexItem{{Id: "one", Text: "violet"}}}
	if _, err := svc.BM25Index(ctx, add); err != nil {
		t.Fatal(err)
	}
	search := &pb.BM25SearchReq{Collection: "docs", Query: "violet"}
	for range 2 {
		r, err := svc.GetByID(ctx, &pb.GetByIDReq{Collection: "docs", Ids: []string{"one"}})
		if err != nil || len(r.Records) != 1 || !r.Records[0].Found {
			t.Fatalf("native read %v: %v", r, err)
		}
		hits, err := svc.BM25Search(ctx, search)
		if err != nil || len(hits.Results) != 1 || hits.Results[0].Id != "one" {
			t.Fatalf("lexical read %v: %v", hits, err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			n, err := cm.EvictIdle(time.Now().Add(time.Hour))
			if err != nil || time.Now().After(deadline) {
				t.Fatalf("evict native: %v", err)
			}
			if n == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if n, err := svc.BM25Indexes().EvictIdle(time.Now().Add(time.Hour)); err != nil || n != 1 {
			t.Fatalf("evict lexical %d: %v", n, err)
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("journal %v: %v", files, err)
	}
	if err := os.WriteFile(files[0], []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BM25Search(ctx, search); status.Code(err) != codes.Internal {
		t.Fatalf("broken journal lookup: %v", err)
	}
	if _, err := svc.BM25Index(ctx, add); status.Code(err) != codes.Internal {
		t.Fatalf("broken journal write: %v", err)
	}
}
