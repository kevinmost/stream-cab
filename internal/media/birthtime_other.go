//go:build !darwin && !windows

package media

import (
	"os"
	"time"
)

func fileBirthTime(os.FileInfo) (time.Time, bool) {
	return time.Time{}, false
}
