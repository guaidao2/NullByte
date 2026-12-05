package tool

import (
	"bytes"
	"strings"
	"testing"
)

// A forensic shell call keeps the full pre-truncation stream while the model
// still gets the bounded view.
func TestStreamCaptureKeepsFullRawStream(t *testing.T) {
	full := bytes.Repeat([]byte("R"), 250_000)
	capture := newStreamCapture(200_000)
	capture.enableRaw(maxRawStreamBytes)
	if _, err := capture.Write(full); err != nil {
		t.Fatal(err)
	}
	if !capture.hasRaw() {
		t.Fatal("raw capture was not enabled")
	}
	if got := capture.rawBytes(); len(got) != len(full) {
		t.Fatalf("raw bytes = %d, want %d", len(got), len(full))
	}
	if capture.rawWasTruncated() {
		t.Fatal("raw stream was marked truncated below the cap")
	}
	if len(capture.String()) != 200_000 || !capture.truncated {
		t.Fatalf("model view = %d bytes (truncated=%v), want 200000/true", len(capture.String()), capture.truncated)
	}
}

// Above the raw cap the stream is still clipped but explicitly marked.
func TestStreamCaptureMarksRawTruncation(t *testing.T) {
	capture := newStreamCapture(200_000)
	capture.enableRaw(10)
	if _, err := capture.Write([]byte(strings.Repeat("x", 25))); err != nil {
		t.Fatal(err)
	}
	if got := string(capture.rawBytes()); got != strings.Repeat("x", 10) {
		t.Fatalf("raw bytes = %q", got)
	}
	if !capture.rawWasTruncated() {
		t.Fatal("raw truncation was not reported")
	}
}
