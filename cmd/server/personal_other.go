//go:build !darwin && !linux

package main

import (
	"errors"
	"os"
)

func privateDir(string) error {
	return errors.New("personal project storage requires Linux or macOS")
}

func personalDirectoryID(os.FileInfo) string { return "" }

func personalFileStamp(string) string { return "" }

func singleLink(os.FileInfo) bool { return false }

func renameNewPersonalProject(a, b string) error {
	return errors.New("atomic Personal creation requires Linux or macOS")
}

func exchangePersonalData(string, string) error {
	return errors.New("atomic Personal migration requires Linux or macOS")
}
