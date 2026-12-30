import importlib.util
import math
import os
import stat
import sys
import tempfile
import types
import unittest
from pathlib import Path

# Allow running tests with stdlib python3 when pyperclip is only in .venv.
if importlib.util.find_spec("pyperclip") is None:

    class _FakePyperclip(types.ModuleType):
        @staticmethod
        def paste() -> str:
            return ""

        @staticmethod
        def copy(_text: str) -> None:
            return None

    sys.modules["pyperclip"] = _FakePyperclip("pyperclip")

import main as autoclip


class FakeClipboard:
    def __init__(self, text: str = "") -> None:
        self.text = text
        self.read_error: Exception | None = None
        self.write_error: Exception | None = None

    def paste(self) -> str:
        if self.read_error is not None:
            raise self.read_error
        return self.text

    def copy(self, text: str) -> None:
        if self.write_error is not None:
            raise self.write_error
        self.text = text


class FakeClock:
    def __init__(self) -> None:
        self.t = 1000.0

    def __call__(self) -> float:
        return self.t


class TestAutoClip(unittest.TestCase):
    @staticmethod
    def _make(
        sync_file: Path, clip: FakeClipboard, clock: FakeClock | None = None
    ) -> autoclip.ClipboardSync:
        return autoclip.ClipboardSync(
            sync_file,
            enable_notifications=False,
            paste_fn=clip.paste,
            copy_fn=clip.copy,
            now_fn=clock or FakeClock(),
        )

    @staticmethod
    def _poll(s: autoclip.ClipboardSync) -> None:
        """Run one full poll: WAITING plus the follow-up write/copy step, if any."""
        state = s.transition(autoclip.State.WAITING)
        if state != autoclip.State.WAITING:
            s.transition(state)

    @staticmethod
    def _bump_mtime(path: Path, seconds: float = 2.0) -> tuple[int, int, int]:
        """Move path's mtime into the future so the next poll sees a new version."""
        future = path.stat().st_mtime + seconds
        os.utime(path, (future, future))
        st = path.stat()
        return (st.st_mtime_ns, st.st_size, st.st_ino)

    def test_compact_message(self) -> None:
        self.assertEqual(autoclip.compact_message("a\r\nb\rc\nd", 64), "a b c d")
        self.assertEqual(autoclip.compact_message("abcdef", 2), "ab")
        self.assertEqual(autoclip.compact_message("abcdef", 0), "")
        self.assertEqual(autoclip.compact_message("abcdef", 5), "ab...")

    def test_validate_interval(self) -> None:
        self.assertEqual(
            autoclip.validate_interval(float("nan")), autoclip.DEFAULT_INTERVAL
        )
        self.assertEqual(
            autoclip.validate_interval(float("inf")), autoclip.DEFAULT_INTERVAL
        )
        self.assertEqual(autoclip.validate_interval(-0.1), autoclip.MIN_INTERVAL)
        self.assertEqual(autoclip.validate_interval(999999.0), autoclip.MAX_INTERVAL)
        self.assertTrue(math.isclose(autoclip.validate_interval(1.25), 1.25))

    def test_parse_log_level(self) -> None:
        lvl, ok = autoclip.parse_log_level("debug")
        self.assertTrue(ok)
        self.assertEqual(lvl, 10)
        lvl, ok = autoclip.parse_log_level("WARN")
        self.assertTrue(ok)
        self.assertEqual(lvl, 30)
        lvl, ok = autoclip.parse_log_level("bogus")
        self.assertFalse(ok)
        self.assertEqual(lvl, 20)

    def test_verbatim_bytes_preserved_and_permissions_0600(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            clip = FakeClipboard("init")
            s = self._make(sync_file, clip)

            clip.text = "  line1\r\nline2\rline3\n  "
            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.WRITING_CLIP_TO_FILE)
            state = s.transition(state)
            self.assertEqual(state, autoclip.State.WAITING)

            self.assertEqual(sync_file.read_bytes(), b"  line1\r\nline2\rline3\n  ")
            mode = stat.S_IMODE(sync_file.stat().st_mode)
            self.assertEqual(mode, 0o600)

    def test_transient_copy_error_retries_next_cycle(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            sync_file.write_bytes(b"initial")
            clip = FakeClipboard("initial")
            s = self._make(sync_file, clip)

            sync_file.write_bytes(b"  from-remote\r\nline2  ")
            self._bump_mtime(sync_file)

            clip.write_error = RuntimeError("clipboard locked")
            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.COPYING_FILE_TO_CLIP)
            state = s.transition(state)
            self.assertEqual(state, autoclip.State.WAITING)
            self.assertIsNotNone(s._clip_write_fail.since)  # failure streak started

            clip.write_error = None
            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.COPYING_FILE_TO_CLIP)
            s.transition(state)
            self.assertEqual(clip.text, "  from-remote\r\nline2  ")
            self.assertIsNone(s._clip_write_fail.since)  # recovery clears it

    def test_empty_clipboard_does_not_wipe_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            sync_file.write_bytes(b"keep-me")
            clip = FakeClipboard("keep-me")
            s = self._make(sync_file, clip)

            clip.text = ""
            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.WAITING)
            self.assertEqual(sync_file.read_bytes(), b"keep-me")

    def test_init_clipboard_failure_does_not_clobber_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            sync_file.write_bytes(b"remote-content")
            clip = FakeClipboard("old-local-clip")
            clip.read_error = RuntimeError("not ready")
            s = self._make(sync_file, clip)

            clip.read_error = None
            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.WAITING)
            self.assertEqual(sync_file.read_bytes(), b"remote-content")

    def test_oversized_file_skipped_without_retaining(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            sync_file.write_bytes(b"ok")
            clip = FakeClipboard("ok")
            s = self._make(sync_file, clip)

            sync_file.write_bytes(b"A" * (autoclip.MAX_CONTENT_BYTES + 10))
            self._bump_mtime(sync_file)

            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.WAITING)
            self.assertLessEqual(len(s.last_file_content), autoclip.MAX_CONTENT_BYTES)

    def test_conflict_check_handles_glob_metacharacters(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            subdir = Path(tmp) / "dir[1]"
            subdir.mkdir()
            sync_file = subdir / "clip[0].txt"
            conflict_file = subdir / "clip[0].txt.conflict1"
            sync_file.write_bytes(b"ok")
            conflict_file.write_bytes(b"dup")

            clip = FakeClipboard("ok")
            s = self._make(sync_file, clip)
            s._check_conflicts()
            self.assertEqual(s._last_conflicts, ("clip[0].txt.conflict1",))

    def test_conflict_name_patterns(self) -> None:
        f = "sync_clipboard.txt"
        for name in (
            "sync_clipboard.txt.conflict1",  # rclone
            "sync_clipboard-DESKTOP-ABC.txt",  # OneDrive
            "sync_clipboard-DESKTOP-ABC-2.txt",  # OneDrive, repeated
        ):
            self.assertTrue(autoclip._is_conflict_name(f, name), name)
        for name in (
            f,
            ".sync_clipboard.txt.abc123.tmp",  # our own atomic-write temp file
            "sync_clipboard_old.txt",
            "sync_clipboard-DESKTOP-ABC.md",
            "other.txt",
            "sync_clipboard.txt.2080f120.partial",  # rclone download in flight
        ):
            self.assertFalse(autoclip._is_conflict_name(f, name), name)
        # Extensionless and dotfile names keep the whole name as the stem.
        self.assertTrue(autoclip._is_conflict_name("clip", "clip-PC"))
        self.assertTrue(autoclip._is_conflict_name(".clip", ".clip-PC"))
        self.assertFalse(autoclip._is_conflict_name(".clip", "-PC"))

    def test_onedrive_conflict_file_detected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            sync_file.write_bytes(b"ok")
            (Path(tmp) / "sync_clipboard-DESKTOP-ABC.txt").write_bytes(b"dup")

            s = self._make(sync_file, FakeClipboard("ok"))
            s._check_conflicts()
            self.assertEqual(s._last_conflicts, ("sync_clipboard-DESKTOP-ABC.txt",))

    def test_lone_surrogate_clipboard_skipped_without_crash(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            sync_file.write_bytes(b"keep-me")
            clip = FakeClipboard("bad\ud83d")  # unencodable at startup too
            s = self._make(sync_file, clip)

            for _ in range(2):
                state = s.transition(autoclip.State.WAITING)
                self.assertEqual(state, autoclip.State.WAITING)
            clip.text = "also\udc00bad"
            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.WAITING)
            self.assertEqual(s.last_clip, clip.text)  # retained: repeats short-circuit
            self.assertEqual(sync_file.read_bytes(), b"keep-me")

            clip.text = "good"
            self.assertEqual(
                s.transition(autoclip.State.WAITING),
                autoclip.State.WRITING_CLIP_TO_FILE,
            )

    def test_invalid_utf8_file_skipped_until_mtime_changes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            sync_file.write_bytes(b"ok")
            clip = FakeClipboard("ok")
            s = self._make(sync_file, clip)

            sync_file.write_bytes(b"a\xff\xfeb")
            bad_meta = self._bump_mtime(sync_file)
            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.WAITING)
            self.assertEqual(clip.text, "ok")
            self.assertEqual(s.last_file_meta, bad_meta)  # version consumed, no re-read

            sync_file.write_bytes(b"fixed")
            self._bump_mtime(sync_file, 4.0)
            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.COPYING_FILE_TO_CLIP)
            s.transition(state)
            self.assertEqual(clip.text, "fixed")

    def test_same_mtime_different_size_detected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            sync_file.write_bytes(b"v1")
            clip = FakeClipboard("v1")
            s = self._make(sync_file, clip)
            orig_st = sync_file.stat()

            sync_file.write_bytes(b"version-two")
            os.utime(sync_file, ns=(orig_st.st_atime_ns, orig_st.st_mtime_ns))

            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.COPYING_FILE_TO_CLIP)
            s.transition(state)
            self.assertEqual(clip.text, "version-two")

    def test_same_mtime_same_size_atomic_replace_detected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sync_file = Path(tmp) / "sync_clipboard.txt"
            sync_file.write_bytes(b"v1")
            clip = FakeClipboard("v1")
            s = self._make(sync_file, clip)
            orig_st = sync_file.stat()

            tmp_file = Path(tmp) / ".tmp_replace"
            tmp_file.write_bytes(b"v2")
            os.utime(tmp_file, ns=(orig_st.st_atime_ns, orig_st.st_mtime_ns))
            os.replace(tmp_file, sync_file)

            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.COPYING_FILE_TO_CLIP)
            s.transition(state)
            self.assertEqual(clip.text, "v2")


if __name__ == "__main__":
    unittest.main()


class TestFailureReporting(unittest.TestCase):
    """Persistent failures are reported once as errors; transient blips stay quiet."""

    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.dir = Path(self._tmp.name)
        self.sync_file = self.dir / "sync_clipboard.txt"
        self.clock = FakeClock()

    def _make(self, clip: FakeClipboard) -> autoclip.ClipboardSync:
        return TestAutoClip._make(self.sync_file, clip, self.clock)

    def _poll_for(self, s: autoclip.ClipboardSync, seconds: float) -> None:
        for _ in range(int(seconds / 0.5)):
            TestAutoClip._poll(s)
            self.clock.t += 0.5

    @staticmethod
    def _count(logs: list[str], substr: str) -> int:
        return sum(substr in line for line in logs)

    def test_tracker_reports_once_after_grace_and_recovery(self) -> None:
        f = autoclip._FailureTracker("Thing")
        boom = RuntimeError("boom")
        with self.assertLogs(autoclip.logger, "DEBUG") as cm:
            f.fail(1000.0, boom)
            f.fail(1000.0 + autoclip.FAILURE_GRACE - 1, boom)
            self.assertEqual(self._count(cm.output, "ERROR"), 0)
            f.fail(1000.0 + autoclip.FAILURE_GRACE, boom)
            f.fail(1100.0, boom)
            self.assertEqual(self._count(cm.output, "ERROR:main:Thing failing"), 1)
            f.ok(1100.0)
            f.ok(1100.0)
            self.assertEqual(self._count(cm.output, "Thing recovered"), 1)
            # A short blip after recovery stays at debug.
            f.fail(1200.0, boom)
            f.ok(1200.0)
        self.assertEqual(self._count(cm.output, "ERROR"), 1)
        self.assertEqual(self._count(cm.output, "recovered"), 1)

    def test_persistent_clipboard_read_failure_reported(self) -> None:
        self.sync_file.write_bytes(b"x")
        clip = FakeClipboard()
        clip.read_error = RuntimeError("no clipboard utilities available")
        s = self._make(clip)
        with self.assertLogs(autoclip.logger, "DEBUG") as cm:
            self._poll_for(s, 6)
        errors = [m for m in cm.output if m.startswith("ERROR")]
        self.assertEqual(len(errors), 1, cm.output)
        self.assertIn("Clipboard read failing", errors[0])
        self.assertIn("no clipboard utilities available", errors[0])

    def test_missing_file_reported_after_grace(self) -> None:
        self.sync_file.write_bytes(b"x")
        s = self._make(FakeClipboard("x"))
        self.sync_file.unlink()
        with self.assertLogs(autoclip.logger, "DEBUG") as cm:
            TestAutoClip._poll(s)
            self.assertEqual(self._count(cm.output, "ERROR"), 0)  # brief swap: quiet
            self.clock.t += autoclip.FAILURE_GRACE
            TestAutoClip._poll(s)
            self.assertEqual(self._count(cm.output, "ERROR:main:File read failing"), 1)
            self.sync_file.write_bytes(b"x")
            TestAutoClip._poll(s)
        self.assertEqual(self._count(cm.output, "File read recovered"), 1)

    @unittest.skipIf(os.name != "posix" or os.geteuid() == 0, "needs POSIX non-root")
    def test_persistent_write_failure_logged_once_and_retried(self) -> None:
        self.sync_file.write_bytes(b"old")
        clip = FakeClipboard("old")
        s = self._make(clip)
        self.dir.chmod(0o500)  # temp file creation fails
        self.addCleanup(self.dir.chmod, 0o700)

        clip.text = "new"
        with self.assertLogs(autoclip.logger, "DEBUG") as cm:
            self._poll_for(s, 10)
            self.assertEqual(self._count(cm.output, "ERROR"), 1, cm.output)
            self.assertEqual(self._count(cm.output, "Clipboard -> File"), 0)
            self.dir.chmod(0o700)
            TestAutoClip._poll(s)
        self.assertEqual(self.sync_file.read_bytes(), b"new")
        self.assertEqual(self._count(cm.output, "File write recovered"), 1)

    def test_simultaneous_change_warns_about_overwrite(self) -> None:
        self.sync_file.write_bytes(b"base")
        clip = FakeClipboard("base")
        s = self._make(clip)
        # Remote edit and local copy land in the same poll.
        self.sync_file.write_bytes(b"remote edit")
        TestAutoClip._bump_mtime(self.sync_file)
        clip.text = "local copy"
        with self.assertLogs(autoclip.logger, "DEBUG") as cm:
            state = s.transition(autoclip.State.WAITING)
            self.assertEqual(state, autoclip.State.WRITING_CLIP_TO_FILE)
            s.transition(state)
        self.assertEqual(
            self._count(cm.output, "remote content (11 chars) overwritten"), 1
        )

    def test_metadata_only_change_does_not_warn_about_overwrite(self) -> None:
        self.sync_file.write_bytes(b"base")
        clip = FakeClipboard("base")
        s = self._make(clip)
        TestAutoClip._bump_mtime(self.sync_file)  # sync client touched mtime only
        clip.text = "local copy"
        with self.assertLogs(autoclip.logger, "DEBUG") as cm:
            TestAutoClip._poll(s)
        self.assertEqual(self._count(cm.output, "overwritten"), 0)
