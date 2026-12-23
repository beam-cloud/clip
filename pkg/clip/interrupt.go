package clip

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
)

const killedPollInterval = 250 * time.Millisecond

// ignoreSignals keeps a read going when its process receives a signal. The
// kernel interrupts the read for any signal, also for one the process handles,
// and an error in answer to a child's exit or a profiler's timer is an I/O
// error, or a SIGBUS in mapped memory. The read still ends with a process that
// is being killed, which cannot exit before it is answered.
func ignoreSignals(ctx context.Context) (context.Context, context.CancelFunc) {
	caller, ok := fuse.FromContext(ctx)
	if !ok || caller == nil {
		return ctx, func() {}
	}
	pid := caller.Pid
	read, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		for !beingKilled(pid) {
			select {
			case <-read.Done():
				return
			case <-time.After(killedPollInterval):
			}
		}
		cancel()
	})
	return read, func() {
		stop()
		cancel()
	}
}

// beingKilled reports whether the thread has a SIGKILL pending, or is gone. The
// kernel turns every signal that ends a process into one for each thread.
// A process outside the worker's PID namespace has no number here (0) and is
// taken to be alive: its read ends when the data arrives or no source is left.
func beingKilled(pid uint32) bool {
	if pid == 0 {
		return false
	}
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
	}
	for _, line := range strings.Split(string(status), "\n") {
		name, value, _ := strings.Cut(line, ":")
		if name != "SigPnd" && name != "ShdPnd" {
			continue
		}
		pending, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
		if err == nil && pending&(1<<(uint(syscall.SIGKILL)-1)) != 0 {
			return true
		}
	}
	return false
}
