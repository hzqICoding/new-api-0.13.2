package writerlease

import (
	"encoding/hex"
	"os"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Include time spent suspended. A resumed host must never spend the old
// length of a disconnected lease again.
func leaseTime() time.Time {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts) != nil {
		return time.Time{}
	}
	return time.Unix(ts.Sec, ts.Nsec)
}

func lockIdentity(f *os.File, parent, info os.FileInfo) (string, uint64, error) {
	file := info.Sys().(*syscall.Stat_t)
	dir := parent.Sys().(*syscall.Stat_t)
	if (file.Uid != 0 && file.Uid != uint32(os.Geteuid())) ||
		(dir.Uid != 0 && dir.Uid != uint32(os.Geteuid())) ||
		file.Nlink != 1 || parent.Mode().Perm()&0077 != 0 ||
		(info.Mode().Perm() != 0400 && info.Mode().Perm() != 0600) {
		return "", 0, ErrStopped
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return "", 0, ErrStopped
	}
	// Mount the host machine-id read-only. Never use a container ID.
	b, err := os.ReadFile("/etc/machine-id")
	node := strings.TrimSpace(string(b))
	if err != nil || len(node) != 32 || node == strings.Repeat("0", 32) {
		return "", 0, ErrStopped
	}
	if _, err := hex.DecodeString(node); err != nil {
		return "", 0, ErrStopped
	}
	return node, file.Ino, nil
}
