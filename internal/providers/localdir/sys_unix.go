//go:build unix

package localdir

import (
	"os"

	"golang.org/x/sys/unix"
)

func diskFree(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil //nolint:gosec,unconvert // field types differ per OS
}

// syncDir makes a rename durable on POSIX filesystems. Best effort.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil { //nolint:gosec // our own root dir
		_ = d.Sync()
		_ = d.Close()
	}
}
