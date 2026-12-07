//go:build linux

package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	defaultPTYCols uint16 = 80
	defaultPTYRows uint16 = 24
)

func openPTY(cols, rows uint16) (master, slave *os.File, returnErr error) {
	if cols == 0 {
		cols = defaultPTYCols
	}
	if rows == 0 {
		rows = defaultPTYRows
	}
	masterFd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	master = os.NewFile(uintptr(masterFd), "/dev/ptmx")
	defer func() {
		if returnErr != nil && master != nil {
			_ = master.Close()
		}
	}()
	if err := unix.IoctlSetPointerInt(masterFd, unix.TIOCSPTLCK, 0); err != nil {
		return nil, nil, fmt.Errorf("unlock pty: %w", err)
	}
	ptyNum, err := unix.IoctlGetInt(masterFd, unix.TIOCGPTN)
	if err != nil {
		return nil, nil, fmt.Errorf("query pty number: %w", err)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", ptyNum)
	slaveFd, err := unix.Open(slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", slavePath, err)
	}
	slave = os.NewFile(uintptr(slaveFd), slavePath)
	if err := resizePTY(master, cols, rows); err != nil {
		_ = slave.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func configurePTYProcess(command *exec.Cmd, slave *os.File) error {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cred := command.SysProcAttr.Credential; cred != nil {
		if err := slave.Chown(int(cred.Uid), int(cred.Gid)); err != nil {
			return fmt.Errorf("chown pty slave: %w", err)
		}
	}
	command.Stdin = slave
	command.Stdout = slave
	command.Stderr = slave
	// Setsid creates a new session and process group (PGID == child PID) and is
	// mutually exclusive with Setpgid on Linux.
	command.SysProcAttr.Setpgid = false
	command.SysProcAttr.Setsid = true
	command.SysProcAttr.Setctty = true
	command.SysProcAttr.Ctty = 0
	if !hasEnvKey(command.Env, "TERM") {
		command.Env = mergeEnvironment(command.Environ(), map[string]string{"TERM": "xterm-256color"})
	}
	return nil
}

func resizePTY(master *os.File, cols, rows uint16) error {
	if master == nil {
		return errProcessNotPTY
	}
	raw, err := master.SyscallConn()
	if err != nil {
		return fmt.Errorf("access pty fd: %w", err)
	}
	var ioctlErr error
	if err := raw.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols}) //nolint:gosec // Linux file descriptors fit in int
	}); err != nil {
		return fmt.Errorf("control pty fd: %w", err)
	}
	if ioctlErr != nil {
		return fmt.Errorf("resize pty: %w", ioctlErr)
	}
	return nil
}

func isPTYEOF(err error) bool {
	return errors.Is(err, unix.EIO)
}

func hasEnvKey(env []string, key string) bool {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}
