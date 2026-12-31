package fullsync

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func TestConcurrentSyncResults(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "wal"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("record"); err != nil {
		t.Fatal(err)
	}
	fd := f.Fd()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := Sync(^uintptr(0)); err != syscall.EBADF {
				t.Errorf("bad descriptor returned %v", err)
			}
		})
		wg.Go(func() {
			if err := Sync(fd); err != nil && err != syscall.ENOTSUP {
				t.Errorf("valid descriptor returned %v", err)
			}
		})
	}
	wg.Wait()
}
