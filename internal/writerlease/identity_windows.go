package writerlease

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Windows is the workstation lab. The Linux candidate also enforces uid,
// mode and machine-id. On NTFS hold a nonblocking kernel lock across tests.
func leaseTime() time.Time { return time.Now() }

func lockIdentity(f *os.File, _, _ os.FileInfo) (string, uint64, error) {
	handle := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(handle, &info) != nil || info.NumberOfLinks != 1 {
		return "", 0, ErrStopped
	}
	o := windows.Overlapped{Offset: 32}
	if windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &o) != nil {
		return "", 0, ErrStopped
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", 0, ErrStopped
	}
	defer k.Close()
	node, _, err := k.GetStringValue("MachineGuid")
	if err != nil || node == "" {
		return "", 0, ErrStopped
	}
	return fmt.Sprintf("%s-%d", node, info.VolumeSerialNumber), uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow), nil
}
