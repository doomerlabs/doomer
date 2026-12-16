//go:build !windows

package cmd

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// A test command is often a shell or package manager. Cancel its whole process
// group so a nested server doesn't survive the doubles it was launched with.
func runTestChild(child *exec.Cmd) (err error) {
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	child.Cancel = func() error {
		err := syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	// Allow an interactive test runner to read from the controlling terminal.
	if in, ok := child.Stdin.(*os.File); ok {
		fd := int(in.Fd())
		if group, e := unix.IoctlGetInt(fd, unix.TIOCGPGRP); e == nil && group == syscall.Getpgrp() {
			child.SysProcAttr.Foreground = true
			child.SysProcAttr.Ctty = fd
			defer func() {
				// Reclaiming a terminal from the background otherwise stops the CLI.
				signal.Ignore(syscall.SIGTTOU)
				defer signal.Reset(syscall.SIGTTOU)
				err = errors.Join(err, unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, group))
			}()
		}
	}
	return child.Run()
}
