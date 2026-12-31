package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The app itself holds a lock for as long as any of its processes live, by inheriting the open
// file. slipway's own lock cannot do this job: if slipway is killed, that lock is gone while the
// app may still be saving its data. An app that must be alone takes the lock exclusively.

const appLockFD = 3 // the first descriptor after stdin, stdout and stderr

func (c *Config) appLockPath() string { return filepath.Join(c.Dir, "app.lock") }

// alone reports whether two copies of this app may never overlap.
func (c *Config) alone(exclusive bool) bool {
	return exclusive || len(c.Listen) == 0 || len(c.Plugins) > 0
}

// lockApp waits for leftovers of an earlier slipway to finish, and ends them after grace.
func (c *Config) lockApp(alone bool, grace time.Duration) (*os.File, error) {
	f, err := os.OpenFile(c.appLockPath(), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_SH
	if alone {
		how = syscall.LOCK_EX
	}
	try := func(d time.Duration) bool {
		for end := time.Now().Add(d); ; time.Sleep(50 * time.Millisecond) {
			if syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB) == nil {
				return true
			}
			if time.Now().After(end) {
				return false
			}
		}
	}
	if try(grace) {
		return f, nil
	}
	if pid := c.leftover(); pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		if try(5 * time.Second) {
			return f, nil
		}
	}
	f.Close()
	return nil, errors.New("a process of an earlier copy is still running; stop it by hand first")
}

// leftover finds the earlier copy. Process numbers are reused, so it must still have our lock
// file open to count.
func (c *Config) leftover() int {
	b, _ := os.ReadFile(c.appLockPath())
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return 0
	}
	open, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%d", pid, appLockFD))
	if err != nil || open != c.appLockPath() {
		return 0
	}
	return pid
}

func recordApp(f *os.File, pid int) {
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(pid)), 0)
}
