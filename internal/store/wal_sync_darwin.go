package store

import (
	"os"
	"runtime"

	"github.com/stek0v/levara/internal/store/internal/fullsync"
	"golang.org/x/sys/unix"
)

// Go 1.27's Darwin File.Sync uses runtime.fcntl, which can pin both
// scheduler Ps during concurrent full syncs. x/sys enters a blocking
// syscall for the same F_FULLFSYNC, letting the scheduler run readers.
func (wal *WAL) syncFile() error {
	if wal.syncs == nil {
		return wal.file.Sync()
	}
	raw, err := wal.file.SyscallConn()
	if err != nil {
		return err
	}
	var syncErr error
	err = raw.Control(func(fd uintptr) {
		for {
			// With both permits occupied, two long syscalls can delay netpoll
			// until the runtime retakes a P. Keep Control and the permit
			// until the full sync completes, including on error.
			if len(wal.syncs) == 2 && runtime.GOMAXPROCS(0) == 2 {
				syncErr = fullsync.Sync(fd)
			} else {
				_, syncErr = unix.FcntlInt(fd, unix.F_FULLFSYNC, 0)
			}
			if syncErr == unix.ENOTSUP {
				// Match File.Sync on filesystems without full sync support.
				syncErr = unix.Fsync(int(fd))
			}
			if syncErr != unix.EINTR {
				return
			}
		}
	})
	if err != nil {
		// Control could not acquire the descriptor. Preserve File.Sync's
		// PathError and os.ErrClosed without retrying a failed full sync.
		return wal.file.Sync()
	}
	if syncErr != nil {
		return &os.PathError{Op: "sync", Path: wal.file.Name(), Err: syncErr}
	}
	return nil
}
