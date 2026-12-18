package runner

import (
	"errors"
	"os"
	"syscall"
)

type syncer interface {
	Sync() error
}

func SyncFile(file *os.File) error {
	return syncWithFallback(file, func() error {
		return plainFsync(file)
	})
}

func syncWithFallback(file syncer, fallback func() error) error {
	err := file.Sync()
	if errors.Is(err, syscall.ENOTTY) {
		return fallback()
	}
	return err
}
