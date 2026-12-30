package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/atotto/clipboard"
	"github.com/gen2brain/beeep"
)

const Version = "0.6.2"

const (
	maxContentBytes = 5 * 1024 * 1024 // 5 MiB
	minInterval     = 0.05
	maxInterval     = 3600.0
	defaultInterval = 0.5
	ioRetries       = 3
	retryDelay      = 50 * time.Millisecond
	// A failure must persist this long before it is reported as an Error, so routine
	// clipboard locks and cloud-sync file swaps stay at Debug level.
	failureGrace = 5 * time.Second
)

// ------------------------------------------------------------------
// Logging & CLI helpers
// ------------------------------------------------------------------

func parseLogLevel(s string) (slog.Level, error) {
	key := strings.ToUpper(strings.TrimSpace(s))
	if key == "WARNING" {
		key = "WARN"
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(key)); err != nil {
		return slog.LevelInfo, fmt.Errorf("unknown log level %q (use debug, info, warn or error)", s)
	}
	return lvl, nil
}

func setupLogging(level slog.Level) {
	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey && len(groups) == 0 {
				a.Value = slog.StringValue(a.Value.Time().Format("2006-01-02 15:04:05"))
			}
			return a
		},
	})
	slog.SetDefault(slog.New(handler))
}

func validateInterval(interval float64) float64 {
	if math.IsNaN(interval) || math.IsInf(interval, 0) {
		slog.Warn("Interval is not finite, using default", "requested", interval, "default", defaultInterval)
		return defaultInterval
	}
	if interval < minInterval {
		slog.Warn("Interval too small, clamping", "requested", interval, "min", minInterval)
		return minInterval
	}
	if interval > maxInterval {
		slog.Warn("Interval too large, clamping", "requested", interval, "max", maxInterval)
		return maxInterval
	}
	return interval
}

// compactMessage formats a short preview for desktop notifications (never alters clipboard).
func compactMessage(content string, limit int) string {
	if content == "" || limit <= 0 {
		return ""
	}
	preview := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(content)
	preview = strings.TrimSpace(preview)
	runes := []rune(preview)
	if len(runes) <= limit {
		return preview
	}
	if limit <= 3 {
		return string(runes[:limit])
	}
	return string(runes[:limit-3]) + "..."
}

// resolveFilePath resolves symlinks (including dangling links and symlinked
// parent dirs) so atomic renames never destroy a symlink.
func resolveFilePath(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		return resolved, nil
	}
	if info, err := os.Lstat(absPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if target, err := os.Readlink(absPath); err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(absPath), target)
			}
			absPath = filepath.Clean(target)
		}
	}
	if resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(absPath)); err == nil {
		return filepath.Join(resolvedDir, filepath.Base(absPath)), nil
	}
	return absPath, nil
}

// ------------------------------------------------------------------
// State machine & ClipboardSync
// ------------------------------------------------------------------

type State int

const (
	Waiting State = iota
	WritingClipToFile
	CopyingFileToClip
)

type notifyPayload struct {
	title   string
	message string
}

type ioBackends struct {
	readClip  func() (string, error)
	writeClip func(string) error
	notify    func(title, message string, icon any) error
}

func defaultBackends() ioBackends {
	return ioBackends{
		readClip:  clipboard.ReadAll,
		writeClip: clipboard.WriteAll,
		notify:    beeep.Notify,
	}
}

type fileMeta struct {
	mtime time.Time
	size  int64
	ino   uint64 // inode on Unix (0 elsewhere); catches same-mtime/same-size atomic replaces
}

func metaFromInfo(info os.FileInfo) fileMeta {
	return fileMeta{
		mtime: info.ModTime(),
		size:  info.Size(),
		ino:   fileInode(info),
	}
}

func (m fileMeta) isZero() bool {
	return m.mtime.IsZero()
}

func (m fileMeta) equal(other fileMeta) bool {
	return m.mtime.Equal(other.mtime) && m.size == other.size && m.ino == other.ino
}

// failureTracker turns a per-poll stream of failures into one Error when a failure
// persists past failureGrace and one Info when it recovers; transient blips stay at Debug.
type failureTracker struct {
	what     string
	since    time.Time // start of the current failure streak; zero while healthy
	reported bool
}

func (f *failureTracker) fail(now time.Time, err error) {
	if f.since.IsZero() {
		f.since = now
	}
	switch d := now.Sub(f.since); {
	case f.reported:
		slog.Debug(f.what+" still failing", "err", err)
	case d >= failureGrace:
		slog.Error(f.what+" failing", "for", d.Round(time.Second), "err", err)
		f.reported = true
	default:
		slog.Debug(f.what+" failed", "err", err)
	}
}

func (f *failureTracker) ok(now time.Time) {
	if f.reported {
		slog.Info(f.what+" recovered", "after", now.Sub(f.since).Round(time.Second))
	}
	f.since, f.reported = time.Time{}, false
}

// ClipboardSync bridges clipboard and file while preserving exact bytes verbatim.
type ClipboardSync struct {
	filePath                string
	dir                     string
	fileName                string
	enableNotifications     bool
	hideNotificationContent bool

	io       ioBackends
	notifyCh chan notifyPayload
	now      func() time.Time

	// Sync caches (updated only after reads/writes succeed).
	clipReady         bool
	lastClip          string
	oversizedClipHash [sha256.Size]byte
	lastFileMeta      fileMeta
	lastFileContent   string

	// Pending payloads waiting for the next state step.
	pendingClip        string
	pendingFileContent string
	pendingMeta        fileMeta

	// Log/scan deduplication state.
	lastDirMtime  time.Time
	lastConflicts []string
	lastEmptyMeta fileMeta

	// Persistent-failure reporting (one Error per streak, one Info on recovery).
	clipReadFail  failureTracker
	clipWriteFail failureTracker
	fileReadFail  failureTracker
	fileWriteFail failureTracker
}

func NewClipboardSync(path string, enableNotifications, hideNotificationContent bool) (*ClipboardSync, error) {
	return newClipboardSync(path, enableNotifications, hideNotificationContent, defaultBackends())
}

func newClipboardSync(path string, enableNotifications, hideNotificationContent bool, io ioBackends) (*ClipboardSync, error) {
	resolvedPath, err := resolveFilePath(path)
	if err != nil {
		return nil, err
	}
	if err := ensureFileExists(resolvedPath); err != nil {
		return nil, err
	}

	c := &ClipboardSync{
		filePath:                resolvedPath,
		dir:                     filepath.Dir(resolvedPath),
		fileName:                filepath.Base(resolvedPath),
		enableNotifications:     enableNotifications,
		hideNotificationContent: hideNotificationContent,
		io:                      io,
		notifyCh:                make(chan notifyPayload, 1),
		now:                     time.Now,
		clipReadFail:            failureTracker{what: "Clipboard read"},
		clipWriteFail:           failureTracker{what: "Clipboard write"},
		fileReadFail:            failureTracker{what: "File read"},
		fileWriteFail:           failureTracker{what: "File write"},
	}

	if enableNotifications {
		go c.notificationWorker()
	}

	// Seed initial caches without modifying either clipboard or file.
	if clip, ok := c.safePaste(); ok {
		c.initClip(clip)
	}
	if meta, err := c.getFileMeta(); err == nil {
		if content, skipReason, err := c.safeRead(); err == nil {
			c.lastFileMeta = meta
			if skipReason == "" {
				c.lastFileContent = content
			}
		}
	}

	return c, nil
}

func ensureFileExists(path string) error {
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("could not create file %s: %w", path, err)
	}
	return f.Close()
}

// initClip seeds lastClip. Non-UTF-8 clips within the size limit are retained too,
// so the lastClip equality check skips them until the clipboard changes.
func (c *ClipboardSync) initClip(clip string) {
	if len(clip) > maxContentBytes {
		c.oversizedClipHash = sha256.Sum256([]byte(clip))
		c.lastClip = ""
	} else {
		c.lastClip = clip
	}
	c.clipReady = true
}

// ------------------------------------------------------------------
// Low-level I/O helpers (preserve exact bytes, never alter content)
// ------------------------------------------------------------------

func (c *ClipboardSync) notificationWorker() {
	for p := range c.notifyCh {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Warn("Notification panic recovered", "err", r)
				}
			}()
			if err := c.io.notify(p.title, p.message, ""); err != nil {
				slog.Warn("Notification failed", "err", err)
			}
		}()
	}
}

func (c *ClipboardSync) showNotification(title, message string) {
	if !c.enableNotifications {
		return
	}
	select {
	case <-c.notifyCh:
	default:
	}
	select {
	case c.notifyCh <- notifyPayload{title: title, message: message}:
	default:
	}
}

func (c *ClipboardSync) getFileMeta() (fileMeta, error) {
	info, err := os.Stat(c.filePath)
	if err != nil {
		return fileMeta{}, err
	}
	return metaFromInfo(info), nil
}

func (c *ClipboardSync) safePaste() (string, bool) {
	for attempt := 0; attempt < ioRetries; attempt++ {
		text, err := c.io.readClip()
		if err == nil {
			c.clipReadFail.ok(c.now())
			return text, true
		}
		if attempt < ioRetries-1 {
			time.Sleep(retryDelay)
			continue
		}
		c.clipReadFail.fail(c.now(), err)
	}
	return "", false
}

func (c *ClipboardSync) safeCopy(content string) error {
	var err error
	for attempt := 0; attempt < ioRetries; attempt++ {
		if err = c.io.writeClip(content); err == nil {
			return nil
		}
		if attempt < ioRetries-1 {
			time.Sleep(retryDelay)
		}
	}
	return err
}

// safeRead reads at most maxContentBytes+1 raw bytes in a single open/read pass.
// A non-empty skipReason means the file was read but cannot be synced
// (too large or not valid UTF-8); its content is not returned.
func (c *ClipboardSync) safeRead() (content, skipReason string, err error) {
	f, err := os.Open(c.filePath)
	if err != nil {
		return "", "", err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxContentBytes+1))
	if err != nil {
		return "", "", err
	}
	if len(data) > maxContentBytes {
		return "", "File content exceeds size limit, skipping clipboard copy", nil
	}
	if !utf8.Valid(data) {
		return "", "File is not valid UTF-8, skipping clipboard copy", nil
	}
	return string(data), "", nil
}

// atomicWrite writes exact bytes via a unique 0600 temp file + atomic rename
// and returns the temp file's metadata captured right before rename.
func (c *ClipboardSync) atomicWrite(content string) (fileMeta, error) {
	f, err := os.CreateTemp(c.dir, "."+c.fileName+".*.tmp")
	if err != nil {
		return fileMeta{}, err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		return fileMeta{}, err
	}
	if err := f.Close(); err != nil {
		return fileMeta{}, err
	}
	info, err := os.Stat(tmp)
	if err != nil {
		return fileMeta{}, err
	}

	var renameErr error
	for attempt := 0; attempt < ioRetries; attempt++ {
		if renameErr = os.Rename(tmp, c.filePath); renameErr == nil {
			cleanup = false
			return metaFromInfo(info), nil
		}
		if attempt < ioRetries-1 {
			time.Sleep(retryDelay)
		}
	}
	return fileMeta{}, renameErr
}

// isConflictName reports whether name looks like a sync-tool conflict copy of fileName:
//   - rclone/Syncthing style appends a suffix: "sync_clipboard.txt.conflict1"
//   - OneDrive/Dropbox style inserts before the extension: "sync_clipboard-DESKTOP-ABC.txt"
//
// rclone's in-flight download files ("sync_clipboard.txt.2080f120.partial") are excluded.
func isConflictName(fileName, name string) bool {
	if name == fileName || strings.HasSuffix(name, ".partial") {
		return false
	}
	if strings.HasPrefix(name, fileName) {
		return true
	}
	stem, ext := fileName, ""
	if i := strings.LastIndex(fileName, "."); i > 0 {
		stem, ext = fileName[:i], fileName[i:]
	}
	return strings.HasPrefix(name, stem+"-") && strings.HasSuffix(name, ext)
}

func (c *ClipboardSync) checkConflicts() {
	dirInfo, err := os.Stat(c.dir)
	if err != nil || dirInfo.ModTime().Equal(c.lastDirMtime) {
		return
	}
	c.lastDirMtime = dirInfo.ModTime()

	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}

	var conflicts []string
	for _, entry := range entries {
		name := entry.Name()
		if !isConflictName(c.fileName, name) {
			continue
		}
		if entry.Type().IsRegular() {
			conflicts = append(conflicts, name)
		} else if info, err := entry.Info(); err == nil && !info.IsDir() {
			conflicts = append(conflicts, name)
		}
	}
	sort.Strings(conflicts)

	if !slices.Equal(conflicts, c.lastConflicts) {
		c.lastConflicts = conflicts
		if len(conflicts) > 0 {
			slog.Warn("Potential conflict files detected", "files", conflicts)
		} else {
			slog.Info("Conflict files cleared")
		}
	}
}

// ------------------------------------------------------------------
// State machine transitions
// ------------------------------------------------------------------

func (c *ClipboardSync) Transition(state State) State {
	switch state {
	case Waiting:
		return c.poll()
	case WritingClipToFile:
		return c.writeClipToFile()
	case CopyingFileToClip:
		return c.copyFileToClip()
	default:
		return Waiting
	}
}

func (c *ClipboardSync) poll() State {
	if next := c.checkClipboard(); next != Waiting {
		return next
	}
	return c.checkFile()
}

func (c *ClipboardSync) checkClipboard() State {
	currentClip, ok := c.safePaste()
	if !ok {
		return Waiting
	}
	if !c.clipReady {
		c.initClip(currentClip)
		return Waiting
	}
	if currentClip == c.lastClip {
		return Waiting
	}
	if currentClip == "" {
		slog.Debug("Clipboard is empty or non-text, skipping file write")
		c.lastClip = ""
		c.oversizedClipHash = [sha256.Size]byte{}
		return Waiting
	}
	if len(currentClip) > maxContentBytes {
		digest := sha256.Sum256([]byte(currentClip))
		if digest != c.oversizedClipHash {
			slog.Warn("Clipboard content exceeds size limit, skipping file write", "bytes", len(currentClip), "limit", maxContentBytes)
			c.oversizedClipHash = digest
		}
		return Waiting
	}
	if !utf8.ValidString(currentClip) {
		slog.Warn("Clipboard content is not valid UTF-8, skipping file write", "bytes", len(currentClip))
		c.lastClip = currentClip // within the size limit, so retaining it is cheap
		return Waiting
	}

	c.oversizedClipHash = [sha256.Size]byte{}
	c.pendingClip = currentClip
	return WritingClipToFile
}

func (c *ClipboardSync) checkFile() State {
	currentMeta, err := c.getFileMeta()
	if err != nil {
		// Briefly missing during cloud-sync swaps; reported only if it persists.
		c.fileReadFail.fail(c.now(), err)
		return Waiting
	}

	c.checkConflicts()

	if !c.lastFileMeta.isZero() && currentMeta.equal(c.lastFileMeta) {
		c.fileReadFail.ok(c.now())
		return Waiting
	}

	content, skipReason, err := c.safeRead()
	if err != nil {
		c.fileReadFail.fail(c.now(), err)
		return Waiting
	}
	c.fileReadFail.ok(c.now())
	if skipReason != "" {
		// Consume this file version: warn once, re-read only when metadata changes.
		slog.Warn(skipReason, "file", c.filePath, "limit", maxContentBytes)
		c.lastFileMeta = currentMeta
		return Waiting
	}
	if content == "" {
		if !currentMeta.equal(c.lastEmptyMeta) {
			slog.Debug("File is empty (cloud sync lock?), waiting", "file", c.filePath)
			c.lastEmptyMeta = currentMeta
		}
		return Waiting
	}
	c.lastEmptyMeta = fileMeta{}

	if content != c.lastFileContent {
		c.pendingFileContent = content
		c.pendingMeta = currentMeta
		return CopyingFileToClip
	}

	c.lastFileMeta = currentMeta
	slog.Debug("File metadata changed but content unchanged", "file", c.filePath)
	return Waiting
}

// unsyncedFileChange returns the file's content if it changed since the last sync and
// would be lost by writing clip over it (both sides changed within one poll), else "".
func (c *ClipboardSync) unsyncedFileChange(clip string) string {
	if c.lastFileMeta.isZero() {
		return ""
	}
	meta, err := c.getFileMeta()
	if err != nil || meta.equal(c.lastFileMeta) {
		return ""
	}
	content, skipReason, err := c.safeRead()
	if err != nil || skipReason != "" || content == "" || content == c.lastFileContent || content == clip {
		return ""
	}
	return content
}

func (c *ClipboardSync) writeClipToFile() State {
	content := c.pendingClip
	c.pendingClip = ""
	if content == "" {
		return Waiting
	}

	overwritten := c.unsyncedFileChange(content)
	writtenMeta, err := c.atomicWrite(content)
	if err != nil {
		// Caches stay untouched so the next poll retries.
		c.fileWriteFail.fail(c.now(), err)
		return Waiting
	}
	c.fileWriteFail.ok(c.now())
	slog.Info("Clipboard -> File", "chars", utf8.RuneCountInString(content))
	if overwritten != "" {
		slog.Warn("File changed remotely in the same poll as the clipboard; clipboard won, remote content overwritten",
			"lost_chars", utf8.RuneCountInString(overwritten))
	}
	c.lastClip = content
	c.lastFileContent = content
	c.lastFileMeta = writtenMeta
	return Waiting
}

func (c *ClipboardSync) copyFileToClip() State {
	content := c.pendingFileContent
	meta := c.pendingMeta
	c.pendingFileContent = ""
	c.pendingMeta = fileMeta{}
	if content == "" {
		return Waiting
	}

	if err := c.safeCopy(content); err != nil {
		// Caches stay untouched so the next poll retries.
		c.clipWriteFail.fail(c.now(), err)
		return Waiting
	}
	c.clipWriteFail.ok(c.now())
	slog.Info("File -> Clipboard", "chars", utf8.RuneCountInString(content))
	c.lastClip = content
	c.clipReady = true
	c.lastFileContent = content
	c.lastFileMeta = meta
	c.oversizedClipHash = [sha256.Size]byte{}

	msg := compactMessage(content, 64)
	if c.hideNotificationContent {
		msg = "***"
	}
	c.showNotification("Synced to Clipboard", msg)
	return Waiting
}

// ------------------------------------------------------------------
// Entry point
// ------------------------------------------------------------------

func main() {
	filePath := flag.String("file-path", "./sync_clipboard.txt", "Path to the synced text file")
	interval := flag.Float64("interval", defaultInterval, fmt.Sprintf("Polling interval in seconds (%.2f..%.0f)", minInterval, maxInterval))
	noNotify := flag.Bool("no-notify", false, "Disable desktop notifications")
	hideNotifyContent := flag.Bool("hide-notify-content", false, "Mask clipboard content as '***' in notifications")
	logLevelFlag := flag.String("log-level", "info", "Log verbosity: debug, info, warn, or error")
	versionFlag := flag.Bool("version", false, "Show version and exit")

	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "clipsync %s — bidirectional plain-text (UTF-8) clipboard sync.\n\n", Version)
		fmt.Fprintf(out, "Usage: %s [options]\n\nOptions:\n", filepath.Base(os.Args[0]))
		flag.PrintDefaults()
	}

	flag.Parse()

	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected arguments: %s\n\n", strings.Join(flag.Args(), " "))
		flag.Usage()
		os.Exit(2)
	}

	if *versionFlag {
		fmt.Printf("clipsync %s\n", Version)
		os.Exit(0)
	}

	level, levelErr := parseLogLevel(*logLevelFlag)
	setupLogging(level)
	if levelErr != nil {
		slog.Warn("Invalid log level, defaulting to info", "err", levelErr)
	}

	*interval = validateInterval(*interval)

	syncFile, err := resolveFilePath(*filePath)
	if err != nil {
		slog.Error("Failed to resolve path", "err", err)
		os.Exit(1)
	}

	syncer, err := NewClipboardSync(syncFile, !*noNotify, *hideNotifyContent)
	if err != nil {
		slog.Error("Initialization failed", "err", err)
		os.Exit(1)
	}

	slog.Info("Sync started", "version", Version, "file", syncer.filePath, "interval", *interval, "notify", !*noNotify)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	state := Waiting
	intervalDuration := time.Duration(*interval * float64(time.Second))

	for {
		select {
		case <-sigChan:
			slog.Info("Stopped")
			return
		default:
		}

		tStart := time.Now()
		state = syncer.Transition(state)

		if state == Waiting {
			if sleepFor := intervalDuration - time.Since(tStart); sleepFor > 0 {
				timer := time.NewTimer(sleepFor)
				select {
				case <-sigChan:
					timer.Stop()
					slog.Info("Stopped")
					return
				case <-timer.C:
				}
			}
		}
	}
}
