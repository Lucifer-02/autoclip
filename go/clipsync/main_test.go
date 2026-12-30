package main

import (
	"bytes"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClipboard struct {
	mu       sync.Mutex
	text     string
	readErr  error
	writeErr error
	writes   int
}

func (f *fakeClipboard) read() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return "", f.readErr
	}
	return f.text, nil
}

func (f *fakeClipboard) write(s string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	if f.writeErr != nil {
		return f.writeErr
	}
	f.text = s
	return nil
}

func noopNotify(title, message string, icon any) error { return nil }

// captureLogs redirects slog to a buffer (debug level) for the rest of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// fakeClock is a manually advanced clock for failureTracker timing.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func countLines(buf *bytes.Buffer, substr string) int {
	n := 0
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

// bumpMtime moves file's mtime d into the future so the next poll sees a new version.
func bumpMtime(t *testing.T, file string, d time.Duration) time.Time {
	t.Helper()
	future := time.Now().Add(d)
	if err := os.Chtimes(file, future, future); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

func newTestSync(t *testing.T, file string, clip *fakeClipboard) *ClipboardSync {
	t.Helper()
	s, err := newClipboardSync(file, false, false, ioBackends{
		readClip:  clip.read,
		writeClip: clip.write,
		notify:    noopNotify,
	})
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}
	return s
}

func TestCompactMessage(t *testing.T) {
	if got := compactMessage("a\r\nb\rc\nd", 64); got != "a b c d" {
		t.Fatalf("expected CRLF/CR/LF flattened, got %q", got)
	}
	if got := compactMessage("abcdef", 2); got != "ab" {
		t.Fatalf("expected safe small limit without panic, got %q", got)
	}
	if got := compactMessage("abcdef", 0); got != "" {
		t.Fatalf("expected empty for limit 0, got %q", got)
	}
	if got := compactMessage("abcdef", 5); got != "ab..." {
		t.Fatalf("expected truncated string, got %q", got)
	}
}

func TestValidateInterval(t *testing.T) {
	if got := validateInterval(math.NaN()); got != defaultInterval {
		t.Fatalf("NaN should reset to default, got %v", got)
	}
	if got := validateInterval(math.Inf(1)); got != defaultInterval {
		t.Fatalf("+Inf should reset to default, got %v", got)
	}
	if got := validateInterval(-1); got != minInterval {
		t.Fatalf("negative should clamp to minInterval, got %v", got)
	}
	if got := validateInterval(999999); got != maxInterval {
		t.Fatalf("huge interval should clamp to maxInterval, got %v", got)
	}
}

func TestSymlinkPreservedAndVerbatimBytes0600(t *testing.T) {
	dir := t.TempDir()
	realFile := filepath.Join(dir, "real_sync.txt")
	linkFile := filepath.Join(dir, "link_sync.txt")
	if err := os.Symlink(realFile, linkFile); err != nil {
		t.Fatalf("symlink failed: %v", err)
	}

	clip := &fakeClipboard{text: "init"}
	s := newTestSync(t, linkFile, clip)

	clip.text = "  secret-password\r\nline2\rline3\n  "
	state := s.Transition(Waiting)
	if state != WritingClipToFile {
		t.Fatalf("expected WritingClipToFile, got %v", state)
	}
	state = s.Transition(state)
	if state != Waiting {
		t.Fatalf("expected Waiting, got %v", state)
	}

	linfo, err := os.Lstat(linkFile)
	if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink", linkFile)
	}

	raw, err := os.ReadFile(realFile)
	if err != nil {
		t.Fatalf("read target failed: %v", err)
	}
	if string(raw) != "  secret-password\r\nline2\rline3\n  " {
		t.Fatalf("clipboard bytes were altered: %q", string(raw))
	}
	info, err := os.Stat(realFile)
	if err != nil {
		t.Fatalf("stat target failed: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("expected 0600 permissions, got %o", perm)
	}
}

func TestTransientCopyErrorRetriesNextCycle(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{text: "initial"}
	s := newTestSync(t, file, clip)

	if err := os.WriteFile(file, []byte("  from-remote\r\nline2  "), 0600); err != nil {
		t.Fatal(err)
	}
	bumpMtime(t, file, 2*time.Second)

	clip.writeErr = errors.New("clipboard locked")
	state := s.Transition(Waiting)
	if state != CopyingFileToClip {
		t.Fatalf("expected CopyingFileToClip, got %v", state)
	}
	s.Transition(state)
	if s.clipWriteFail.since.IsZero() {
		t.Fatal("expected failure streak to start")
	}

	clip.writeErr = nil
	state = s.Transition(Waiting)
	if state != CopyingFileToClip {
		t.Fatalf("expected retry CopyingFileToClip, got %v", state)
	}
	s.Transition(state)
	if clip.text != "  from-remote\r\nline2  " {
		t.Fatalf("expected verbatim clipboard after retry, got %q", clip.text)
	}
	if !s.clipWriteFail.since.IsZero() {
		t.Fatal("expected recovery to clear failure streak")
	}
}

func TestEmptyClipboardDoesNotWipeFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("keep-me"), 0600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{text: "keep-me"}
	s := newTestSync(t, file, clip)

	clip.text = ""
	if state := s.Transition(Waiting); state != Waiting {
		t.Fatalf("expected Waiting (skip empty write), got %v", state)
	}

	raw, _ := os.ReadFile(file)
	if string(raw) != "keep-me" {
		t.Fatalf("file was wiped! got %q", string(raw))
	}
}

func TestInitClipboardFailureDoesNotClobberFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("remote-content"), 0600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{text: "old-local-clip", readErr: errors.New("not ready")}
	s := newTestSync(t, file, clip)

	clip.readErr = nil
	if state := s.Transition(Waiting); state != Waiting {
		t.Fatalf("expected Waiting on deferred init, got %v", state)
	}

	raw, _ := os.ReadFile(file)
	if string(raw) != "remote-content" {
		t.Fatalf("remote file was clobbered! got %q", string(raw))
	}
}

func TestOversizedFileSkippedWithoutOOM(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{text: "ok"}
	s := newTestSync(t, file, clip)

	big := strings.Repeat("A", maxContentBytes+10)
	if err := os.WriteFile(file, []byte(big), 0600); err != nil {
		t.Fatal(err)
	}
	bumpMtime(t, file, 2*time.Second)

	if state := s.Transition(Waiting); state != Waiting {
		t.Fatalf("expected oversized file skipped, got %v", state)
	}
	if len(s.lastFileContent) > maxContentBytes {
		t.Fatalf("oversized content should not be retained in memory")
	}
}

func TestConflictCheckHandlesGlobMetacharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir[1]")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "clip[0].txt")
	conflict := filepath.Join(dir, "clip[0].txt.conflict1")
	if err := os.WriteFile(file, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conflict, []byte("dup"), 0600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{text: "ok"}
	s := newTestSync(t, file, clip)

	s.checkConflicts()
	if len(s.lastConflicts) != 1 || s.lastConflicts[0] != "clip[0].txt.conflict1" {
		t.Fatalf("expected conflict detected despite glob chars, got %v", s.lastConflicts)
	}
}

func TestIsConflictName(t *testing.T) {
	cases := []struct {
		file, name string
		want       bool
	}{
		{"sync_clipboard.txt", "sync_clipboard.txt.conflict1", true},     // rclone
		{"sync_clipboard.txt", "sync_clipboard-DESKTOP-ABC.txt", true},   // OneDrive
		{"sync_clipboard.txt", "sync_clipboard-DESKTOP-ABC-2.txt", true}, // OneDrive, repeated
		{"sync_clipboard.txt", "sync_clipboard.txt", false},
		{"sync_clipboard.txt", ".sync_clipboard.txt.abc123.tmp", false}, // our temp file
		{"sync_clipboard.txt", "sync_clipboard_old.txt", false},
		{"sync_clipboard.txt", "sync_clipboard-DESKTOP-ABC.md", false},
		{"sync_clipboard.txt", "other.txt", false},
		{"clip", "clip-PC", true},
		{".clip", ".clip-PC", true},
		{".clip", "-PC", false},
		{"sync_clipboard.txt", "sync_clipboard.txt.2080f120.partial", false}, // rclone download in flight
	}
	for _, tc := range cases {
		if got := isConflictName(tc.file, tc.name); got != tc.want {
			t.Errorf("isConflictName(%q, %q) = %v, want %v", tc.file, tc.name, got, tc.want)
		}
	}
}

func TestOneDriveConflictFileDetected(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sync_clipboard-DESKTOP-ABC.txt"), []byte("dup"), 0600); err != nil {
		t.Fatal(err)
	}

	s := newTestSync(t, file, &fakeClipboard{text: "ok"})
	s.checkConflicts()
	if len(s.lastConflicts) != 1 || s.lastConflicts[0] != "sync_clipboard-DESKTOP-ABC.txt" {
		t.Fatalf("expected OneDrive conflict detected, got %v", s.lastConflicts)
	}
}

func TestInvalidUTF8FileSkippedUntilMtimeChanges(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{text: "ok"}
	s := newTestSync(t, file, clip)

	if err := os.WriteFile(file, []byte{'a', 0xff, 0xfe, 'b'}, 0600); err != nil {
		t.Fatal(err)
	}
	bad := bumpMtime(t, file, 2*time.Second)

	if state := s.Transition(Waiting); state != Waiting {
		t.Fatalf("expected invalid UTF-8 file skipped, got %v", state)
	}
	if clip.writes != 0 || clip.text != "ok" {
		t.Fatalf("clipboard must not receive invalid UTF-8, got %q", clip.text)
	}
	if !s.lastFileMeta.mtime.Equal(bad) {
		t.Fatalf("expected invalid file version consumed, got %v", s.lastFileMeta)
	}

	// A later valid write (new mtime) is picked up again.
	if err := os.WriteFile(file, []byte("fixed"), 0600); err != nil {
		t.Fatal(err)
	}
	bumpMtime(t, file, 4*time.Second)
	state := s.Transition(Waiting)
	if state != CopyingFileToClip {
		t.Fatalf("expected valid file copied after recovery, got %v", state)
	}
	s.Transition(state)
	if clip.text != "fixed" {
		t.Fatalf("expected clipboard updated, got %q", clip.text)
	}
}

func TestInvalidUTF8ClipboardSkipped(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("keep-me"), 0600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{text: "keep-me"}
	s := newTestSync(t, file, clip)

	clip.text = "bad\xffbytes"
	for i := 0; i < 2; i++ {
		if state := s.Transition(Waiting); state != Waiting {
			t.Fatalf("expected invalid clipboard skipped, got %v", state)
		}
	}
	if s.lastClip != clip.text {
		t.Fatalf("expected invalid clip retained so repeats short-circuit")
	}
	raw, _ := os.ReadFile(file)
	if string(raw) != "keep-me" {
		t.Fatalf("file overwritten with invalid UTF-8: %q", string(raw))
	}

	clip.text = "good"
	if state := s.Transition(Waiting); state != WritingClipToFile {
		t.Fatalf("expected valid clipboard written, got %v", state)
	}
}

func TestSameMtimeDifferentSizeDetected(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{text: "v1"}
	s := newTestSync(t, file, clip)
	origMtime := s.lastFileMeta.mtime

	// Overwrite in-place with a different size while preserving exact mtime.
	if err := os.WriteFile(file, []byte("version-two"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	state := s.Transition(Waiting)
	if state != CopyingFileToClip {
		t.Fatalf("expected same-mtime different-size update detected, got %v", state)
	}
	s.Transition(state)
	if clip.text != "version-two" {
		t.Fatalf("expected clipboard updated, got %q", clip.text)
	}
}

func TestSameMtimeSameSizeAtomicReplaceDetected(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{text: "v1"}
	s := newTestSync(t, file, clip)
	origMtime := s.lastFileMeta.mtime

	// Atomically replace with identical size AND identical mtime (new inode on Unix).
	tmp := filepath.Join(dir, ".tmp_replace")
	if err := os.WriteFile(tmp, []byte("v2"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, file); err != nil {
		t.Fatal(err)
	}

	state := s.Transition(Waiting)
	if state != CopyingFileToClip {
		t.Fatalf("expected same-mtime same-size atomic replace detected, got %v", state)
	}
	s.Transition(state)
	if clip.text != "v2" {
		t.Fatalf("expected clipboard updated to v2, got %q", clip.text)
	}
}

func TestFailureTrackerReportsOnceAfterGraceAndRecovery(t *testing.T) {
	logs := captureLogs(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	f := failureTracker{what: "Thing"}
	boom := errors.New("boom")

	f.fail(clock.now(), boom)
	clock.advance(failureGrace - time.Second)
	f.fail(clock.now(), boom)
	if f.reported || countLines(logs, "level=ERROR") != 0 {
		t.Fatalf("transient failure must not be reported as Error:\n%s", logs)
	}

	clock.advance(time.Second)
	f.fail(clock.now(), boom)
	clock.advance(time.Minute)
	f.fail(clock.now(), boom)
	if got := countLines(logs, `level=ERROR msg="Thing failing"`); got != 1 {
		t.Fatalf("expected exactly one Error for a persistent failure, got %d:\n%s", got, logs)
	}

	f.ok(clock.now())
	f.ok(clock.now())
	if got := countLines(logs, `msg="Thing recovered"`); got != 1 {
		t.Fatalf("expected exactly one recovery Info, got %d:\n%s", got, logs)
	}

	// A short blip after recovery stays quiet again.
	f.fail(clock.now(), boom)
	f.ok(clock.now())
	if countLines(logs, "level=ERROR") != 1 || countLines(logs, "recovered") != 1 {
		t.Fatalf("blip after recovery must stay at Debug:\n%s", logs)
	}
}

func TestPersistentClipboardReadFailureReported(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	clip := &fakeClipboard{readErr: errors.New("no clipboard utilities available")}
	s := newTestSync(t, file, clip)
	logs := captureLogs(t)
	clock := &fakeClock{t: time.Now()} // after init, so streaks started there stay in the past
	s.now = clock.now

	for range 12 {
		s.Transition(Waiting)
		clock.advance(500 * time.Millisecond)
	}
	if got := countLines(logs, `msg="Clipboard read failing"`); got != 1 {
		t.Fatalf("expected one Error for a clipboard that never works, got %d:\n%s", got, logs)
	}
	if !strings.Contains(logs.String(), "no clipboard utilities available") {
		t.Fatalf("expected the underlying cause in the log:\n%s", logs)
	}
}

func TestMissingFileReportedAfterGrace(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	s := newTestSync(t, file, &fakeClipboard{text: "x"})
	logs := captureLogs(t)
	clock := &fakeClock{t: time.Now()} // after init, so streaks started there stay in the past
	s.now = clock.now

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	s.Transition(Waiting)
	if countLines(logs, "level=ERROR") != 0 {
		t.Fatalf("a briefly missing file (cloud-sync swap) must not be an Error:\n%s", logs)
	}
	clock.advance(failureGrace)
	s.Transition(Waiting)
	if got := countLines(logs, `msg="File read failing"`); got != 1 {
		t.Fatalf("expected Error once the file stays missing, got %d:\n%s", got, logs)
	}

	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	s.Transition(Waiting)
	if got := countLines(logs, `msg="File read recovered"`); got != 1 {
		t.Fatalf("expected recovery Info, got %d:\n%s", got, logs)
	}
}

func TestPersistentWriteFailureLoggedOnceAndRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	clip := &fakeClipboard{text: "old"}
	s := newTestSync(t, file, clip)
	logs := captureLogs(t)
	clock := &fakeClock{t: time.Now()} // after init, so streaks started there stay in the past
	s.now = clock.now

	if err := os.Chmod(dir, 0500); err != nil { // temp file creation fails
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })

	clip.text = "new"
	for range 20 {
		if state := s.Transition(Waiting); state != Waiting {
			s.Transition(state)
		}
		clock.advance(500 * time.Millisecond)
	}
	if got := countLines(logs, "level=ERROR"); got != 1 {
		t.Fatalf("expected one Error for a persistent write failure, got %d:\n%s", got, logs)
	}
	if countLines(logs, `msg="Clipboard -> File"`) != 0 {
		t.Fatalf("success message must not be logged for failed writes:\n%s", logs)
	}

	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if state := s.Transition(Waiting); state == WritingClipToFile {
		s.Transition(state)
	}
	data, _ := os.ReadFile(file)
	if string(data) != "new" {
		t.Fatalf("expected retry to succeed after recovery, got %q", data)
	}
	if countLines(logs, `msg="File write recovered"`) != 1 {
		t.Fatalf("expected recovery Info:\n%s", logs)
	}
}

func TestSimultaneousChangeWarnsAboutOverwrite(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	clip := &fakeClipboard{text: "base"}
	s := newTestSync(t, file, clip)
	logs := captureLogs(t)

	// Remote edit and local copy land in the same poll.
	if err := os.WriteFile(file, []byte("remote edit"), 0600); err != nil {
		t.Fatal(err)
	}
	bumpMtime(t, file, 2*time.Second)
	clip.text = "local copy"

	state := s.Transition(Waiting)
	if state != WritingClipToFile {
		t.Fatalf("expected clipboard to win the poll, got %v", state)
	}
	s.Transition(state)
	if got := countLines(logs, "remote content overwritten"); got != 1 {
		t.Fatalf("expected overwrite warning, got %d:\n%s", got, logs)
	}
}

func TestMetadataOnlyChangeDoesNotWarnAboutOverwrite(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sync_clipboard.txt")
	if err := os.WriteFile(file, []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	clip := &fakeClipboard{text: "base"}
	s := newTestSync(t, file, clip)
	logs := captureLogs(t)

	bumpMtime(t, file, 2*time.Second) // e.g. sync client touched mtime, content unchanged
	clip.text = "local copy"
	if state := s.Transition(Waiting); state == WritingClipToFile {
		s.Transition(state)
	}
	if countLines(logs, "overwritten") != 0 {
		t.Fatalf("metadata-only change must not warn:\n%s", logs)
	}
}
