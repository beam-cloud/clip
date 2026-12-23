package clip

import (
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// setReadAhead sets how far the kernel reads ahead in a mount. A FUSE server
// can only lower what the kernel starts with, 128 KiB, when it is mounted.
func setReadAhead(mountPoint string, bytes int) error {
	// DONT_SYNC: this process serves the mount, and must not wait for itself.
	var stat unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, mountPoint, unix.AT_STATX_DONT_SYNC, 0, &stat); err != nil {
		return err
	}
	path := fmt.Sprintf("/sys/class/bdi/%d:%d/read_ahead_kb", stat.Dev_major, stat.Dev_minor)
	return os.WriteFile(path, []byte(strconv.Itoa(bytes>>10)), 0)
}
