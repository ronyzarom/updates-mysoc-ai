//go:build unix

package api

import (
	"errors"
	"os"
	"syscall"
)

// diskOf returns the device dir lives on and the bytes free to an
// unprivileged process there.
func diskOf(dir string) (uint64, int64, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return 0, 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, errors.New("no device information")
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return 0, 0, err
	}
	return uint64(st.Dev), int64(fs.Bavail) * int64(fs.Bsize), nil
}
