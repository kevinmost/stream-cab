//go:build windows

package media

import (
	"os"
	"syscall"
	"time"
)

func fileBirthTime(info os.FileInfo) (time.Time, bool) {
	st, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok || st == nil {
		return time.Time{}, false
	}
	if st.CreationTime.HighDateTime == 0 && st.CreationTime.LowDateTime == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, st.CreationTime.Nanoseconds()).UTC(), true
}
