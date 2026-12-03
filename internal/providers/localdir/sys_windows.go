//go:build windows

package localdir

import "golang.org/x/sys/windows"

func diskFree(dir string) (int64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil {
		return 0, err
	}
	return int64(free), nil //nolint:gosec // disk sizes fit in int64
}

// syncDir is a no-op: Windows has no directory fsync; MoveFileEx is durable
// enough for our use.
func syncDir(string) {}
