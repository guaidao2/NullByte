package timeline

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/tool"
)

func newTestArchive(t *testing.T) (*SessionArchive, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "assignment-test.jsonl")
	archive, err := NewSessionArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	return archive, path
}

func writeSampleLLM(t *testing.T, archive interface {
	LLM(string, llm.Request, llm.Response, error, time.Duration)
}) {
	t.Helper()
	archive.LLM("planner",
		llm.Request{Model: "m", System: "system-marker", Messages: []llm.Message{{Role: "user", Content: "user-marker"}}},
		llm.Response{Content: "response-marker", Reasoning: "reasoning-marker"}, nil, time.Millisecond)
}

// The archive is a hash chain: a modified line is detected at read time.
func TestSessionArchiveHashChainDetectsTamper(t *testing.T) {
	archive, path := newTestArchive(t)
	writeSampleLLM(t, archive)
	writeSampleLLM(t, archive)
	read, err := ReadSessionArchive(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if !read.Verified {
		t.Fatalf("fresh archive not verified: %s", read.VerificationError)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(raw), "response-marker", "responsz-marker", 1)
	if tampered == string(raw) {
		t.Fatal("tamper marker not found")
	}
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err = ReadSessionArchive(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified {
		t.Fatal("tampered archive was reported verified")
	}
	if read.VerificationError == "" {
		t.Fatal("tampered archive has no verification error")
	}
}

// A pre-created 0644 file is tightened to 0600 on first append.
func TestSessionArchiveTightensPrecreatedFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not enforced on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "assignment-mode.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	archive, err := NewSessionArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	writeSampleLLM(t, archive)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("archive mode = %o, want 600", got)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("archive dir mode = %o, want 700", got)
	}
}

// A symlink in the archive directory is rejected for writes and never read.
func TestSessionArchiveRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(target, []byte("OUTSIDE-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "planner.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	if _, err := NewSessionArchive(link); err == nil {
		t.Fatal("NewSessionArchive followed a symlink")
	}
	read, err := ReadSessionArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified {
		t.Fatal("archive with a symlink was reported verified")
	}
	if strings.Contains(read.Files[0].Content, "OUTSIDE-SECRET") {
		t.Fatal("export followed a symlink and read an outside file")
	}
}

// A JSONL file over the size cap is refused instead of being read into memory.
func TestReadSessionArchiveRejectsOversizedFile(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "huge.jsonl")
	file, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxArchiveFileBytes + 1); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	_ = file.Close()
	read, err := ReadSessionArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified || len(read.Files) != 1 || read.Files[0].Error == "" {
		t.Fatalf("oversized archive was not refused: %+v", read)
	}
}

// Concurrent writers of the same archive never interleave a line or break the
// chain.
func TestSessionArchiveConcurrentAppendKeepsChain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "assignment-concurrent.jsonl")
	first, err := NewSessionArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewSessionArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			first.Status("planner", "started", map[string]any{"n": n})
		}(i)
		go func(n int) {
			defer wg.Done()
			second.Status("worker", "tick", map[string]any{"n": n})
		}(i)
	}
	wg.Wait()
	read, err := ReadSessionArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Verified {
		t.Fatalf("concurrent archive failed verification: %s", read.VerificationError)
	}
	if len(read.Files) != 1 {
		t.Fatalf("archive files = %d, want 1", len(read.Files))
	}
	lines := strings.Count(strings.TrimSpace(read.Files[0].Content), "\n") + 1
	if lines != 40 {
		t.Fatalf("archive lines = %d, want 40", lines)
	}
}

// Full raw shell streams become content-addressed .raw files referenced by the
// JSONL line and are readable from the export.
func TestSessionArchiveWritesRawShellFiles(t *testing.T) {
	archive, path := newTestArchive(t)
	raw := strings.Repeat("R", 250_000)
	archive.ToolResultDetailed("worker", "shell", "model-clipped",
		&tool.ShellResult{
			Stdout: "clipped", StdoutBytes: int64(len(raw)), StdoutTruncated: true,
			RawCaptured: true, RawStdout: []byte(raw),
		}, nil, nil, time.Millisecond)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		var envelope archiveEnvelope
		if err := json.Unmarshal([]byte(line), &envelope); err != nil {
			t.Fatal(err)
		}
		candidate, err := decodeArchivePayload(envelope.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if candidate["kind"] == "tool_result" {
			record = candidate
		}
	}
	if record == nil {
		t.Fatal("tool_result record missing")
	}
	name, _ := record["stdoutRawFile"].(string)
	if name == "" {
		t.Fatalf("tool result has no raw file reference: %v", record)
	}
	stored, err := os.ReadFile(filepath.Join(filepath.Dir(path), name))
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != raw {
		t.Fatalf("raw file is %d bytes, want %d", len(stored), len(raw))
	}
	if record["stdoutRawSha256"] == "" || record["stdoutRawSize"] == nil {
		t.Fatalf("raw metadata = %v/%v", record["stdoutRawSha256"], record["stdoutRawSize"])
	}
	read, err := ReadSessionArchive(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if !read.Verified || len(read.RawFiles) != 1 {
		t.Fatalf("raw export read = %+v", read)
	}
	decoded, err := base64.StdEncoding.DecodeString(read.RawFiles[0].ContentBase64)
	if err != nil || string(decoded) != raw {
		t.Fatalf("raw export content mismatch: %v", err)
	}
}

// The inherited stdout pipe is turned into a hash-chained parent archive; the
// child never has a writable file to delete or truncate.
func TestArchivePipeIngestsSidecar(t *testing.T) {
	root := t.TempDir()
	parent, err := NewSessionArchive(filepath.Join(root, "archives", "assignment-side.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	side := NewSidecarArchive(writer)
	done := make(chan error, 1)
	go func() {
		_, _, readErr := readArchivePipe(reader, parent)
		done <- readErr
	}()
	writeSampleLLM(t, side)
	side.ToolResult("worker", "shell", "out", &tool.ShellResult{
		Stdout: "out", RawCaptured: true, RawStdout: []byte("RAW-SIDE-MARKER"),
	}, nil, 0)
	if err := side.Close(); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	if err := <-done; err != nil {
		t.Fatalf("pipe ingest: %v", err)
	}
	read, err := ReadSessionArchive(filepath.Dir(parent.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if !read.Verified {
		t.Fatalf("parent archive failed verification: %s", read.VerificationError)
	}
	if len(read.Files) != 1 || !strings.Contains(read.Files[0].Content, "response-marker") {
		t.Fatalf("side channel records were not ingested: %+v", read.Files)
	}
	if len(read.RawFiles) != 1 {
		t.Fatalf("raw files = %d, want 1", len(read.RawFiles))
	}
}

// A missing completion marker (child crash/kill) is an explicit error, not a
// silently accepted short archive.
func TestArchivePipeRequiresCompletionMarker(t *testing.T) {
	parent, err := NewSessionArchive(filepath.Join(t.TempDir(), "archives", "assignment-short.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	side := NewSidecarArchive(writer)
	go func() {
		writeSampleLLM(t, side)
		_ = writer.Close()
	}()
	if _, complete, err := readArchivePipe(reader, parent); err == nil || complete {
		t.Fatalf("missing completion marker = complete %v, err %v, want explicit failure", complete, err)
	}
}

// A crash can leave a partial trailing record. Opening the archive repairs it
// (truncates to the last complete line) and marks the run incomplete, while
// later appends still work.
func TestSessionArchiveRepairsPartialTail(t *testing.T) {
	archive, path := newTestArchive(t)
	archive.Status("planner", "one", nil)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"payload":{"kind":"half"`); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	reopened, err := NewSessionArchive(path)
	if err != nil {
		t.Fatalf("reopening a partial archive failed instead of repairing: %v", err)
	}
	reopened.Status("planner", "two", nil)
	if reopened.Err() != nil {
		t.Fatalf("append after repair: %v", reopened.Err())
	}
	read, err := ReadSessionArchive(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified {
		t.Fatal("a repaired archive must not claim verified")
	}
	if read.Status != "partial" {
		t.Fatalf("status = %q, want partial", read.Status)
	}
	if !strings.Contains(read.Files[0].Content, `"one"`) || !strings.Contains(read.Files[0].Content, `"two"`) {
		t.Fatalf("repaired archive lost records: %s", read.Files[0].Content)
	}
	if strings.Contains(read.Files[0].Content, `"half"`) {
		t.Fatalf("partial record was not truncated: %s", read.Files[0].Content)
	}
}

// Deleting the whole file or directory is reported, not silently verified.
func TestReadSessionArchiveReportsMissingFiles(t *testing.T) {
	archive, path := newTestArchive(t)
	writeSampleLLM(t, archive)
	dir := filepath.Dir(path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	read, err := ReadSessionArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified || read.Status != "missing" || len(read.MissingFiles) != 1 {
		t.Fatalf("deleted file read = status %q verified %v missing %v", read.Status, read.Verified, read.MissingFiles)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	read, err = ReadSessionArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified || read.Status != "missing" || read.VerificationError == "" {
		t.Fatalf("missing directory read = %+v", read)
	}
}

// Truncating the file at a line boundary is detected through the manifest even
// though the remaining hash chain is internally consistent.
func TestReadSessionArchiveReportsTruncatedTail(t *testing.T) {
	archive, path := newTestArchive(t)
	writeSampleLLM(t, archive)
	writeSampleLLM(t, archive)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cut := bytes.LastIndexByte(raw[:len(raw)-1], '\n')
	if cut <= 0 {
		t.Fatal("could not locate a line boundary")
	}
	if err := os.Truncate(path, int64(cut+1)); err != nil {
		t.Fatal(err)
	}
	if info.Size() == int64(cut+1) {
		t.Fatal("truncation did not change size")
	}
	read, err := ReadSessionArchive(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified {
		t.Fatal("truncated archive was reported verified")
	}
	if len(read.TruncatedFiles) == 0 {
		t.Fatalf("truncated archive has no truncatedFiles: %+v", read)
	}
	if read.Status != "partial" {
		t.Fatalf("status = %q, want partial", read.Status)
	}
}

// The sidecar emits one atomic llm_exchange record, never a split pair.
func TestSidecarEmitsAtomicLLMExchange(t *testing.T) {
	var buf bytes.Buffer
	side := NewSidecarArchive(&buf)
	side.LLM("worker",
		llm.Request{Model: "m", System: "REQ-MARKER"},
		llm.Response{Content: "RESP-MARKER", Reasoning: "REASON-MARKER"}, nil, 0)
	if err := side.Close(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("sidecar lines = %d, want exchange+end: %q", len(lines), buf.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatal(err)
	}
	if record["kind"] != "llm_exchange" {
		t.Fatalf("kind = %v, want llm_exchange", record["kind"])
	}
	for _, want := range []string{"REQ-MARKER", "RESP-MARKER", "REASON-MARKER"} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("exchange missing %s: %s", want, lines[0])
		}
	}
}

// An append failure is surfaced through Err and the manifest, not just logged.
func TestSessionArchiveAppendFailureIsSurfaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink replacement is privileged on Windows")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "archives", "run-x")
	archive, err := NewSessionArchive(filepath.Join(dir, "planner.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	archive.Status("planner", "before", nil)
	if archive.Err() != nil {
		t.Fatalf("initial append: %v", archive.Err())
	}
	if err := os.Rename(dir, dir+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	archive.Status("planner", "after", nil)
	if archive.Err() == nil {
		t.Fatal("archive write failure was not surfaced via Err")
	}
}

// Exceeding the export file-count cap is a structured partial result, not an
// error and not a failed bundle.
func TestReadSessionArchiveReportsLimitAsPartial(t *testing.T) {
	dir := t.TempDir()
	for index := 0; index < maxArchiveFiles+2; index++ {
		name := filepath.Join(dir, fmt.Sprintf("f%04d.jsonl", index))
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read, err := ReadSessionArchive(dir)
	if err != nil {
		t.Fatalf("limit returned an error instead of a partial result: %v", err)
	}
	if !read.Truncated || read.Status != "partial" || read.LimitReason == "" {
		t.Fatalf("limit result = %+v", read)
	}
}

func TestSessionArchiveDirIsServerOwned(t *testing.T) {
	dataDir := t.TempDir()
	workspace := t.TempDir()
	dir := SessionArchiveDir(dataDir, "run-one")
	if dir == "" {
		t.Fatal("valid archive dir was rejected")
	}
	if strings.HasPrefix(dir, workspace) {
		t.Fatalf("archive dir %q is inside the worker workspace %q", dir, workspace)
	}
	for _, id := range []string{"", "..", "../escape", "a/b", `a\b`, "bad\x00id"} {
		if got := SessionArchiveDir(dataDir, id); got != "" {
			t.Fatalf("SessionArchiveDir(%q) = %q, want empty", id, got)
		}
		if err := RemoveRunArchive(dataDir, id); err == nil {
			t.Fatalf("RemoveRunArchive(%q) unexpectedly succeeded", id)
		}
	}
	if _, err := os.Stat(dataDir); err != nil {
		t.Fatalf("data dir was removed: %v", err)
	}
}

// Truncating the file below the manifest anchor and reopening must not shrink
// the anchor nor claim verified/ok.
func TestSessionArchiveReopenNeverShrinksManifestAnchor(t *testing.T) {
	archive, path := newTestArchive(t)
	writeSampleLLM(t, archive)
	writeSampleLLM(t, archive)
	dir := filepath.Dir(path)
	before, ok, err := readArchiveManifest(dir)
	if err != nil || !ok {
		t.Fatalf("manifest read: %v %v", ok, err)
	}
	beforeEntry := before.Files[filepath.Base(path)]
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cut := bytes.LastIndexByte(raw[:len(raw)-1], '\n')
	if cut <= 0 {
		t.Fatal("could not locate line boundary")
	}
	if err := os.Truncate(path, int64(cut+1)); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSessionArchive(path); err != nil {
		t.Fatalf("reopen after truncation: %v", err)
	}
	after, ok, err := readArchiveManifest(dir)
	if err != nil || !ok {
		t.Fatalf("manifest read: %v %v", ok, err)
	}
	afterEntry := after.Files[filepath.Base(path)]
	if afterEntry.Lines != beforeEntry.Lines || afterEntry.Size != beforeEntry.Size {
		t.Fatalf("manifest anchor shrank: before=%+v after=%+v", beforeEntry, afterEntry)
	}
	if !after.Incomplete && !strings.Contains(after.Error, "shorter") {
		t.Fatalf("manifest did not record the shrink: %+v", after)
	}
	read, err := ReadSessionArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified || read.Status != "partial" || len(read.TruncatedFiles) == 0 {
		t.Fatalf("truncated reopen = status %q verified %v truncated %v", read.Status, read.Verified, read.TruncatedFiles)
	}
}

// A manifest that missed the final append (crash between fsync and manifest
// update) is corrected when the archive is reopened.
func TestSessionArchiveReconcilesStaleManifest(t *testing.T) {
	archive, path := newTestArchive(t)
	writeSampleLLM(t, archive)
	dir := filepath.Dir(path)
	manifest, ok, err := readArchiveManifest(dir)
	if err != nil || !ok {
		t.Fatalf("manifest read: %v %v", ok, err)
	}
	entry := manifest.Files[filepath.Base(path)]
	// Simulate a crash after the second JSONL line was fsynced but before the
	// manifest was updated: the file grows past the recorded anchor.
	payload, err := json.Marshal(map[string]any{"kind": "status", "status": "crashed-before-manifest"})
	if err != nil {
		t.Fatal(err)
	}
	line, _, err := encodeArchiveLine(entry.LastHash, payload)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(line); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSessionArchive(path); err != nil {
		t.Fatal(err)
	}
	after, ok, err := readArchiveManifest(dir)
	if err != nil || !ok {
		t.Fatalf("manifest read: %v %v", ok, err)
	}
	if after.Files[filepath.Base(path)].Lines != entry.Lines+1 {
		t.Fatalf("manifest did not grow to the actual file: %+v", after.Files)
	}
	read, err := ReadSessionArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Verified || read.Status != "ok" {
		t.Fatalf("stale manifest was not corrected: status=%q verified=%v err=%q", read.Status, read.Verified, read.VerificationError)
	}
}

// The completion marker must be the single last record and must carry a
// matching count. Every violation is an explicit error.
func TestArchivePipeCompletionProtocol(t *testing.T) {
	cases := map[string][]string{
		"early marker then record": {
			`{"kind":"archive_end","records":0}`,
			`{"kind":"status","source":"worker","status":"after"}`,
		},
		"marker without records": {`{"kind":"archive_end"}`},
		"duplicate marker": {
			`{"kind":"archive_end","records":0}`,
			`{"kind":"archive_end","records":0}`,
		},
		"wrong count": {
			`{"kind":"status","source":"worker","status":"one"}`,
			`{"kind":"archive_end","records":7}`,
		},
		"missing marker": {`{"kind":"status","source":"worker","status":"one"}`},
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			archive, _ := newTestArchive(t)
			reader, writer, pipeErr := os.Pipe()
			if pipeErr != nil {
				t.Fatal(pipeErr)
			}
			go func() {
				for _, line := range lines {
					_, _ = writer.WriteString(line + "\n")
				}
				_ = writer.Close()
			}()
			_, complete, err := readArchivePipe(reader, archive)
			_ = reader.Close()
			if err == nil || complete {
				t.Fatalf("%s: complete=%v err=%v, want explicit failure", name, complete, err)
			}
		})
	}
}

// A real pipe + a failing authoritative append must return promptly; the
// parent caller closes the read end and kills the child, so a writer cannot
// block forever on a full pipe.
func TestArchivePipeAppendFailureDoesNotBlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink replacement is privileged on Windows")
	}
	archive, path := newTestArchive(t)
	archive.Status("worker", "before", nil)
	dir := filepath.Dir(path)
	if err := os.Rename(dir, dir+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	reader, writer, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	go func() {
		for index := 0; index < 200; index++ {
			_, _ = writer.WriteString(`{"kind":"status","source":"worker","status":"flood"}` + "\n")
		}
		_ = writer.Close()
	}()
	done := make(chan error, 1)
	go func() {
		_, _, err := readArchivePipe(reader, archive)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("append failure was not reported")
		}
	case <-time.After(3 * time.Second):
		_ = reader.Close()
		t.Fatal("readArchivePipe blocked after an append failure")
	}
	_ = reader.Close()
}

// An ancestor symlink (not just the final directory) is refused.
func TestArchiveAncestorSymlinkRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on Windows")
	}
	dataDir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dataDir, "archives")); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	archiveDir := SessionArchiveDir(dataDir, "run-x")
	if _, err := NewSessionArchive(filepath.Join(archiveDir, "planner.jsonl")); err == nil {
		t.Fatal("NewSessionArchive accepted an ancestor symlink")
	}
	read, err := ReadSessionArchive(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified || read.Status == "ok" {
		t.Fatalf("ancestor symlink archive = %+v", read)
	}
	if err := RemoveRunArchive(dataDir, "run-x"); err == nil {
		t.Fatal("RemoveRunArchive accepted an ancestor symlink")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside directory was removed: %v", err)
	}
}
