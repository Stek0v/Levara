//go:build darwin && cgo && !purego

package fullsync

/*
#include <dispatch/dispatch.h>
#include <errno.h>
#include <fcntl.h>
#include <stdint.h>

extern void levaraSyncDone(uintptr_t, int);
static inline void fullSync(int fd, uintptr_t ticket) {
	dispatch_async(dispatch_get_global_queue(DISPATCH_QUEUE_PRIORITY_DEFAULT, 0), ^{
		int result = fcntl(fd, F_FULLFSYNC, 0);
		levaraSyncDone(ticket, result < 0 ? errno : 0);
	});
}
*/
import "C"

import (
	"runtime/cgo"
	"sync"
	"syscall"
)

// The calling goroutine locks done. Only the dispatch callback unlocks it
// after publishing the result, even if the caller is still in C.
type result struct {
	done  sync.Mutex
	errno syscall.Errno
}

//export levaraSyncDone
func levaraSyncDone(ticket C.uintptr_t, code C.int) {
	r := cgo.Handle(ticket).Value().(*result)
	r.errno = syscall.Errno(code)
	r.done.Unlock()
}

// Sync runs one F_FULLFSYNC on the system queue. The block captures only
// integers. The caller must keep fd open until Sync returns.
func Sync(fd uintptr) error {
	r := new(result)
	h := cgo.NewHandle(r)
	defer h.Delete()
	r.done.Lock()
	C.fullSync(C.int(fd), C.uintptr_t(h))
	r.done.Lock()
	errno := r.errno
	r.done.Unlock()
	if errno != 0 {
		return errno
	}
	return nil
}
