//go:build !linux && !windows

package writerlease

import (
	"os"
	"time"
)

func leaseTime() time.Time { return time.Now() }
func lockIdentity(*os.File, os.FileInfo, os.FileInfo) (string, uint64, error) {
	return "", 0, ErrStopped
}
