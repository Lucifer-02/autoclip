import argparse
import hashlib
import logging
import math
import os
import queue
import signal
import tempfile
import threading
import time
from collections.abc import Callable
from enum import Enum, auto
from pathlib import Path

import pyperclip

__version__ = "0.6.2"

MAX_CONTENT_BYTES = 5 * 1024 * 1024  # 5 MiB
MIN_INTERVAL = 0.05
MAX_INTERVAL = 3600.0
DEFAULT_INTERVAL = 0.5
IO_RETRIES = 3
RETRY_DELAY = 0.05
# A failure must persist this long (seconds) before it is reported as an error, so
# routine clipboard locks and cloud-sync file swaps stay at debug level.
FAILURE_GRACE = 5.0

FileMeta = tuple[int, int, int]  # (mtime_ns, size, inode)

logger = logging.getLogger(__name__)


class State(Enum):
    WAITING = auto()
    WRITING_CLIP_TO_FILE = auto()
    COPYING_FILE_TO_CLIP = auto()


def parse_log_level(value: str) -> tuple[int, bool]:
    levels = {
        "DEBUG": logging.DEBUG,
        "INFO": logging.INFO,
        "WARN": logging.WARNING,
        "WARNING": logging.WARNING,
        "ERROR": logging.ERROR,
    }
    key = value.strip().upper()
    if key in levels:
        return levels[key], True
    return logging.INFO, False


def validate_interval(interval: float) -> float:
    if math.isnan(interval) or math.isinf(interval):
        logger.warning(
            "Interval %r is not finite, defaulting to %ss.", interval, DEFAULT_INTERVAL
        )
        return DEFAULT_INTERVAL
    if interval < MIN_INTERVAL:
        logger.warning(
            "Interval %ss is too small, clamping to %ss.", interval, MIN_INTERVAL
        )
        return MIN_INTERVAL
    if interval > MAX_INTERVAL:
        logger.warning(
            "Interval %ss is too large, clamping to %ss.", interval, MAX_INTERVAL
        )
        return MAX_INTERVAL
    return interval


def compact_message(content: str, limit: int = 64) -> str:
    """Format a short preview for desktop notifications (never alters clipboard)."""
    if not content or limit <= 0:
        return ""
    preview = content.replace("\r\n", " ").replace("\r", " ").replace("\n", " ").strip()
    if len(preview) <= limit:
        return preview
    if limit <= 3:
        return preview[:limit]
    return preview[: limit - 3] + "..."


def _encode_clip(clip: str) -> tuple[bytes, bool]:
    """Encode clipboard text as UTF-8; return (bytes, valid).

    Lone surrogates (e.g. a truncated emoji on Windows) cannot be encoded strictly;
    they are passed through so the size can still be measured, and valid=False.
    """
    try:
        return clip.encode("utf-8"), True
    except UnicodeEncodeError:
        return clip.encode("utf-8", "surrogatepass"), False


def _is_conflict_name(file_name: str, name: str) -> bool:
    """Return True if name looks like a sync-tool conflict copy of file_name.

    - rclone/Syncthing style appends a suffix: "sync_clipboard.txt.conflict1"
    - OneDrive/Dropbox style inserts before the extension: "sync_clipboard-DESKTOP-ABC.txt"

    rclone's in-flight download files ("sync_clipboard.txt.2080f120.partial") are excluded.
    """
    if name == file_name or name.endswith(".partial"):
        return False
    if name.startswith(file_name):
        return True
    stem, ext = file_name, ""
    if (i := file_name.rfind(".")) > 0:
        stem, ext = file_name[:i], file_name[i:]
    return name.startswith(stem + "-") and name.endswith(ext)


class _FailureTracker:
    """Turn a per-poll stream of failures into one error when a failure persists past
    FAILURE_GRACE and one info message on recovery; transient blips stay at debug."""

    def __init__(self, what: str) -> None:
        self.what = what
        self.since: float | None = None  # start of the current failure streak
        self.reported = False

    def fail(self, now: float, error: BaseException) -> None:
        if self.since is None:
            self.since = now
        elapsed = now - self.since
        if self.reported:
            logger.debug("%s still failing: %s", self.what, error)
        elif elapsed >= FAILURE_GRACE:
            logger.error("%s failing for %.0fs: %s", self.what, elapsed, error)
            self.reported = True
        else:
            logger.debug("%s failed: %s", self.what, error)

    def ok(self, now: float) -> None:
        if self.reported and self.since is not None:
            logger.info("%s recovered after %.0fs.", self.what, now - self.since)
        self.since = None
        self.reported = False


class ClipboardSync:
    """Bidirectional clipboard <-> file sync preserving exact UTF-8 content verbatim."""

    def __init__(
        self,
        file_path: Path,
        enable_notifications: bool = True,
        hide_notification_content: bool = False,
        *,
        paste_fn: Callable[[], str | None] = pyperclip.paste,
        copy_fn: Callable[[str], None] = pyperclip.copy,
        notify_fn: Callable[..., None] | None = None,
        now_fn: Callable[[], float] = time.monotonic,
    ) -> None:
        self.file_path = file_path.resolve()
        self.enable_notifications = enable_notifications
        self.hide_notification_content = hide_notification_content
        self._dir = self.file_path.parent
        self._file_name = self.file_path.name

        self._paste_fn = paste_fn
        self._copy_fn = copy_fn
        self._notify_fn: Callable[..., None] | None = notify_fn
        self._now = now_fn

        # Persistent-failure reporting (one error per streak, one info on recovery).
        self._clip_read_fail = _FailureTracker("Clipboard read")
        self._clip_write_fail = _FailureTracker("Clipboard write")
        self._file_read_fail = _FailureTracker("File read")
        self._file_write_fail = _FailureTracker("File write")

        self._ensure_file_exists()

        # Single bounded worker thread prevents unbounded threads if notifications hang.
        # Lazy-import plyer only when notifications are enabled so --help/--version/--no-notify
        # stay silent on headless or non-dbus Linux setups.
        self._notify_queue: queue.Queue[tuple[str, str, int]] = queue.Queue(maxsize=1)
        if self.enable_notifications:
            if self._notify_fn is None:
                from plyer import notification

                self._notify_fn = notification.notify
            threading.Thread(target=self._notification_worker, daemon=True).start()

        # Sync caches (updated only after reads/writes succeed).
        self.last_clip = ""
        self._clip_ready = False
        self._oversized_clip_hash: bytes | None = None

        self.last_file_meta: FileMeta | None = None
        self.last_file_content = ""

        # Pending payloads waiting for the next state step.
        self._pending_clip = ""
        self._pending_file_content = ""
        self._pending_meta: FileMeta | None = None

        # Log/scan deduplication state.
        self._last_dir_mtime: float | None = None
        self._last_conflicts: tuple[str, ...] = ()
        self._last_empty_meta: FileMeta | None = None

        # Seed initial state without modifying either clipboard or file.
        clip, clip_ok = self._safe_paste()
        if clip_ok:
            self._init_clip(clip)

        meta, meta_error = self._get_file_meta()
        if meta_error is None:
            content, skip_reason, read_error = self._safe_read()
            if read_error is None:
                self.last_file_meta = meta
                if skip_reason is None:
                    self.last_file_content = content

    # ------------------------------------------------------------------
    # Low-level I/O helpers (preserve exact bytes, never alter content)
    # ------------------------------------------------------------------

    def _ensure_file_exists(self) -> None:
        if self.file_path.exists():
            return
        try:
            fd = os.open(self.file_path, os.O_CREAT | os.O_WRONLY, 0o600)
            os.close(fd)
        except OSError as e:
            logger.critical("Could not create file %s: %s", self.file_path, e)
            raise

    def _init_clip(self, clip: str) -> None:
        """Seed last_clip. Invalid UTF-8 within the size limit is retained too, so
        the last_clip equality check skips it until the clipboard changes."""
        raw, _ = _encode_clip(clip)
        if len(raw) > MAX_CONTENT_BYTES:
            self._oversized_clip_hash = hashlib.sha256(raw).digest()
            self.last_clip = ""
        else:
            self.last_clip = clip
        self._clip_ready = True

    def _notification_worker(self) -> None:
        while True:
            title, message, timeout = self._notify_queue.get()
            if self._notify_fn is None:
                continue
            try:
                self._notify_fn(title=title, message=message, timeout=timeout)
            except Exception as e:  # noqa: BLE001 — plyer backends raise varied OS/DBus errors
                logger.warning("Notification failed: %s", e)

    def _show_notification(self, title: str, message: str, timeout: int = 1) -> None:
        if not self.enable_notifications:
            return
        try:
            self._notify_queue.get_nowait()
        except queue.Empty:
            pass
        try:
            self._notify_queue.put_nowait((title, message, timeout))
        except queue.Full:
            pass

    def _get_file_meta(self) -> tuple[FileMeta | None, OSError | None]:
        try:
            st = self.file_path.stat()
        except OSError as e:
            return None, e
        return (st.st_mtime_ns, st.st_size, st.st_ino), None

    def _safe_paste(self) -> tuple[str, bool]:
        for attempt in range(IO_RETRIES):
            try:
                text = self._paste_fn() or ""
            except Exception as e:  # noqa: BLE001 — pyperclip backends raise varied OS errors
                if attempt < IO_RETRIES - 1:
                    time.sleep(RETRY_DELAY)
                    continue
                self._clip_read_fail.fail(self._now(), e)
            else:
                self._clip_read_fail.ok(self._now())
                return text, True
        return "", False

    def _safe_copy(self, content: str) -> Exception | None:
        """Copy to clipboard with retries; return the last error, or None on success."""
        error: Exception | None = None
        for attempt in range(IO_RETRIES):
            try:
                self._copy_fn(content)
                return None
            except Exception as e:  # noqa: BLE001 — pyperclip backends raise varied OS errors
                error = e
                if attempt < IO_RETRIES - 1:
                    time.sleep(RETRY_DELAY)
        return error

    def _safe_read(self) -> tuple[str, str | None, OSError | None]:
        """Read up to MAX_CONTENT_BYTES+1 raw bytes; return (text, skip_reason, error).

        A skip_reason means the file was read but cannot be synced (too large or
        not valid UTF-8); its content is not returned.
        """
        try:
            with open(self.file_path, "rb") as f:
                raw = f.read(MAX_CONTENT_BYTES + 1)
        except OSError as e:
            return "", None, e

        if len(raw) > MAX_CONTENT_BYTES:
            return "", f"exceeds {MAX_CONTENT_BYTES}-byte limit", None
        try:
            return raw.decode("utf-8"), None, None
        except UnicodeDecodeError:
            return "", "is not valid UTF-8", None

    def _atomic_write(self, content: str) -> FileMeta:
        """Write exact UTF-8 bytes via a unique 0600 temp file + atomic rename."""
        data = content.encode("utf-8")
        fd, tmp_name = tempfile.mkstemp(
            dir=self._dir,
            prefix=f".{self._file_name}.",
            suffix=".tmp",
        )
        tmp_path = Path(tmp_name)
        try:
            try:
                f = os.fdopen(fd, "wb")
            except BaseException:
                os.close(fd)
                raise
            with f:
                f.write(data)

            st = tmp_path.stat()
            written_meta = (st.st_mtime_ns, st.st_size, st.st_ino)
            for attempt in range(IO_RETRIES):
                try:
                    os.replace(tmp_path, self.file_path)
                    break
                except OSError:
                    if attempt < IO_RETRIES - 1:
                        time.sleep(RETRY_DELAY)
                        continue
                    raise
            return written_meta
        except BaseException:
            try:
                tmp_path.unlink(missing_ok=True)
            except OSError:
                pass
            raise

    def _check_conflicts(self) -> None:
        try:
            dir_mtime = self._dir.stat().st_mtime
        except OSError:
            return
        if dir_mtime == self._last_dir_mtime:
            return
        self._last_dir_mtime = dir_mtime

        try:
            conflicts = tuple(
                sorted(
                    entry.name
                    for entry in os.scandir(self._dir)
                    if _is_conflict_name(self._file_name, entry.name)
                    and entry.is_file()
                )
            )
        except OSError:
            return

        if conflicts != self._last_conflicts:
            self._last_conflicts = conflicts
            if conflicts:
                logger.warning("Potential conflict files detected: %s", list(conflicts))
            else:
                logger.info("Conflict files cleared.")

    # ------------------------------------------------------------------
    # State machine
    # ------------------------------------------------------------------

    def transition(self, state: State) -> State:
        if state == State.WAITING:
            return self._poll()
        if state == State.WRITING_CLIP_TO_FILE:
            return self._write_clip_to_file()
        if state == State.COPYING_FILE_TO_CLIP:
            return self._copy_file_to_clip()
        return State.WAITING

    def _poll(self) -> State:
        next_state = self._check_clipboard()
        if next_state != State.WAITING:
            return next_state
        return self._check_file()

    def _check_clipboard(self) -> State:
        current_clip, ok = self._safe_paste()
        if not ok:
            return State.WAITING

        if not self._clip_ready:
            self._init_clip(current_clip)
            return State.WAITING

        if current_clip == self.last_clip:
            return State.WAITING

        if not current_clip:
            logger.debug("Clipboard is empty or non-text, skipping file write.")
            self.last_clip = ""
            self._oversized_clip_hash = None
            return State.WAITING

        raw, valid = _encode_clip(current_clip)
        if len(raw) > MAX_CONTENT_BYTES:
            digest = hashlib.sha256(raw).digest()
            if digest != self._oversized_clip_hash:
                logger.warning(
                    "Clipboard content (%d bytes) exceeds %d-byte limit, "
                    "skipping file write.",
                    len(raw),
                    MAX_CONTENT_BYTES,
                )
                self._oversized_clip_hash = digest
            return State.WAITING
        if not valid:
            logger.warning(
                "Clipboard content is not valid UTF-8 (lone surrogates), "
                "skipping file write."
            )
            self.last_clip = current_clip  # within the size limit, cheap to retain
            return State.WAITING

        self._oversized_clip_hash = None
        self._pending_clip = current_clip
        return State.WRITING_CLIP_TO_FILE

    def _check_file(self) -> State:
        current_meta, meta_error = self._get_file_meta()
        if meta_error is not None:
            # Briefly missing during cloud-sync swaps; reported only if it persists.
            self._file_read_fail.fail(self._now(), meta_error)
            return State.WAITING

        self._check_conflicts()

        if current_meta == self.last_file_meta:
            self._file_read_fail.ok(self._now())
            return State.WAITING

        content, skip_reason, read_error = self._safe_read()
        if read_error is not None:
            self._file_read_fail.fail(self._now(), read_error)
            return State.WAITING
        self._file_read_fail.ok(self._now())

        if skip_reason is not None:
            # Consume this file version: warn once, re-read only when metadata changes.
            logger.warning(
                "File %s %s, skipping clipboard copy.", self.file_path, skip_reason
            )
            self.last_file_meta = current_meta
            return State.WAITING

        if not content:
            if current_meta != self._last_empty_meta:
                logger.debug(
                    "File %s is empty (cloud sync lock?), waiting...", self.file_path
                )
                self._last_empty_meta = current_meta
            return State.WAITING

        self._last_empty_meta = None

        if content != self.last_file_content:
            self._pending_file_content = content
            self._pending_meta = current_meta
            return State.COPYING_FILE_TO_CLIP

        self.last_file_meta = current_meta
        logger.debug(
            "File %s metadata changed but content is unchanged.", self.file_path
        )
        return State.WAITING

    def _unsynced_file_change(self, clip: str) -> str:
        """Return the file's content if it changed since the last sync and would be
        lost by writing clip over it (both sides changed within one poll), else ""."""
        if self.last_file_meta is None:
            return ""
        meta, meta_error = self._get_file_meta()
        if meta_error is not None or meta == self.last_file_meta:
            return ""
        content, skip_reason, read_error = self._safe_read()
        if (
            read_error is not None
            or skip_reason is not None
            or content in ("", self.last_file_content, clip)
        ):
            return ""
        return content

    def _write_clip_to_file(self) -> State:
        content = self._pending_clip
        self._pending_clip = ""
        if not content:
            return State.WAITING

        overwritten = self._unsynced_file_change(content)
        try:
            written_meta = self._atomic_write(content)
        except OSError as e:
            # Caches stay untouched so the next poll retries.
            self._file_write_fail.fail(self._now(), e)
            return State.WAITING
        self._file_write_fail.ok(self._now())
        logger.info("Clipboard -> File (%d chars)", len(content))
        if overwritten:
            logger.warning(
                "File changed remotely in the same poll as the clipboard; clipboard "
                "won, remote content (%d chars) overwritten.",
                len(overwritten),
            )
        self.last_clip = content
        self.last_file_content = content
        self.last_file_meta = written_meta
        return State.WAITING

    def _copy_file_to_clip(self) -> State:
        content = self._pending_file_content
        meta = self._pending_meta
        self._pending_file_content = ""
        self._pending_meta = None
        if not content:
            return State.WAITING

        error = self._safe_copy(content)
        if error is not None:
            # Caches stay untouched so the next poll retries.
            self._clip_write_fail.fail(self._now(), error)
            return State.WAITING
        self._clip_write_fail.ok(self._now())

        logger.info("File -> Clipboard (%d chars)", len(content))
        self.last_clip = content
        self._clip_ready = True
        self.last_file_content = content
        self.last_file_meta = meta
        self._oversized_clip_hash = None

        notify_msg = (
            "***" if self.hide_notification_content else compact_message(content)
        )
        self._show_notification("Synced to Clipboard", notify_msg, timeout=1)
        return State.WAITING


# ------------------------------------------------------------------
# Entry point
# ------------------------------------------------------------------


def main() -> None:
    parser = argparse.ArgumentParser(
        prog="clipsync",
        description=(
            "Bidirectional plain-text (UTF-8) clipboard sync bridging the system "
            "clipboard and a local text file."
        ),
        formatter_class=argparse.ArgumentDefaultsHelpFormatter,
    )
    parser.add_argument(
        "--file-path",
        type=Path,
        default=Path("./sync_clipboard.txt"),
        help="Path to the synced text file",
    )
    parser.add_argument(
        "--interval",
        type=float,
        default=DEFAULT_INTERVAL,
        help=f"Polling interval in seconds ({MIN_INTERVAL}..{int(MAX_INTERVAL)})",
    )
    parser.add_argument(
        "--no-notify",
        action="store_true",
        help="Disable desktop notifications",
    )
    parser.add_argument(
        "--hide-notify-content",
        action="store_true",
        help="Mask clipboard content as '***' in notifications",
    )
    parser.add_argument(
        "--log-level",
        type=str,
        default="info",
        help="Log verbosity: debug, info, warn, or error",
    )
    parser.add_argument(
        "--version",
        action="version",
        version=f"clipsync {__version__}",
    )
    args = parser.parse_args()

    level, level_ok = parse_log_level(args.log_level)
    logging.basicConfig(
        level=level,
        format="%(asctime)s [%(levelname)s] %(message)s",
        datefmt="%Y-%m-%d %H:%M:%S",
    )
    if not level_ok:
        logger.warning(
            "Unknown log level %r (use debug, info, warn or error), "
            "defaulting to info.",
            args.log_level,
        )

    args.interval = validate_interval(args.interval)
    sync_file = args.file_path.resolve()

    syncer = ClipboardSync(
        file_path=sync_file,
        enable_notifications=not args.no_notify,
        hide_notification_content=args.hide_notify_content,
    )

    logger.info(
        "Sync started (v%s) — file: %s, interval: %ss, notify: %s. Press Ctrl+C to stop.",
        __version__,
        syncer.file_path,
        args.interval,
        "off" if args.no_notify else "on",
    )

    stop_event = threading.Event()
    signal.signal(signal.SIGINT, lambda *_: stop_event.set())
    signal.signal(signal.SIGTERM, lambda *_: stop_event.set())

    state = State.WAITING
    while not stop_event.is_set():
        t_start = time.monotonic()
        state = syncer.transition(state)
        if state == State.WAITING:
            sleep_for = args.interval - (time.monotonic() - t_start)
            if sleep_for > 0:
                stop_event.wait(sleep_for)

    logger.info("Stopped.")


if __name__ == "__main__":
    main()
