//go:build unix

package watcher

import (
	"os"
	"syscall"
)

type fileID struct {
	dev uint64
	ino uint64
}

func fileIDOf(info os.FileInfo) (fileID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	// Dev and Ino have different integer types on different platforms.
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true
}
