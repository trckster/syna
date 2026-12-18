//go:build !unix

package watcher

import "os"

type fileID struct{}

func fileIDOf(os.FileInfo) (fileID, bool) {
	return fileID{}, false
}
