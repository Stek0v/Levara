//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"syscall"
)

func privateDir(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("%q must be a private directory owned by the current user", path)
	}
	return nil
}

func singleLink(st os.FileInfo) bool { return st.Sys().(*syscall.Stat_t).Nlink == 1 }
