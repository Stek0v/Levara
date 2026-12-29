package main

import (
	"context"
	"log"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/bm25"
)

func startIdleEviction(timeout time.Duration, native *store.CollectionManager, lexical *bm25.IndexRegistry) func() {
	if timeout <= 0 {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(max(time.Second, min(timeout, time.Minute)))
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				before := now.Add(-timeout)
				n, err := native.EvictIdle(before)
				if err != nil {
					log.Printf("native idle eviction: %v", err)
				}
				m, err := lexical.EvictIdle(before)
				if err != nil {
					log.Printf("BM25 idle eviction: %v", err)
				}
				if n+m > 0 {
					log.Printf("idle eviction: native=%d bm25=%d", n, m)
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}
