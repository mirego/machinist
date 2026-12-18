//go:build darwin || linux

package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPlainFsyncSyncsAFileAndADirectory(t *testing.T) {
	directory := t.TempDir()
	file, err := os.Create(filepath.Join(directory, "result.json.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := plainFsync(file); err != nil {
		t.Fatalf("file: %v", err)
	}
	handle, err := os.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	if err := plainFsync(handle); err != nil {
		t.Fatalf("directory: %v", err)
	}
}
