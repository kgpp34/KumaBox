//go:build !linux

package agent

import (
	"errors"
	"os"
	"os/exec"
)

func openPTY(_, _ uint16) (*os.File, *os.File, error) {
	return nil, nil, errors.New("guest PTY requires Linux")
}

func configurePTYProcess(*exec.Cmd, *os.File) error {
	return errors.New("guest PTY requires Linux")
}

func resizePTY(*os.File, uint16, uint16) error {
	return errors.New("guest PTY requires Linux")
}

func isPTYEOF(error) bool {
	return false
}
