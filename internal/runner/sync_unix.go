//go:build darwin || linux

package runner

import (
	"errors"
	"os"
	"syscall"
)

func plainFsync(file *os.File) error {
	for {
		err := syscall.Fsync(int(file.Fd()))
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
