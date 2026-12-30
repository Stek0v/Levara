package store

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
)

func TestCreateWithContractAndVersionedInsert(t *testing.T) {
	cm, err := NewCollectionManager(2, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()
	contracts := []EmbeddingContract{
		{Encoder: "old", Dim: 2, Pooling: "mean"},
		{Encoder: "new", Dim: 2, Pooling: "mean"},
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, c := range contracts {
		wg.Go(func() {
			<-start
			if err := cm.CreateWithContract("target", c); err != nil && !errors.Is(err, ErrEmbeddingContractMismatch) {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
	winning := cm.GetMeta("target").EmbeddingVersion
	if winning != contracts[0].Fingerprint() && winning != contracts[1].Fingerprint() {
		t.Fatal("neither requested contract is active")
	}
	for i, c := range contracts {
		err := cm.CreateWithContract("target", c)
		if (err == nil) != (c.Fingerprint() == winning) {
			t.Fatalf("contract %d: unexpected create/reuse error %v", i, err)
		}
	}
	raw := json.RawMessage(`"bWVtMCBwYXlsb2Fk"`)
	v := []float32{1, 0}
	if err := cm.InsertWithVersion("target", "mem0", v, raw, winning); err != nil {
		t.Fatal(err)
	}
	if err := cm.InsertWithVersion("target", "nil", v, json.RawMessage("null"), winning); err != nil {
		t.Fatal(err)
	}
	for _, c := range contracts {
		if c.Fingerprint() == winning {
			continue
		}
		hook, err := cm.InsertDeferredHookWithVersion("target", "stale", v, raw, c.Fingerprint())
		if !errors.Is(err, ErrEmbeddingContractMismatch) || hook != nil || cm.HasRecord("target", "stale") {
			t.Fatalf("stale encoder wrote opaque payload: %v", err)
		}
		if err := cm.CreateWithContract("target", c); !errors.Is(err, ErrEmbeddingContractMismatch) || cm.GetMeta("target").EmbeddingVersion != winning {
			t.Fatalf("filled target was relabelled: %v", err)
		}
	}
	ids, _, metas, err := cm.AllRecords("target")
	if err != nil || len(ids) != 2 {
		t.Fatalf("records %v: %v", ids, err)
	}
	for i, id := range ids {
		if id == "nil" && string(metas[i]) != "null" || id == "mem0" && string(metas[i]) != string(raw) {
			t.Errorf("%s payload changed to %s", id, metas[i])
		}
	}
}
