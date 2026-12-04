from contextlib import redirect_stderr
from dataclasses import replace
import errno
import hashlib
import io
import logging
import os
import plistlib
import shutil
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import patch

from ops import archive_logs, backup_log_archive
from ops.archive_logs import ArchiveConfig, LogArchiver


class LogArchiverTest(unittest.TestCase):
    def setUp(self) -> None:
        self.temp_dir = tempfile.TemporaryDirectory()
        self.root = Path(self.temp_dir.name)
        self.source = self.root / "logs"
        self.archive = self.root / "archive"
        self.index = self.root / "ops/runtime/archive-index.json"
        self.source.mkdir()
        self.backup = self.root / "backups/llm-logs-encrypted/cliproxy/m5"
        self.backup.mkdir(parents=True)
        self.now = 1_800_000_000.0
        self.logger = logging.getLogger(f"archive-test-{id(self)}")
        self.logger.addHandler(logging.NullHandler())

    def tearDown(self) -> None:
        self.temp_dir.cleanup()

    def write_log(self, name: str, content: bytes, *, age_seconds: int) -> Path:
        path = self.source / name
        path.write_bytes(content)
        timestamp = self.now - age_seconds
        os.utime(path, (timestamp, timestamp))
        return path

    def archiver(self, *, prune: bool = True, min_age_seconds: int = 3_600,
                 backup: bool = True, **overrides) -> LogArchiver:
        config = ArchiveConfig(
            source_dir=self.source,
            archive_root=self.archive,
            mount_point=self.root,
            min_age_seconds=min_age_seconds,
            prune=prune,
            require_mounted_destination=False,
            index_path=self.index,
            backup_root=self.backup if backup else None,
            backup_mount=self.root if backup else None,
        )
        return LogArchiver(replace(config, **overrides), logger=self.logger, clock=lambda: self.now)

    def existing_archive(self) -> None:
        # The live Storage archive already has its root and manifest.
        self.archive.mkdir(exist_ok=True)
        (self.archive / "SHA256SUMS").touch()

    def back_up(self, *, digest: str | None = None, marker: bool = True, members: bool = True,
                invalid_cipher: bool = False, verify: bool = True) -> None:
        """Commit an encrypted backup part per day for every manifest record not yet backed up."""
        committed = set()
        for path in self.backup.glob("*.members"):
            committed.update(line.split("  ", 1)[1] for line in path.read_text().splitlines())
        days: dict[str, list[str]] = {}
        for line in (self.archive / "SHA256SUMS").read_text().splitlines():
            recorded, relative = line.split("  ", 1)
            if relative not in committed:
                day = "-".join(relative.split("/")[1:4])
                days.setdefault(day, []).append(f"{digest or recorded}  {relative}")
        for day, lines in days.items():
            if digest is None and marker and members and not invalid_cipher:
                age, keygen, zstd = (shutil.which(name) for name in ("age", "age-keygen", "zstd"))
                if not all((age, keygen, zstd)):
                    self.skipTest("age, age-keygen and zstd are required for restore-backed pruning")
                identity = self.root / "test-identity.agekey"
                if not identity.exists():
                    subprocess.run([keygen, "-o", str(identity)], check=True, capture_output=True)
                recipient = subprocess.run([keygen, "-y", str(identity)], check=True,
                                           capture_output=True, text=True).stdout.strip()
                config = backup_log_archive.Config(self.archive, self.backup, self.root, recipient, age, zstd)
                records = [tuple(line.split("  ", 1)) for line in lines]
                base = backup_log_archive.write_part(config, day, records)
                if verify:
                    backup_log_archive.verify_part(config, base, identity)
                continue
            number = 1 + len(list(self.backup.glob(f"{day}.part*.tar.zst.age")))
            base = self.backup / f"{day}.part{number:02d}"
            ciphertext = b"ciphertext"
            Path(f"{base}.tar.zst.age").write_bytes(ciphertext)
            if members:
                Path(f"{base}.members").write_text("\n".join(lines) + "\n")
            if marker:
                ciphertext_hash = hashlib.sha256(ciphertext).hexdigest()
                Path(f"{base}.sha256").write_text(f"{ciphertext_hash}  {base.name}.tar.zst.age\n")

    def test_corrupt_ciphertext_cannot_authorize_source_prune(self) -> None:
        source = self.write_log(
            "v1-responses-closed--2026-11-24T120000-12345678.log", b"keep exact bytes", age_seconds=7_200
        )
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.back_up()
        cipher, = self.backup.glob("*.tar.zst.age")
        ciphertext = bytearray(cipher.read_bytes())
        ciphertext[-1] ^= 1
        cipher.write_bytes(ciphertext)  # same size, wrong digest
        result = self.archiver().run()
        self.assertEqual(result.pruned, 0)
        self.assertEqual(result.failures, 1)
        self.assertEqual(source.read_bytes(), b"keep exact bytes")
        self.assertEqual(cipher.read_bytes(), ciphertext)

    def test_checksum_and_legacy_verification_cannot_authorize_prune(self) -> None:
        source = self.write_log(
            "unrestorable-closed--2026-11-24T120000-12345678.log", b"original bytes", age_seconds=7_200
        )
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.back_up(invalid_cipher=True)
        marker, = self.backup.glob("*.sha256")
        ciphertext_hash = marker.read_text().split()[0]
        marker.with_suffix(".verified").write_text(
            f'{{"members":1,"ciphertext_sha256":"{ciphertext_hash}"}}\n'
        )
        self.assertEqual(self.archiver().run().pruned, 0)
        self.assertEqual(source.read_bytes(), b"original bytes")

    def test_real_backup_retains_source_until_a_matching_identity_verifies_restore(self) -> None:
        source = self.write_log("restore-closed--2026-11-24T120000-12345678.log",
                                b"retain through verification", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.back_up(verify=False)
        marker, = self.backup.glob("*.sha256")
        base = marker.with_suffix("")
        identity = self.root / "test-identity.agekey"
        wrong = self.root / "wrong-identity.agekey"
        subprocess.run([shutil.which("age-keygen"), "-o", str(wrong)], check=True, capture_output=True)
        config = backup_log_archive.Config(self.archive, self.backup, self.root, "",
                                          shutil.which("age"), shutil.which("zstd"))
        with self.assertRaises(backup_log_archive.BackupError):
            backup_log_archive.verify_part(config, base, wrong)
        self.assertFalse(Path(f"{base}.verified.json").exists())
        self.assertEqual(self.archiver().run().pruned, 0)
        self.assertEqual(source.read_bytes(), b"retain through verification")

        receipt = backup_log_archive.verify_part(config, base, identity)
        self.assertEqual(list(receipt.members.values()), [hashlib.sha256(source.read_bytes()).hexdigest()])
        self.assertEqual(self.archiver().run().pruned, 1)

    def test_restore_receipt_rejects_rehashed_ciphertext_swapped_members_and_a_renamed_part(self) -> None:
        source = self.write_log("target-closed--2026-11-24T120000-12345678.log", b"keep it",
                                age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.back_up()
        marker, = self.backup.glob("*.sha256")
        base = marker.with_suffix("")
        files = [Path(f"{base}{suffix}") for suffix in (".tar.zst.age", ".members", ".sha256", ".verified.json")]
        cipher, members, _, receipt = files
        original = {file: file.read_bytes() for file in files}
        for fault in ("ciphertext with matching checksum", "swapped members", "renamed other-day receipt"):
            with self.subTest(fault=fault):
                if fault == "ciphertext with matching checksum":
                    cipher.write_bytes(b"damaged ciphertext")
                    marker.write_text(f"{hashlib.sha256(cipher.read_bytes()).hexdigest()}  {cipher.name}\n")
                elif fault == "swapped members":
                    members.write_text(original[members].decode().replace("target", "different"))
                else:
                    receipt.write_text(original[receipt].decode().replace(f'"part": "{base.name}"',
                                                                          '"part": "2026-11-23.part01"'))
                result = self.archiver().run()
                self.assertEqual((result.pruned, result.failures), (0, 1))
                self.assertEqual(source.read_bytes(), b"keep it")
                for file, contents in original.items():
                    file.write_bytes(contents)

    def test_stage_link_prevents_an_unneeded_ciphertext_check_on_each_run(self) -> None:
        source = self.write_log(
            "linked-closed--2026-11-24T120000-12345678.log", b"original bytes", age_seconds=7_200
        )
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.back_up()
        os.link(source, self.source / ".stage")
        with patch.object(archive_logs, "check_part", wraps=archive_logs.check_part) as check:
            self.assertEqual(self.archiver().run().pruned, 0)
            self.assertEqual(self.archiver().run().pruned, 0)
        check.assert_not_called()
        self.assertEqual(source.read_bytes(), b"original bytes")

    def test_damaged_part_does_not_block_an_independent_verified_prune(self) -> None:
        damaged = self.write_log("damaged-closed--2026-11-24T120000-12345678.log",
                                 b"keep me", age_seconds=7_200)
        healthy = self.write_log("healthy-closed--2026-11-24T120000-12345678.log",
                                 b"intact backup", age_seconds=7_200 + 86_400)
        self.assertEqual(self.archiver(prune=False).run().archived, 2)
        self.back_up()
        cipher = sorted(self.backup.glob("*.tar.zst.age"))[-1]
        cipher.write_bytes(b"changed ciphertext")
        result = self.archiver().run()
        self.assertEqual((result.pruned, result.failures), (1, 1))
        self.assertEqual(damaged.read_bytes(), b"keep me")
        self.assertFalse(healthy.exists())

    def test_archives_and_prunes_only_old_closed_logs(self) -> None:
        old_request = self.write_log(
            "v1-responses-old-closed--2026-11-24T120000-12345678.log", b"closed request\n", age_seconds=7_200
        )
        active_main = self.write_log("main.log", b"active\n", age_seconds=7_200)
        recent_request = self.write_log(
            "v1-responses-recent.log", b"recent\n", age_seconds=60
        )
        unrelated = self.write_log("notes.txt", b"not a log\n", age_seconds=7_200)
        self.existing_archive()

        waiting = self.archiver().run()
        self.assertEqual((waiting.archived, waiting.pruned, waiting.failures), (1, 0, 0))
        self.assertTrue(old_request.exists())
        self.back_up()
        result = self.archiver().run()

        self.assertEqual(result.pruned, 1)
        self.assertEqual(result.failures, 0)
        self.assertFalse(old_request.exists())
        self.assertTrue(active_main.exists())
        self.assertTrue(recent_request.exists())
        self.assertTrue(unrelated.exists())
        archived = list((self.archive / "requests").rglob("v1-responses-old-closed--2026-11-24T120000-12345678.log"))
        self.assertEqual(len(archived), 1)
        self.assertEqual(archived[0].read_bytes(), b"closed request\n")
        manifest = (self.archive / "SHA256SUMS").read_text(encoding="utf-8")
        self.assertIn("requests/", manifest)
        self.assertIn("v1-responses-old-closed--2026-11-24T120000-12345678.log", manifest)

    def test_prune_keeps_open_legacy_and_incomplete_captures(self) -> None:
        legacy = self.write_log("v1-responses-legacy.log", b"first\n", age_seconds=7_200)
        incomplete = self.write_log(
            "incomplete-v1-responses-capture--2026-11-24T120000-12345678.log",
            b"incomplete\n", age_seconds=7_200,
        )
        with legacy.open("ab") as writer:
            self.assertEqual(self.archiver(prune=False).run().archived, 2)
            self.back_up()
            result = self.archiver(prune=True).run()
            writer.write(b"later bytes\n")
        self.assertEqual((result.pruned, result.failures), (0, 0))
        self.assertEqual(legacy.read_bytes(), b"first\nlater bytes\n")
        self.assertEqual(incomplete.read_bytes(), b"incomplete\n")

    def test_prune_preserves_a_closed_log_still_linked_to_a_stage(self) -> None:
        source = self.write_log(
            "v1-responses-closed--2026-11-24T120000-12345678.log",
            b"ready\n", age_seconds=7_200,
        )
        stage = self.source / ".request-log-fixture.tmp"
        os.link(source, stage)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.back_up()
        self.assertEqual(self.archiver(prune=True).run().pruned, 0)
        self.assertEqual(source.read_bytes(), stage.read_bytes())

    def test_prune_still_retires_verified_rotated_server_logs(self) -> None:
        source = self.write_log(
            "main-2026-11-24T12-00-00.000.log", b"rotation\n", age_seconds=7_200
        )
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.back_up()
        self.assertEqual(self.archiver(prune=True).run().pruned, 1)
        self.assertFalse(source.exists())

    def test_existing_verified_archive_allows_later_prune(self) -> None:
        source = self.write_log(
            "v1-responses-existing-closed--2026-11-24T120000-12345678.log", b"same bytes\n", age_seconds=7_200
        )

        first = self.archiver(prune=False).run()
        self.back_up()
        second = self.archiver(prune=True).run()

        self.assertEqual(first.archived, 1)
        self.assertEqual(first.pruned, 0)
        self.assertEqual(second.already_archived, 1)
        self.assertEqual(second.pruned, 1)
        self.assertFalse(source.exists())
        manifest_lines = (self.archive / "SHA256SUMS").read_text(
            encoding="utf-8"
        ).splitlines()
        self.assertEqual(len(manifest_lines), 1)

    def test_name_collision_preserves_both_versions_before_prune(self) -> None:
        source = self.write_log(
            "v1-responses-collision-closed--2026-11-24T120000-12345678.log", b"first version\n", age_seconds=7_200
        )
        self.archiver(prune=False).run()
        self.back_up()
        source.write_bytes(b"second version\n")
        timestamp = self.now - 7_200
        os.utime(source, (timestamp, timestamp))

        # The second version's copy is not in any backup part yet.
        waiting = self.archiver(prune=True).run()
        self.assertEqual((waiting.archived, waiting.pruned), (1, 0))
        self.assertTrue(source.exists())
        self.back_up()
        result = self.archiver(prune=True).run()

        self.assertEqual(result.pruned, 1)
        self.assertFalse(source.exists())
        versions = list((self.archive / "requests").rglob("*collision*"))
        self.assertEqual(len(versions), 2)
        self.assertEqual(
            {path.read_bytes() for path in versions},
            {b"first version\n", b"second version\n"},
        )
        manifest_lines = (self.archive / "SHA256SUMS").read_text(
            encoding="utf-8"
        ).splitlines()
        self.assertEqual(len(manifest_lines), 2)

    def test_prune_rearchives_a_damaged_copy_before_deleting_the_source(self) -> None:
        source = self.write_log("indexed-closed--2026-11-24T120000-12345678.log", b"original bytes\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.assertTrue(self.index.exists())
        self.back_up()
        (copy,) = (self.archive / "requests").rglob("indexed-closed--2026-11-24T120000-12345678.log")
        copy.write_bytes(b"damaged copy!!\n")

        result = self.archiver(prune=True).run()

        # The fresh copy is a new archive path that no backup part holds yet.
        self.assertEqual((result.archived, result.pruned, result.failures), (1, 0, 0))
        self.assertTrue(source.exists())
        kept = {path.read_bytes() for path in (self.archive / "requests").rglob("indexed-closed--2026-11-24T120000-12345678.log*")}
        self.assertIn(b"original bytes\n", kept)
        self.back_up()
        self.assertEqual(self.archiver(prune=True).run().pruned, 1)
        self.assertFalse(source.exists())

    def test_prune_refuses_a_volume_without_the_existing_archive(self) -> None:
        source = self.write_log("stand-in.log", b"closed\n", age_seconds=7_200)

        empty = self.archiver().run()
        self.archive.mkdir()
        no_manifest = self.archiver().run()

        for result in (empty, no_manifest):
            self.assertEqual((result.archived, result.pruned, result.failures), (0, 0, 1))
        self.assertTrue(source.exists())
        self.assertEqual(list(self.archive.iterdir()), [])

    def test_prune_waits_until_the_exact_copy_is_in_a_committed_backup_part(self) -> None:
        self.existing_archive()
        source = self.write_log("pending-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        self.write_log("other-closed--2026-11-24T120000-12345678.log", b"other\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 2)
        relative = next(line.split("  ", 1)[1] for line in (self.archive / "SHA256SUMS").read_text().splitlines()
                        if line.endswith("/pending-closed--2026-11-24T120000-12345678.log"))
        day = "-".join(relative.split("/")[1:4])
        cases = (
            ("no part", lambda: None),
            ("part without this file", lambda: (self.backup / f"{day}.part01.members").write_text(
                f"{'1' * 64}  {relative.replace('pending', 'other')}\n")),
            ("wrong digest", lambda: self.back_up(digest="2" * 64)),
            ("no commit marker", lambda: self.back_up(marker=False)),
            ("no members file", lambda: self.back_up(members=False)),
        )
        for label, prepare in cases:
            with self.subTest(case=label):
                for path in self.backup.iterdir():
                    path.unlink()
                prepare()
                if label == "part without this file":
                    Path(f"{self.backup / day}.part01.tar.zst.age").write_bytes(b"ciphertext")
                    Path(f"{self.backup / day}.part01.sha256").write_text("x\n")

                result = self.archiver().run()

                self.assertEqual((result.pruned, result.failures), (0, 0))
                self.assertTrue(source.exists())
        for path in self.backup.iterdir():
            path.unlink()
        self.back_up()

        self.assertEqual(self.archiver().run().pruned, 2)
        self.assertFalse(source.exists())

    def test_prune_keeps_every_copy_when_the_backup_cannot_be_read(self) -> None:
        self.existing_archive()
        source = self.write_log("guarded-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        self.archiver(prune=False).run()
        self.back_up()
        members = next(self.backup.glob("*.members"))
        good = members.read_text()
        cases = (
            ("not configured", {"backup": False}, lambda: None),
            ("malformed members", {}, lambda: members.write_text("no separator\n")),
            ("backup root missing", {}, lambda: self.backup.rename(self.root / "unplugged")),
        )
        for label, options, prepare in cases:
            with self.subTest(case=label):
                prepare()

                result = self.archiver(**options).run()

                self.assertEqual((result.pruned, result.failures), (0, 1))
                self.assertTrue(source.exists())
                members.write_text(good) if members.exists() else None

    def test_logs_waiting_for_a_backup_are_not_rehashed(self) -> None:
        self.existing_archive()
        self.write_log("waiting.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver().run().archived, 1)

        with patch.object(LogArchiver, "_sha256", wraps=LogArchiver._sha256) as sha256:
            result = self.archiver().run()

        sha256.assert_not_called()
        self.assertEqual((result.skipped_by_index, result.pruned, result.failures), (1, 0, 0))

    def test_prune_flushes_the_archive_to_disk_before_deleting(self) -> None:
        self.existing_archive()
        first = self.write_log("first-closed--2026-11-24T120000-12345678.log", b"one\n", age_seconds=7_200)
        second = self.write_log("second-closed--2026-11-24T120000-12345678.log", b"two\n", age_seconds=7_200)
        self.archiver(prune=False).run()
        self.back_up()
        flushed = []

        def flush(path: Path, *, strict: bool = False) -> None:
            self.assertTrue(strict)
            self.assertTrue(first.exists() and second.exists())
            flushed.append(path)

        with patch.object(archive_logs, "fsync_path", side_effect=flush):
            result = self.archiver().run()

        self.assertEqual((result.pruned, result.failures), (2, 0))
        copies = sorted((self.archive / "requests").rglob("*.log"))
        day = copies[0].parent
        parts = sorted(self.backup.glob("*.part*"))
        self.assertEqual(len(parts), 4)  # ciphertext, .members, .sha256 marker and restore receipt
        for path in (*copies, day, day.parent, day.parent.parent, self.archive / "requests",
                     self.archive, self.archive / "SHA256SUMS", *parts, self.backup):
            self.assertIn(path, flushed)
        # Each root is flushed again after the entries it holds, not only by
        # the check before hashing.
        last = {path: index for index, path in enumerate(flushed)}
        self.assertGreater(last[self.archive], max(last[path] for path in copies))
        self.assertGreater(last[self.backup], max(last[path] for path in parts))

        kept = self.write_log("kept-closed--2026-11-24T120000-12345678.log", b"three\n", age_seconds=7_200)
        self.archiver(prune=False).run()
        self.back_up()

        # Only the Storage copy fails, so the check before hashing passes.
        def fail_on_the_copy(path: Path, *, strict: bool = False) -> None:
            if path.name == "kept-closed--2026-11-24T120000-12345678.log":
                raise OSError("device gone")

        with patch.object(archive_logs, "fsync_path", side_effect=fail_on_the_copy):
            result = self.archiver().run()

        self.assertEqual((result.pruned, result.failures), (0, 1))
        self.assertTrue(kept.exists())

    def test_prune_keeps_the_source_when_its_part_cannot_be_flushed(self) -> None:
        self.existing_archive()
        sources = [self.write_log("today-closed--2026-11-24T120000-12345678.log", b"one\n", age_seconds=7_200),
                   self.write_log("yesterday-closed--2026-11-24T120000-12345678.log", b"two\n", age_seconds=7_200 + 86_400)]
        self.archiver(prune=False).run()
        self.back_up()
        parts = sorted(self.backup.glob("*.tar.zst.age"))
        self.assertEqual(len(parts), 2)
        def fail_on_one_part(path: Path, *, strict: bool = False) -> None:
            if path == parts[-1]:
                raise OSError("card error")

        with patch.object(archive_logs, "fsync_path", side_effect=fail_on_one_part):
            result = self.archiver().run()

        self.assertEqual((result.pruned, result.failures), (1, 1))
        self.assertTrue(sources[0].exists())
        self.assertFalse(sources[1].exists())

    def test_prune_uses_f_fullfsync_and_keeps_the_copy_when_it_fails(self) -> None:
        self.existing_archive()
        source = self.write_log("synced-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        self.archiver(prune=False).run()
        self.back_up()
        opened: dict[int, Path] = {}
        real_open = os.open

        def record_open(path, flags, *args, **kwargs):
            fd = real_open(path, flags, *args, **kwargs)
            opened[fd] = Path(path)
            return fd

        full = 0x33
        (copy,) = (self.archive / "requests").rglob("synced-closed--2026-11-24T120000-12345678.log")
        for label, failing in (("failing", True), ("working", False)):
            with self.subTest(case=label):
                calls = []

                # Only the Storage copy refuses, so the check before hashing
                # passes and the flush before removal is the one that fails.
                def fake_fcntl(fd, command, *args):
                    if command == full:
                        calls.append(opened.get(fd))
                        if failing and opened.get(fd) == copy:
                            raise OSError(25, "not supported by this bridge")
                        return 0
                    raise AssertionError(f"unexpected fcntl command {command}")

                with (patch.object(backup_log_archive.fcntl, "F_FULLFSYNC", full, create=True),
                      patch.object(backup_log_archive.fcntl, "fcntl", side_effect=fake_fcntl),
                      patch.object(backup_log_archive.os, "open", side_effect=record_open)):
                    result = self.archiver().run()

                self.assertIn(copy, calls)
                if failing:
                    self.assertEqual((result.pruned, result.failures), (0, 1))
                    self.assertTrue(source.exists())
                else:
                    self.assertEqual((result.pruned, result.failures), (1, 0))
                    self.assertFalse(source.exists())
                    for path in (copy, copy.parent, self.archive / "SHA256SUMS",
                                 *self.backup.glob("*.part*"), self.backup):
                        self.assertIn(path, calls)

    def test_a_disk_refusing_f_fullfsync_keeps_waiting_logs_on_the_index(self) -> None:
        self.existing_archive()
        source = self.write_log("unflushable-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        self.archiver(prune=False).run()
        self.back_up()

        for label, refusing in (("Storage", self.archive), ("Innie", self.backup)):
            with self.subTest(disk=label):
                def refuse(path: Path, *, strict: bool = False, refusing: Path = refusing) -> None:
                    if path == refusing:
                        raise OSError("F_FULLFSYNC refused")

                with (patch.object(archive_logs, "fsync_path", side_effect=refuse),
                      patch.object(LogArchiver, "_sha256", wraps=LogArchiver._sha256) as sha256):
                    results = [self.archiver().run() for _ in range(2)]

                sha256.assert_not_called()
                for result in results:
                    self.assertEqual((result.skipped_by_index, result.pruned, result.failures), (1, 0, 1))
                self.assertTrue(source.exists())

    def test_prune_keeps_the_copy_when_its_backup_part_goes_before_removal(self) -> None:
        self.existing_archive()
        source = self.write_log("vanishing-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        self.archiver(prune=False).run()
        self.back_up()
        (cipher,) = self.backup.glob("*.tar.zst.age")
        real = LogArchiver._flush_archive

        def flush_then_lose_the_part(archiver, destinations):
            real(archiver, destinations)
            cipher.unlink()

        with patch.object(LogArchiver, "_flush_archive", autospec=True, side_effect=flush_then_lose_the_part):
            result = self.archiver().run()

        self.assertEqual((result.pruned, result.failures), (0, 1))
        self.assertTrue(source.exists())

    def test_a_source_that_changes_before_removal_is_kept(self) -> None:
        self.existing_archive()
        source = self.write_log("growing-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        self.archiver(prune=False).run()
        self.back_up()
        real = LogArchiver._flush_archive

        def append_then_flush(archiver, destinations):
            with source.open("ab") as stream:
                stream.write(b"late write\n")
            real(archiver, destinations)

        with patch.object(LogArchiver, "_flush_archive", autospec=True, side_effect=append_then_flush):
            result = self.archiver().run()

        self.assertEqual((result.pruned, result.failures), (0, 1))
        self.assertEqual(source.read_bytes(), b"closed\nlate write\n")

    def test_prune_keeps_every_copy_unless_the_backup_is_on_its_mounted_volume(self) -> None:
        self.existing_archive()
        source = self.write_log("mounted-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        self.archiver(prune=False).run()
        self.back_up()
        innie = self.root / "backups"
        elsewhere = self.root / "elsewhere"
        mounted = {Path(os.path.realpath(self.root))}

        def archiver() -> LogArchiver:
            return self.archiver(require_mounted_destination=True, backup_mount=innie)

        with patch.object(type(self.root), "is_mount", lambda path: Path(os.path.realpath(path)) in mounted):
            unmounted = archiver().run()
            mounted.add(Path(os.path.realpath(innie)))
            self.backup.rename(elsewhere)
            self.backup.symlink_to(elsewhere, target_is_directory=True)
            off_the_volume = archiver().run()
            self.backup.unlink()
            elsewhere.rename(self.backup)
            control = archiver().run()

        for result in (unmounted, off_the_volume):
            self.assertEqual((result.pruned, result.failures), (0, 1))
        self.assertEqual((control.pruned, control.failures), (1, 0))
        self.assertFalse(source.exists())

    def test_prune_reads_every_committed_day(self) -> None:
        self.existing_archive()
        sources = [self.write_log("today-closed--2026-11-24T120000-12345678.log", b"one\n", age_seconds=7_200),
                   self.write_log("yesterday-closed--2026-11-24T120000-12345678.log", b"two\n", age_seconds=7_200 + 86_400)]
        self.archiver(prune=False).run()
        self.back_up()
        self.assertEqual(len(list(self.backup.glob("*.sha256"))), 2)

        self.assertEqual(self.archiver().run().pruned, 2)
        self.assertFalse(any(source.exists() for source in sources))

    def test_archive_directory_outside_the_archive_root_is_refused(self) -> None:
        self.existing_archive()
        elsewhere = self.root / "elsewhere"
        elsewhere.mkdir()
        (self.archive / "requests").symlink_to(elsewhere, target_is_directory=True)
        source = self.write_log("redirected.log", b"closed\n", age_seconds=7_200)

        result = self.archiver().run()

        self.assertEqual((result.archived, result.pruned, result.failures), (0, 0, 1))
        self.assertTrue(source.exists())
        self.assertEqual(list(elsewhere.iterdir()), [])

    def test_index_hit_does_not_hash_or_load_full_manifest(self) -> None:
        source = self.write_log("existing.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        inode = self.index.stat().st_ino
        self.assertEqual(self.index.stat().st_mode & 0o777, 0o600)

        job = self.archiver(prune=False)
        with (patch.object(LogArchiver, "_sha256", wraps=LogArchiver._sha256) as sha256,
              patch.object(Path, "read_text", autospec=True, side_effect=Path.read_text) as read_text,
              patch.object(job, "_load_manifest", wraps=job._load_manifest) as load_manifest,
              self.assertLogs(self.logger, level="INFO") as logs):
            result = job.run()

        sha256.assert_not_called()
        self.assertEqual([call.args[0] for call in read_text.call_args_list], [self.index])
        load_manifest.assert_not_called()
        self.assertEqual((result.skipped_by_index, result.failures), (1, 0))
        self.assertIn("skipped_by_index=1", logs.output[-1])
        self.assertEqual(self.index.stat().st_ino, inode)
        self.assertTrue(source.exists())

    def test_changed_fingerprint_is_verified_and_updates_index(self) -> None:
        source = self.write_log("changed.log", b"before\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.write_log(source.name, b"after!\n", age_seconds=7_201)

        with patch.object(LogArchiver, "_sha256", wraps=LogArchiver._sha256) as sha256:
            result = self.archiver(prune=False).run()

        self.assertIn(source, [call.args[0] for call in sha256.call_args_list])
        self.assertEqual((result.archived, result.skipped_by_index, result.failures), (1, 0, 0))
        self.assertEqual(self.archiver(prune=False).run().skipped_by_index, 1)

    def test_same_size_source_rewrite_with_restored_mtime_is_archived(self) -> None:
        source = self.write_log("rewrite.log", b"before\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        original = source.stat()
        source.write_bytes(b"after!\n")
        os.utime(source, ns=(original.st_atime_ns, original.st_mtime_ns))
        self.assertNotEqual(source.stat().st_ctime_ns, original.st_ctime_ns)

        result = self.archiver(prune=False).run()

        self.assertEqual((result.archived, result.skipped_by_index, result.failures), (1, 0, 0))
        updated = next((self.archive / "requests").rglob(f"{source.name}.sha256-*"))
        self.assertEqual(updated.read_bytes(), source.read_bytes())

    def test_same_size_archive_changes_are_reverified(self) -> None:
        for change in ("replacement", "rewrite"):
            with self.subTest(change=change):
                source = self.write_log(f"{change}.log", b"before\n", age_seconds=7_200)
                self.assertEqual(self.archiver(prune=False).run().archived, 1)
                destination = next((self.archive / "requests").rglob(source.name))
                original = destination.stat()
                updated = destination.with_name("replacement") if change == "replacement" else destination
                updated.write_bytes(b"after!\n")
                os.utime(updated, ns=(original.st_atime_ns, original.st_mtime_ns))
                if updated != destination:
                    updated.replace(destination)

                result = self.archiver(prune=False).run()

                self.assertEqual((result.archived, result.failures), (1, 0))
                repaired = next(destination.parent.glob(f"{source.name}.sha256-*"))
                self.assertEqual(repaired.read_bytes(), source.read_bytes())
                self.assertEqual(destination.read_bytes(), b"after!\n")

    def test_index_survives_device_number_changes(self) -> None:
        self.write_log("existing.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        stat = Path.stat
        fstat = os.fstat

        def remap(metadata):
            mode, inode, device, *rest = metadata
            times = {name: getattr(metadata, name) for name in ("st_atime_ns", "st_mtime_ns", "st_ctime_ns")}
            return os.stat_result((mode, inode, device + 1, *rest), times)

        def observe(path, *args, **kwargs):
            return remap(stat(path, *args, **kwargs))

        with (patch.object(Path, "stat", autospec=True, side_effect=observe),
              patch.object(archive_logs.os, "fstat", side_effect=lambda fd: remap(fstat(fd))),
              patch.object(LogArchiver, "_sha256", wraps=LogArchiver._sha256) as sha256):
            result = self.archiver(prune=False).run()

        sha256.assert_not_called()
        self.assertEqual((result.skipped_by_index, result.failures), (1, 0))

    def test_missing_or_short_archive_copy_is_rearchived(self) -> None:
        source = self.write_log("repair.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        destination = next((self.archive / "requests").rglob(source.name))
        destination.unlink()

        result = self.archiver(prune=False).run()
        self.assertEqual((result.archived, result.skipped_by_index, result.failures), (1, 0, 0))
        self.assertEqual(destination.read_bytes(), source.read_bytes())

        destination.write_bytes(b"short")
        result = self.archiver(prune=False).run()
        self.assertEqual((result.archived, result.skipped_by_index, result.failures), (1, 0, 0))
        repaired = next(destination.parent.glob(f"{source.name}.sha256-*"))
        self.assertEqual(repaired.read_bytes(), source.read_bytes())
        self.assertEqual(self.archiver(prune=False).run().skipped_by_index, 1)

    def test_corrupt_index_is_rebuilt_and_manifest_is_read_once(self) -> None:
        for name in ("one.log", "two.log"):
            self.write_log(name, b"closed\n", age_seconds=7_200)
        with self.assertLogs(self.logger, level="WARNING") as logs:
            self.assertEqual(self.archiver(prune=False).run().archived, 2)
        self.assertIn("archive-index.json", logs.output[0])
        self.index.write_text("{broken", encoding="utf-8")

        job = self.archiver(prune=False)
        with (self.assertLogs(self.logger, level="WARNING") as logs,
              patch.object(job, "_load_manifest", wraps=job._load_manifest) as load_manifest):
            result = job.run()

        self.assertIn("archive-index.json", logs.output[0])
        manifest = self.archive / "SHA256SUMS"
        load_manifest.assert_called_once()
        self.assertEqual((result.already_archived, result.skipped_by_index, result.failures), (2, 0, 0))
        self.assertEqual(len(manifest.read_text(encoding="utf-8").splitlines()), 2)
        self.assertEqual(self.archiver(prune=False).run().skipped_by_index, 2)

    def test_missing_replaced_or_shortened_manifest_rebuilds_records(self) -> None:
        self.write_log("record.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        manifest = self.archive / "SHA256SUMS"
        record = manifest.read_bytes()
        for change in ("missing", "replaced", "shortened"):
            with self.subTest(change=change):
                if change == "missing":
                    manifest.unlink()
                elif change == "replaced":
                    replacement = manifest.with_name("replacement")
                    replacement.write_bytes(b"x" * (len(record) - 1) + b"\n")
                    replacement.replace(manifest)
                else:
                    manifest.write_bytes(b"")

                result = self.archiver(prune=False).run()

                self.assertEqual((result.already_archived, result.skipped_by_index, result.failures), (1, 0, 0))
                self.assertTrue(manifest.read_bytes().endswith(record))
                self.assertEqual(self.archiver(prune=False).run().skipped_by_index, 1)

    def test_unterminated_manifest_record_is_separated_from_next_record(self) -> None:
        self.write_log("a.log", b"first\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        manifest = self.archive / "SHA256SUMS"
        first = manifest.read_bytes().removesuffix(b"\n")
        manifest.write_bytes(first)
        self.write_log("b.log", b"second\n", age_seconds=7_200)

        with self.assertLogs(self.logger, level="ERROR") as logs:
            result = self.archiver(prune=False).run()

        self.assertEqual((result.archived, result.failures), (1, 1))
        self.assertIn("unterminated", "\n".join(logs.output))
        records = manifest.read_bytes().splitlines()
        self.assertEqual(len(records), 2)
        self.assertEqual(records[0], first)
        self.assertTrue(records[1].endswith(b"/b.log"))
        self.assertTrue(manifest.read_bytes().endswith(b"\n"))
        self.assertEqual(self.archiver(prune=False).run().skipped_by_index, 2)

    def test_grown_manifest_allows_an_index_hit(self) -> None:
        self.write_log("existing.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        with (self.archive / "SHA256SUMS").open("ab") as manifest:
            manifest.write(b"fixture append\n")
        with patch.object(LogArchiver, "_sha256", wraps=LogArchiver._sha256) as sha256:
            result = self.archiver(prune=False).run()

        sha256.assert_not_called()
        self.assertEqual((result.skipped_by_index, result.failures), (1, 0))

    def test_malformed_tail_blocks_index_and_appends_until_repaired(self) -> None:
        self.write_log("existing.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        manifest = self.archive / "SHA256SUMS"
        original = manifest.read_bytes()
        malformed = original + b"a" * 63 + b"  requests/partial.log"
        manifest.write_bytes(malformed)
        source = self.write_log("new-closed--2026-11-24T120000-12345678.log", b"new log\n", age_seconds=7_200)

        for _ in range(2):
            with self.assertLogs(self.logger, level="ERROR") as logs:
                result = self.archiver(prune=False).run()
            self.assertEqual((result.skipped_by_index, result.failures), (0, 1))
            self.assertIn("malformed unterminated final record", "\n".join(logs.output))
            self.assertEqual(manifest.read_bytes(), malformed)
            self.assertTrue(source.exists())
            self.assertFalse(list((self.archive / "requests").rglob(source.name)))

        manifest.write_bytes(original)
        result = self.archiver(prune=False).run()
        self.assertEqual((result.archived, result.skipped_by_index, result.failures), (1, 1, 0))
        self.assertTrue(manifest.read_bytes().endswith(b"/new-closed--2026-11-24T120000-12345678.log\n"))

    def test_parseable_truncated_name_tail_requires_a_matching_archive_copy(self) -> None:
        source = self.write_log("almost-complete-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        manifest = self.archive / "SHA256SUMS"
        original = manifest.read_bytes()
        self.assertTrue(original.endswith(b"/almost-complete-closed--2026-11-24T120000-12345678.log\n"))
        truncated = original[:-2]
        manifest.write_bytes(truncated)
        copy = next((self.archive / "requests").rglob(source.name))

        for wrong_copy_exists in (False, True):
            with self.subTest(wrong_copy_exists=wrong_copy_exists):
                if wrong_copy_exists:
                    copy.with_suffix(".lo").write_bytes(b"wrong!\n")

                with self.assertLogs(self.logger, level="ERROR") as logs:
                    result = self.archiver(prune=False).run()

                self.assertEqual((result.skipped_by_index, result.failures), (0, 1))
                self.assertIn("malformed unterminated final record", "\n".join(logs.output))
                self.assertEqual(manifest.read_bytes(), truncated)
                self.assertTrue(source.exists())

    def test_symlink_manifest_keeps_its_source_target_untouched(self) -> None:
        source = self.write_log("keep-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        self.archive.mkdir()
        manifest = self.archive / "SHA256SUMS"
        manifest.symlink_to(source)

        result = self.archiver().run()

        self.assertEqual((result.pruned, result.failures), (0, 1))
        self.assertTrue(manifest.is_symlink())
        self.assertEqual(source.read_bytes(), b"closed\n")

    def test_manifest_symlink_created_after_initial_check_is_refused(self) -> None:
        source = self.write_log("keep-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        manifest = self.archive / "SHA256SUMS"
        open_file = os.open

        def install_symlink(path, flags, *args, **kwargs):
            if path == manifest and flags & os.O_RDWR:
                manifest.symlink_to(source)
            return open_file(path, flags, *args, **kwargs)

        # Only an archive-only run creates the manifest; prune requires an existing one.
        with patch.object(archive_logs.os, "open", side_effect=install_symlink):
            result = self.archiver(prune=False).run()

        self.assertEqual((result.archived, result.failures), (0, 1))
        self.assertTrue(manifest.is_symlink())
        self.assertEqual(source.read_bytes(), b"closed\n")

    def test_prune_keeps_the_source_when_the_manifest_is_swapped_mid_run(self) -> None:
        for swap in ("symlink", "hard link"):
            with self.subTest(swap=swap):
                for path in self.backup.iterdir():
                    path.unlink()
                shutil.rmtree(self.archive, ignore_errors=True)
                self.index.unlink(missing_ok=True)
                self.existing_archive()
                source = self.write_log("swapped-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
                self.archiver(prune=False).run()
                self.back_up()
                manifest = self.archive / "SHA256SUMS"
                open_file = os.open

                def install(path, flags, *args, **kwargs):
                    if path == manifest and flags & os.O_RDWR and not manifest.is_symlink() \
                            and manifest.stat().st_nlink == 1:
                        manifest.unlink()
                        (manifest.symlink_to(source) if swap == "symlink" else os.link(source, manifest))
                    return open_file(path, flags, *args, **kwargs)

                with patch.object(archive_logs.os, "open", side_effect=install):
                    result = self.archiver().run()

                # The same run would have pruned this file had the manifest stayed put.
                self.assertEqual(result.pruned, 0)
                self.assertGreaterEqual(result.failures, 1)
                self.assertEqual(source.read_bytes(), b"closed\n")

    def test_manifest_hard_link_created_before_append_is_refused(self) -> None:
        source = self.write_log("keep-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200)
        manifest = self.archive / "SHA256SUMS"
        open_file = os.open

        def install_link(path, flags, *args, **kwargs):
            if path == manifest and flags & os.O_RDWR:
                os.link(source, manifest)
            return open_file(path, flags, *args, **kwargs)

        with (patch.object(archive_logs.os, "open", side_effect=install_link),
              self.assertLogs(self.logger, level="ERROR") as logs):
            result = self.archiver(prune=False).run()

        self.assertEqual((result.archived, result.failures), (0, 1))
        self.assertIn("exactly one link", "\n".join(logs.output))
        self.assertEqual(manifest.read_bytes(), b"closed\n")
        self.assertEqual(source.read_bytes(), b"closed\n")

    def test_failed_source_listing_keeps_existing_index(self) -> None:
        self.write_log("retained.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        hidden = self.source.rename(self.root / "temporarily-unavailable")
        try:
            result = self.archiver(prune=False).run()
        finally:
            hidden.rename(self.source)

        self.assertEqual(result.failures, 1)
        self.assertEqual(self.archiver(prune=False).run().skipped_by_index, 1)

    def test_raised_minimum_age_keeps_index_for_present_logs(self) -> None:
        self.write_log("retained.log", b"closed\n", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 1)

        result = self.archiver(prune=False, min_age_seconds=10_000).run()

        self.assertEqual((result.archived, result.skipped_by_index, result.failures), (0, 0, 0))
        self.assertEqual(self.archiver(prune=False).run().skipped_by_index, 1)

    def test_concurrent_publication_does_not_overwrite_existing_copy(self) -> None:
        source = self.write_log("race.log", b"mine\n", age_seconds=7_200)
        link = os.link

        def publish(temporary, destination):
            if destination.name == source.name:
                destination.write_bytes(b"theirs\n")
            link(temporary, destination)

        with patch.object(archive_logs.os, "link", side_effect=publish):
            result = self.archiver(prune=False).run()

        self.assertEqual((result.archived, result.failures), (1, 0))
        destination = next((self.archive / "requests").rglob(source.name))
        self.assertEqual(destination.read_bytes(), b"theirs\n")
        collision = next(destination.parent.glob(f"{source.name}.sha256-*"))
        self.assertEqual(collision.read_bytes(), source.read_bytes())

    def test_cli_pruning_requires_explicit_opt_in(self) -> None:
        env = {
            "CLIPROXY_ROOT": str(self.root),
            "CLIPROXY_LOG_ARCHIVE_ROOT": str(self.archive),
            "CLIPROXY_LOG_ARCHIVE_MOUNT": str(self.root),
            "CLIPROXY_LOG_BACKUP_ROOT": str(self.backup),
            "CLIPROXY_LOG_BACKUP_MOUNT": str(self.root),
        }
        # The last --prune run follows a committed backup part; the one before has none.
        for flags, prune in (((), False), (("--archive-only",), False), (("--prune",), False),
                             (("--prune",), True)):
            with self.subTest(flags=flags, prune=prune):
                if prune:
                    self.back_up()
                source = self.write_log("keep-closed--2026-11-24T120000-12345678.log", b"closed\n", age_seconds=7_200).resolve()
                timestamp = time.time() - 7_200
                os.utime(source, (timestamp, timestamp))
                with (patch.dict(os.environ, env, clear=True),
                      patch.object(sys, "argv", ["archive_logs.py", *flags]),
                      patch.object(Path, "is_mount", return_value=True),
                      patch.object(archive_logs, "build_logger", return_value=self.logger),
                      patch.object(Path, "unlink", autospec=True, side_effect=Path.unlink) as unlink,
                      self.assertLogs(self.logger, level="INFO") as logs):
                    self.assertEqual(archive_logs.main(), 0)
                self.assertEqual(source in [call.args[0] for call in unlink.call_args_list], prune)
                self.assertEqual(source.exists(), not prune)
                self.assertIn(f"pruned={int(prune)}", logs.output[-1])

    def test_cli_rejects_both_archive_modes(self) -> None:
        argv = ["archive_logs.py", "--archive-only", "--prune"]
        with (patch.object(sys, "argv", argv), redirect_stderr(io.StringIO()) as stderr,
              self.assertRaises(SystemExit) as exit_):
            archive_logs.main()

        self.assertEqual(exit_.exception.code, 2)
        self.assertIn("not allowed with argument --archive-only", stderr.getvalue())

    def test_scheduled_prune_bounds_each_pass_and_rotates_past_a_damaged_part(self) -> None:
        self.now = time.time()
        damaged = self.write_log("damaged-closed--2026-11-24T120000-12345678.log",
                                 b"old part", age_seconds=7_200 + 86_400)
        healthy = self.write_log("healthy-closed--2026-11-24T120000-12345678.log",
                                 b"newer part", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 2)
        self.back_up()
        sorted(self.backup.glob("*.tar.zst.age"))[0].write_bytes(b"invalid ciphertext")
        env = {"CLIPROXY_ROOT": str(self.root), "CLIPROXY_LOG_ARCHIVE_ROOT": str(self.archive),
               "CLIPROXY_LOG_ARCHIVE_MOUNT": str(self.root), "CLIPROXY_LOG_BACKUP_ROOT": str(self.backup),
               "CLIPROXY_LOG_BACKUP_MOUNT": str(self.root)}
        with (patch.dict(os.environ, env, clear=True),
              patch.object(sys, "argv", ["archive_logs.py", "--prune"]),
              patch.object(Path, "is_mount", return_value=True),
              patch.object(archive_logs, "build_logger", return_value=self.logger),
              patch.object(archive_logs, "report_storage_capacity", return_value=None),
              patch.object(archive_logs, "check_part", wraps=archive_logs.check_part) as verify):
            self.assertEqual(archive_logs.main(), 1)
            self.assertTrue(healthy.exists())
            self.assertEqual(verify.call_count, 1)
            self.assertEqual(archive_logs.main(), 0)
            self.assertEqual(verify.call_count, 2)
        self.assertEqual(damaged.read_bytes(), b"old part")
        self.assertFalse(healthy.exists())

    def test_scheduled_prune_hashes_only_the_selected_indexed_part(self) -> None:
        sources = [
            self.write_log(f"log{index}-closed--2026-11-24T120000-12345678.log",
                           f"sample log {index}".encode(), age_seconds=7_200 + 86_400 * index)
            for index in range(4)
        ]
        self.assertEqual(self.archiver(prune=False).run().archived, 4)
        self.back_up()
        cursor = self.index.parent / "archive-prune-cursor.json"
        parts = sorted(path.with_suffix("") for path in self.backup.glob("*.sha256"))

        for source, part in zip(reversed(sources), parts, strict=True):
            with self.subTest(part=part.name):
                job = self.archiver(prune_cursor=cursor)
                destination = job._destination_for(source)
                with (patch.object(LogArchiver, "_sha256", wraps=LogArchiver._sha256) as sha256,
                      patch.object(archive_logs, "check_part", wraps=archive_logs.check_part) as check):
                    result = job.run()

                check.assert_called_once_with(part)
                self.assertEqual([call.args[0] for call in sha256.call_args_list], [source, destination])
                self.assertEqual((result.pruned, result.failures), (1, 0))
                self.assertFalse(source.exists())

    def test_scheduled_prune_rotates_when_cursor_writes_fail(self) -> None:
        damaged = self.write_log("damaged-closed--2026-11-24T120000-12345678.log",
                                 b"old part", age_seconds=7_200 + 86_400)
        healthy = self.write_log("healthy-closed--2026-11-24T120000-12345678.log",
                                 b"newer part", age_seconds=7_200)
        self.assertEqual(self.archiver(prune=False).run().archived, 2)
        self.back_up()
        first, second = sorted(path.with_suffix("") for path in self.backup.glob("*.sha256"))
        Path(f"{first}.tar.zst.age").write_bytes(b"damaged test ciphertext")
        cursor = self.index.parent / "archive-prune-cursor.json"

        with (patch.object(archive_logs.fleet_mac, "write_json", side_effect=OSError(errno.ENOSPC, "cursor disk full")),
              patch.object(archive_logs, "check_part", wraps=archive_logs.check_part) as check,
              patch.object(LogArchiver, "_sha256", wraps=LogArchiver._sha256) as sha256,
              self.assertLogs(self.logger, "WARNING") as logs):
            first_result = self.archiver(prune_cursor=cursor).run()
            self.assertTrue(healthy.exists())
            self.now += 300
            second_result = self.archiver(prune_cursor=cursor).run()

        self.assertEqual([call.args[0] for call in check.call_args_list], [first, second])
        self.assertEqual([call.args[0] for call in sha256.call_args_list if call.args[0].parent == self.source],
                         [damaged, healthy])
        self.assertEqual((first_result.pruned, second_result.pruned), (0, 1))
        self.assertEqual((first_result.failures, second_result.failures), (2, 1))
        self.assertTrue(any("Could not save the prune cursor" in line for line in logs.output))
        self.assertEqual(damaged.read_bytes(), b"old part")
        self.assertFalse(healthy.exists())
        self.assertFalse(cursor.exists())

    def test_scheduled_prune_respects_archive_only_hold(self) -> None:
        source = self.source / "v1-responses-closed--2026-11-24T120000-12345678.log"
        source.write_bytes(b"verify exact original")
        old = time.time() - 7_200
        os.utime(source, (old, old))
        self.assertEqual(self.archiver(prune=False).run().archived, 1)
        self.back_up()
        env = {"CLIPROXY_ROOT": str(self.root), "CLIPROXY_LOG_SOURCE": str(self.source),
               "CLIPROXY_LOG_ARCHIVE_ROOT": str(self.archive), "CLIPROXY_LOG_ARCHIVE_MOUNT": str(self.root),
               "CLIPROXY_LOG_BACKUP_ROOT": str(self.backup), "CLIPROXY_LOG_BACKUP_MOUNT": str(self.root)}

        def invoke(flag):
            with (patch.dict(os.environ, env, clear=True), patch.object(sys, "argv", ["archive_logs.py", flag]),
                  patch.object(Path, "is_mount", return_value=True),
                  patch.object(archive_logs, "build_logger", return_value=self.logger)):
                return archive_logs.main()

        hold = self.index.parent / "archive-prune.hold"
        self.assertEqual(invoke("--hold-prune"), 0)
        self.assertTrue(hold.is_file())
        self.assertEqual(invoke("--prune"), 0)
        self.assertEqual(source.read_bytes(), b"verify exact original")
        self.assertEqual(invoke("--resume-prune"), 0)
        self.assertFalse(hold.exists())
        self.assertEqual(invoke("--prune"), 0)
        self.assertFalse(source.exists())
        self.assertEqual(next((self.archive / "requests").rglob(source.name)).read_bytes(), b"verify exact original")

    def test_full_storage_reports_actual_container_capacity(self) -> None:
        diskutil = subprocess.CompletedProcess([], 0, plistlib.dumps({
            "MountPoint": str(self.root), "APFSContainerFree": 0, "FreeSpace": 100_000_000_000,
        }))
        argv = ["archive_logs.py", "--check-only", "--mount-point", str(self.root)]
        with (patch.dict(os.environ, {"CLIPROXY_ROOT": str(self.root)}), patch.object(sys, "argv", argv),
              patch.object(sys, "platform", "darwin"), patch.object(Path, "is_mount", return_value=True),
              patch.object(subprocess, "run", return_value=diskutil),
              patch("syslog.syslog") as system_log, patch.object(archive_logs, "build_logger", return_value=self.logger),
              patch.object(LogArchiver, "run", return_value=archive_logs.ArchiveResult()),
              self.assertLogs(self.logger, level="WARNING") as logs):
            self.assertEqual(archive_logs.main(), 0)
        self.assertIn("container_free_bytes=0", logs.output[0])
        self.assertIn("container_free_bytes=0", system_log.call_args.args[1])

    def test_archive_run_publishes_capacity_sample_for_monitor(self) -> None:
        self.existing_archive()
        with (patch.dict(os.environ, {"CLIPROXY_ROOT": str(self.root)}, clear=True),
              patch.object(sys, "argv", ["archive_logs.py", "--archive-only", "--destination",
                                        str(self.archive), "--mount-point", str(self.root)]),
              patch.object(Path, "is_mount", return_value=True),
              patch.object(archive_logs, "report_storage_capacity", return_value=0),
              patch.object(archive_logs, "build_logger", return_value=self.logger)):
            self.assertEqual(archive_logs.main(), 0)
        receipt = self.index.parent / "archive-storage-capacity.json"
        self.assertIn('"container_free_bytes": 0', receipt.read_text())

    def test_unmounted_destination_never_prunes(self) -> None:
        source = self.write_log(
            "v1-responses-unmounted.log", b"keep me\n", age_seconds=7_200
        )
        config = ArchiveConfig(
            source_dir=self.source,
            archive_root=self.archive,
            mount_point=self.root,
            min_age_seconds=3_600,
            prune=True,
            require_mounted_destination=True,
        )

        result = LogArchiver(
            config, logger=self.logger, clock=lambda: self.now
        ).run()

        self.assertEqual(result.failures, 1)
        self.assertEqual(result.pruned, 0)
        self.assertTrue(source.exists())

class DefaultDestinationTest(unittest.TestCase):
    def test_backup_defaults_match_the_backup_launch_agent(self):
        import plistlib
        plist_path = Path(__file__).resolve().parent / "com.rever.cliproxy-log-backup.plist"
        environment = plistlib.loads(plist_path.read_bytes())["EnvironmentVariables"]
        self.assertEqual(str(archive_logs.DEFAULT_BACKUP_ROOT), environment["CLIPROXY_LOG_BACKUP_ROOT"])
        self.assertEqual(str(archive_logs.DEFAULT_BACKUP_MOUNT), environment["CLIPROXY_LOG_BACKUP_MOUNT"])

    def test_defaults_match_the_shipped_launch_agent(self):
        import plistlib
        plist_path = Path(__file__).resolve().parent / "com.rever.cliproxy-log-archive.plist"
        launch_agent = plistlib.loads(plist_path.read_bytes())
        environment = launch_agent["EnvironmentVariables"]
        self.assertEqual(archive_logs.SCHEDULE_INTERVAL_SECONDS, launch_agent["StartInterval"])
        self.assertEqual(str(archive_logs.DEFAULT_ARCHIVE_ROOT), environment["CLIPROXY_LOG_ARCHIVE_ROOT"])
        self.assertEqual(str(archive_logs.DEFAULT_MOUNT_POINT), environment["CLIPROXY_LOG_ARCHIVE_MOUNT"])


if __name__ == "__main__":
    unittest.main()
