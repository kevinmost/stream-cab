//go:build !windows

package media

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// DiskUsageOf reports the free space on the drive that holds dir.
func DiskUsageOf(dir string) (DiskUsage, error) {
	dir, err := existingParent(dir)
	if err != nil {
		return DiskUsage{}, err
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return DiskUsage{}, err
	}
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return DiskUsage{}, err
	}
	return DiskUsage{
		Volume:     fmt.Sprint(st.Dev),
		FreeBytes:  int64(fs.Bavail) * int64(fs.Bsize),
		TotalBytes: int64(fs.Blocks) * int64(fs.Bsize),
	}, nil
}
