//go:build !darwin && !linux

package main

import (
	"errors"
	"os"
)

func privateDir(string) error {
	return errors.New("personal project storage requires Linux or macOS")
}

func singleLink(os.FileInfo) bool { return false }

func exchangePersonalData(string, string) error {
	return errors.New("atomic Personal migration requires Linux or macOS")
}
