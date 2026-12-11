//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strconv"
)

func enableVT() {}

func isAdmin() bool { return os.Geteuid() == 0 }

// giveBackOwnership hands recovered files back to the real user under sudo.
func giveBackOwnership(path string) {
	if os.Geteuid() != 0 {
		return
	}
	uid, err := strconv.Atoi(os.Getenv("SUDO_UID"))
	if err != nil {
		return
	}
	gid, err := strconv.Atoi(os.Getenv("SUDO_GID"))
	if err != nil {
		gid = uid
	}
	filepath.Walk(path, func(p string, _ os.FileInfo, _ error) error {
		os.Lchown(p, uid, gid)
		return nil
	})
}
