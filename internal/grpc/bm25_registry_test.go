package grpc

import (
	"testing"

	"github.com/stek0v/levara/pkg/bm25"
)

func TestServiceSharesInjectedBM25Registry(t *testing.T) {
	indexes := bm25.NewIndexRegistry()
	preloaded := indexes.GetOrCreate("existing", nil)
	svc := NewServiceWithBM25(nil, nil, 128, indexes)
	if svc.BM25Indexes() != indexes || svc.getBM25Index("existing") != preloaded {
		t.Fatal("gRPC replaced the server's registry or its preloaded index")
	}
	if created := svc.getBM25Index("new"); indexes.Get("new") != created {
		t.Fatal("gRPC index invisible to other transports")
	}
	other := NewService(nil, nil, 128)
	if other.BM25Indexes() == nil || other.BM25Indexes().Len() != 0 {
		t.Fatal("default service must have its own empty registry")
	}
}
