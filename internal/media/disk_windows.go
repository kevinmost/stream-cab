//go:build windows

package media

import (
	"strings"

	"golang.org/x/sys/windows"
)

// DiskUsageOf reports the free space on the drive that holds dir.
func DiskUsageOf(dir string) (DiskUsage, error) {
	dir, err := existingParent(dir)
	if err != nil {
		return DiskUsage{}, err
	}
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return DiskUsage{}, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(path, &free, &total, &totalFree); err != nil {
		return DiskUsage{}, err
	}
	volume := make([]uint16, windows.MAX_LONG_PATH)
	if err := windows.GetVolumePathName(path, &volume[0], uint32(len(volume))); err != nil {
		return DiskUsage{}, err
	}
	return DiskUsage{
		Volume:     strings.ToLower(windows.UTF16ToString(volume)),
		FreeBytes:  int64(free),
		TotalBytes: int64(total),
	}, nil
}
