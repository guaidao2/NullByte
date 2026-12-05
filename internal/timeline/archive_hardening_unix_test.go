//go:build !windows

package timeline

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A FIFO named *.jsonl must never be opened (which would block the export);
// it is reported as not a regular file instead.
func TestReadSessionArchiveRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe.jsonl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo not available: %v", err)
	}
	read, err := ReadSessionArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified {
		t.Fatal("FIFO archive was reported verified")
	}
	if len(read.Files) != 1 || read.Files[0].Error == "" {
		t.Fatalf("FIFO was not refused: %+v", read.Files)
	}
	if _, statErr := os.Stat(fifo); statErr != nil {
		t.Fatalf("fifo disappeared: %v", statErr)
	}
}
