package runner

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type fakeSyncer struct {
	err error
}

func (f fakeSyncer) Sync() error {
	return f.err
}

func syncError(errno syscall.Errno) error {
	return &os.PathError{Op: "sync", Path: "/Volumes/My Shared Files/exchange/runtime/events.jsonl", Err: errno}
}

func TestSyncFallsBackWhenTheMountRefusesFullFsync(t *testing.T) {
	calls := 0
	fallback := func() error {
		calls++
		return nil
	}
	if err := syncWithFallback(fakeSyncer{err: syncError(syscall.ENOTTY)}, fallback); err != nil {
		t.Fatalf("got %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("fallback called %d times, want 1", calls)
	}
}

func TestSyncReturnsTheFallbackFailure(t *testing.T) {
	failure := syscall.EIO
	got := syncWithFallback(fakeSyncer{err: syncError(syscall.ENOTTY)}, func() error { return failure })
	if !errors.Is(got, failure) {
		t.Fatalf("got %v, want %v", got, failure)
	}
}

func TestSyncDoesNotFallBackWhenSyncSucceeds(t *testing.T) {
	fallback := func() error {
		t.Fatal("fallback must not run when Sync succeeds")
		return nil
	}
	if err := syncWithFallback(fakeSyncer{}, fallback); err != nil {
		t.Fatal(err)
	}
}

func TestSyncDoesNotFallBackOnOtherErrors(t *testing.T) {
	fallback := func() error {
		t.Fatal("fallback must only run after ENOTTY")
		return nil
	}
	for _, failure := range []error{syncError(syscall.EIO), syncError(syscall.ENOSPC), syncError(syscall.ENOTSUP), errors.New("disk on fire")} {
		if got := syncWithFallback(fakeSyncer{err: failure}, fallback); !errors.Is(got, failure) {
			t.Fatalf("got %v, want %v", got, failure)
		}
	}
}

func TestSyncFileSyncsAFileAndADirectory(t *testing.T) {
	directory := t.TempDir()
	file, err := os.Create(filepath.Join(directory, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString("x\n"); err != nil {
		t.Fatal(err)
	}
	if err := SyncFile(file); err != nil {
		t.Fatalf("file: %v", err)
	}
	handle, err := os.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	if err := SyncFile(handle); err != nil {
		t.Fatalf("directory: %v", err)
	}
}
