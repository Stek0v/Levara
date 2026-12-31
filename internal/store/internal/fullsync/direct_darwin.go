//go:build darwin && (!cgo || purego)

package fullsync

import "golang.org/x/sys/unix"

// Sync retains the direct syscall when libdispatch is unavailable.
func Sync(fd uintptr) error {
	_, err := unix.FcntlInt(fd, unix.F_FULLFSYNC, 0)
	return err
}
