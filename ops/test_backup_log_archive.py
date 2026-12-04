import datetime
import errno
import functools
import hashlib
import os
import plistlib
import shutil
import subprocess
import tempfile
import unittest
from dataclasses import replace
from pathlib import Path
from unittest import mock

from ops import backup_log_archive as backup

AGE = shutil.which("age") or backup.AGE
ZSTD = shutil.which("zstd") or backup.ZSTD
KEYGEN = shutil.which("age-keygen")
TOOLS = all(Path(p).exists() for p in (AGE, ZSTD)) and KEYGEN is not None
TODAY = datetime.date(2026, 11, 25)


@unittest.skipUnless(TOOLS, "age, age-keygen and zstd are required")
class BackupTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        root = Path(self.tmp.name)
        self.archive = root / "archive"
        self.backup_root = root / "innie" / "backups"
        self.identity = root / "identity.agekey"
        subprocess.run([KEYGEN, "-o", str(self.identity)], check=True, capture_output=True)
        recipient = subprocess.run([KEYGEN, "-y", str(self.identity)], check=True,
                                   capture_output=True, text=True).stdout.strip()
        self.config = backup.Config(self.archive, self.backup_root, root / "innie", recipient, AGE, ZSTD, 3)
        self.manifest = self.archive / "SHA256SUMS"
        self.archive.mkdir()
        (root / "innie").mkdir()  # the mounted volume exists before the backup folder
        self.manifest.write_text("")
        mounted = mock.patch.object(backup.os.path, "ismount", return_value=True)
        mounted.start()
        self.addCleanup(mounted.stop)

    def tearDown(self):
        self.tmp.cleanup()

    def add(self, day, name, content, record=None):
        relative = f"requests/{day.replace('-', '/')}/{name}"
        path = self.archive / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(content)
        digest = record or hashlib.sha256(content).hexdigest()
        with self.manifest.open("a") as stream:
            stream.write(f"{digest}  {relative}\n")
        return relative

    def parts(self, day):
        return [p.name for p in backup.committed_parts(self.backup_root, day)]

    def test_closed_days_are_packed_and_restore_exactly(self):
        first = self.add("2026-11-22", "a.log", b"alpha" * 1000)
        second = self.add("2026-11-22", "b.log", b"beta")
        self.add("2026-11-24", "recent.log", b"still open")  # the last full day waits
        summary = backup.back_up(self.config, TODAY)
        self.assertEqual(summary, {"parts_written": 1, "files_written": 2})
        self.assertEqual(self.parts("2026-11-22"), ["2026-11-22.part01"])
        self.assertEqual(self.parts("2026-11-24"), [])
        base = self.backup_root / "2026-11-22.part01"
        self.assertEqual({r for _, r in backup.read_members(base)}, {first, second})
        self.assertEqual(backup.verify_all(self.config, self.identity), {"parts_verified": 1})
        self.assertTrue(Path(str(base) + backup.RESTORE_RECEIPT_SUFFIX).exists())
        self.assertNotIn(b"alpha", Path(str(base) + ".tar.zst.age").read_bytes())

    def test_a_file_arriving_later_goes_into_a_new_part(self):
        self.add("2026-11-22", "a.log", b"alpha")
        backup.back_up(self.config, TODAY)
        late = self.add("2026-11-22", "late.log", b"late")
        self.assertEqual(backup.back_up(self.config, TODAY), {"parts_written": 1, "files_written": 1})
        self.assertEqual(self.parts("2026-11-22"), ["2026-11-22.part01", "2026-11-22.part02"])
        self.assertEqual(backup.read_members(self.backup_root / "2026-11-22.part02"),
                         [(hashlib.sha256(b"late").hexdigest(), late)])
        self.assertEqual(backup.back_up(self.config, TODAY), {"parts_written": 0, "files_written": 0})

    def test_a_file_that_no_longer_matches_its_manifest_is_refused(self):
        self.add("2026-11-22", "a.log", b"changed", record=hashlib.sha256(b"original").hexdigest())
        with self.assertRaisesRegex(backup.BackupError, "does not match its manifest"):
            backup.back_up(self.config, TODAY)
        self.assertEqual(self.parts("2026-11-22"), [])

    def test_part_numbers_are_never_reused(self):
        self.add("2026-11-22", "a.log", b"alpha")
        self.backup_root.mkdir(parents=True)
        leftover = self.backup_root / "2026-11-22.part01.tar.zst.age.partial"
        leftover.write_bytes(b"from a crashed run")
        backup.back_up(self.config, TODAY)
        self.assertEqual(self.parts("2026-11-22"), ["2026-11-22.part02"])
        self.assertEqual(leftover.read_bytes(), b"from a crashed run")

    def test_verify_catches_a_changed_ciphertext(self):
        self.add("2026-11-22", "a.log", b"alpha")
        backup.back_up(self.config, TODAY)
        cipher = self.backup_root / "2026-11-22.part01.tar.zst.age"
        data = bytearray(cipher.read_bytes())
        data[-1] ^= 1
        cipher.write_bytes(bytes(data))
        with self.assertRaisesRegex(backup.BackupError, "does not match its .sha256"):
            backup.verify_all(self.config, self.identity)

    def test_check_and_verify_report_missing_companions_of_published_parts(self):
        day = "2026-11-22"
        self.add(day, "kept.log", b"good part")
        backup.back_up(self.config, TODAY)
        self.add(day, "lost-cipher.log", b"second part")
        backup.back_up(self.config, TODAY)
        self.add(day, "lost-members.log", b"third part")
        backup.back_up(self.config, TODAY)
        (self.backup_root / f"{day}.part02.tar.zst.age").unlink()
        (self.backup_root / f"{day}.part03.members").unlink()

        for label, run in (("check", backup.check_all),
                           ("verify", functools.partial(backup.verify_all, identity=self.identity))):
            for days in (None, [day]):
                with self.subTest(mode=label, days=days):
                    with self.assertRaisesRegex(backup.BackupError, r"(?s)part02.*part03"):
                        run(self.config, days=days)
        self.assertTrue((self.backup_root / f"{day}.part01.verified.json").is_file())

    def test_missing_marker_of_a_previously_verified_part_is_visible(self):
        day = "2026-11-22"
        self.add(day, "original.log", b"original")
        backup.back_up(self.config, TODAY)
        backup.verify_all(self.config, self.identity)
        self.add(day, "different.log", b"different")
        backup.back_up(self.config, TODAY)
        (self.backup_root / f"{day}.part01.sha256").unlink()
        for run in (backup.check_all, functools.partial(backup.verify_all, identity=self.identity)):
            with self.assertRaisesRegex(backup.BackupError, r"part01\.sha256"):
                run(self.config, days=[day])

    def test_health_remembers_a_whole_missing_part_and_accepts_verified_replacement(self):
        day = "2026-11-22"
        self.add(day, "kept.log", b"part one")
        backup.back_up(self.config, TODAY)
        self.add(day, "missing.log", b"part two")
        backup.back_up(self.config, TODAY)
        backup.verify_all(self.config, self.identity)
        partial = self.config.backup_mount / "partial-restore"
        partial.mkdir()
        for artifact in self.backup_root.glob(f"{day}.part01.*"):
            shutil.copy2(artifact, partial / artifact.name)
        config = replace(self.config, backup_root=partial)
        self.assertFalse(list(partial.glob(f"{day}.part02.*")))
        for name, run in (("check", backup.check_all),
                          ("verify", functools.partial(backup.verify_all, identity=self.identity))):
            for days in (None, [day]):
                with self.subTest(mode=name, days=days):
                    with self.assertRaisesRegex(backup.BackupError, r"part02.*missing"):
                        run(config, days=days)
        self.assertEqual(backup.back_up(config, TODAY), {"parts_written": 1, "files_written": 1})
        self.assertTrue((partial / f"{day}.part03.sha256").is_file())
        with self.assertRaisesRegex(backup.BackupError, r"part02.*missing"):
            backup.check_all(config)
        self.assertEqual(backup.verify_all(config, self.identity), {"parts_verified": 2, "parts_recovered": 1})
        self.assertEqual(backup.check_all(config), {"parts_checked": 2, "parts_recovered": 1})

    def test_health_ignores_storage_records_that_were_never_backed_up(self):
        day = "2026-11-22"
        self.add(day, "kept.log", b"backed up")
        backup.back_up(self.config, TODAY)
        backup.verify_all(self.config, self.identity)
        self.add(day, "late.log", b"never backed up")
        self.assertEqual(backup.check_all(self.config, [day]), {"parts_checked": 1})
        self.assertEqual(backup.verify_all(self.config, self.identity, [day]), {"parts_verified": 1})

    def test_verifying_a_legacy_receipt_seeds_the_independent_inventory(self):
        day = "2026-11-22"
        self.add(day, "original.log", b"original")
        backup.back_up(self.config, TODAY)
        legacy_archive = Path(self.tmp.name) / "legacy-archive"
        legacy_archive.mkdir()
        backup.verify_all(replace(self.config, archive_root=legacy_archive), self.identity)
        path = self.backup_root / f"{day}.part01.verified.json"
        original_receipt = path.read_bytes()
        inventory = self.archive / backup.RESTORE_INVENTORY_DIR
        self.assertFalse(inventory.exists())
        self.assertEqual(backup.check_all(self.config, [day]), {"parts_checked": 1})
        self.assertEqual(backup.verify_all(self.config, self.identity, [day]), {"parts_verified": 1})
        self.assertEqual(path.read_bytes(), original_receipt)
        self.assertTrue((inventory / path.name).is_file())

    def test_replacement_must_prove_coverage_of_previously_verified_lost_members(self):
        day = "2026-11-22"
        self.add(day, "original.log", b"original")
        backup.back_up(self.config, TODAY)
        backup.verify_all(self.config, self.identity)
        original = self.backup_root / f"{day}.part01"
        cipher = Path(f"{original}.tar.zst.age")
        original_ciphertext = cipher.read_bytes()
        Path(f"{original}.members").unlink()
        self.assertEqual(backup.back_up(self.config, TODAY)["parts_written"], 1)
        with self.assertRaises(backup.BackupError):
            backup.check_all(self.config)
        self.assertEqual(backup.verify_all(self.config, self.identity)["parts_recovered"], 1)
        self.assertEqual(backup.check_all(self.config)["parts_recovered"], 1)
        self.assertEqual(cipher.read_bytes(), original_ciphertext)
        self.assertTrue(Path(f"{original}.sha256").is_file())

    def test_backup_repacks_a_previously_verified_part_with_changed_ciphertext(self):
        day = "2026-11-22"
        self.add(day, "original.log", b"original")
        backup.back_up(self.config, TODAY)
        backup.verify_all(self.config, self.identity)
        original = self.backup_root / f"{day}.part01"
        cipher = Path(f"{original}.tar.zst.age")
        cipher.write_bytes(b"damaged original part")
        self.assertEqual(backup.back_up(self.config, TODAY)["parts_written"], 1)
        self.assertEqual(cipher.read_bytes(), b"damaged original part")

    def test_nightly_reuses_a_successful_hash_after_byte_identical_restore(self):
        day = "2026-11-22"
        self.add(day, "original.log", b"original")
        backup.back_up(self.config, TODAY)
        backup.verify_all(self.config, self.identity)
        base = self.backup_root / f"{day}.part01"
        receipt = Path(f"{base}.verified.json")
        original_receipt = receipt.read_bytes()
        cipher = Path(f"{base}.tar.zst.age")
        restored = Path(f"{base}.restored")
        shutil.copy2(cipher, restored)
        restored.replace(cipher)
        with mock.patch.object(backup, "check_part", wraps=backup.check_part) as check:
            self.assertEqual(backup.back_up(self.config, TODAY)["parts_written"], 0)
            check.assert_called_once_with(base)
            self.assertEqual(backup.back_up(self.config, TODAY)["parts_written"], 0)
            check.assert_called_once_with(base)
        self.assertEqual(receipt.read_bytes(), original_receipt)

        shutil.copy2(cipher, restored)
        restored.replace(cipher)
        backup.verify_all(self.config, self.identity)
        with mock.patch.object(backup, "check_part", wraps=backup.check_part) as check:
            self.assertEqual(backup.back_up(self.config, TODAY)["parts_written"], 0)
            check.assert_not_called()
        self.assertEqual(receipt.read_bytes(), original_receipt)
        cipher.write_bytes(b"newly damaged ciphertext")
        with self.assertRaisesRegex(backup.BackupError, "does not match its .sha256"):
            backup.check_all(self.config)
        self.assertEqual(backup.back_up(self.config, TODAY)["parts_written"], 1)

    def test_health_requires_every_verified_member_of_a_damaged_part(self):
        day = "2026-11-22"
        first = self.add(day, "first.log", b"first")
        second = self.add(day, "second.log", b"second")
        backup.back_up(self.config, TODAY)
        backup.verify_all(self.config, self.identity)
        (self.backup_root / f"{day}.part01.sha256").unlink()
        backup.write_part(self.config, day, [(hashlib.sha256(b"first").hexdigest(), first)])
        with self.assertRaisesRegex(backup.BackupError, r"part01\.sha256"):
            backup.verify_all(self.config, self.identity)
        backup.write_part(self.config, day, [(hashlib.sha256(b"second").hexdigest(), second)])
        self.assertEqual(backup.verify_all(self.config, self.identity),
                         {"parts_verified": 2, "parts_recovered": 1})

    def test_repack_part_keeps_the_original_and_uses_its_verified_members(self):
        day = "2026-11-22"
        relative = self.add(day, "original.log", b"original")
        backup.back_up(self.config, TODAY)
        backup.verify_all(self.config, self.identity)
        base = self.backup_root / f"{day}.part01"
        self.add(day, "unrelated.html", b"another record")
        original = {path: path.read_bytes() for path in self.backup_root.glob(f"{base.name}.*")}
        summary = backup.repack_part(self.config, base.name)
        self.assertEqual(summary, {"parts_written": 1, "files_written": 1})
        self.assertEqual(backup.read_members(self.backup_root / f"{day}.part02"),
                         [(hashlib.sha256(b"original").hexdigest(), relative)])
        self.assertEqual({path: path.read_bytes() for path in original}, original)

    def test_repack_salvages_an_unreadable_or_malformed_receipt(self):
        for day, fault in (("2026-11-20", "unreadable"), ("2026-11-21", "too deeply nested"),
                           ("2026-11-22", "malformed")):
            with self.subTest(fault=fault):
                self.add(day, "original.log", b"original")
                backup.back_up(self.config, TODAY)
                backup.verify_all(self.config, self.identity, [day])
                base = self.backup_root / f"{day}.part01"
                receipt = Path(f"{base}.verified.json")
                if fault == "malformed":
                    receipt.write_bytes(b"{ broken json")
                elif fault == "too deeply nested":
                    receipt.write_bytes(b"[" * 10000 + b"0" + b"]" * 10000)
                self.add(day, "late.log", b"never backed up before repack")
                original = {path: path.read_bytes() for path in self.backup_root.glob(f"{base.name}.*")}
                open_regular = backup.open_regular

                def read_regular(path):
                    if fault == "unreadable" and path == receipt:
                        raise OSError(errno.EIO, "injected receipt read error")
                    return open_regular(path)

                with mock.patch.object(backup, "open_regular", side_effect=read_regular):
                    self.assertEqual(backup.repack_part(self.config, base.name),
                                     {"parts_written": 1, "files_written": 2})
                    with self.assertRaises(backup.BackupError):
                        backup.check_all(self.config, [day])
                    self.assertEqual(backup.verify_all(self.config, self.identity, [day]),
                                     {"parts_verified": 1, "parts_recovered": 1})
                    self.assertEqual(backup.check_all(self.config, [day]),
                                     {"parts_checked": 1, "parts_recovered": 1})
                self.assertEqual({path: path.read_bytes() for path in original}, original)

    def test_verify_catches_a_members_list_that_disagrees(self):
        self.add("2026-11-22", "a.log", b"alpha")
        backup.back_up(self.config, TODAY)
        members = self.backup_root / "2026-11-22.part01.members"
        members.write_text(members.read_text().replace(hashlib.sha256(b"alpha").hexdigest(), "0" * 64))
        with self.assertRaisesRegex(backup.BackupError, "members differ"):
            backup.verify_all(self.config, self.identity)

    def test_an_unterminated_manifest_line_is_ignored(self):
        self.add("2026-11-22", "a.log", b"alpha")
        with self.manifest.open("a") as stream:
            stream.write("abc")
        self.assertEqual(backup.back_up(self.config, TODAY)["files_written"], 1)

    def test_a_malformed_recipient_is_refused_before_writing(self):
        self.add("2026-11-22", "a.log", b"alpha")
        config = backup.Config(self.archive, self.backup_root, self.config.backup_mount, "nope", AGE, ZSTD)
        with self.assertRaisesRegex(backup.BackupError, "recipient"):
            backup.back_up(config, TODAY)
        self.assertEqual(list(self.backup_root.iterdir()), [])

    def test_a_part_whose_ciphertext_vanished_is_packed_again(self):
        self.add("2026-11-22", "a.log", b"alpha")
        backup.back_up(self.config, TODAY)
        (self.backup_root / "2026-11-22.part01.tar.zst.age").unlink()
        self.assertEqual(backup.back_up(self.config, TODAY), {"parts_written": 1, "files_written": 1})
        self.assertEqual(self.parts("2026-11-22"), ["2026-11-22.part02"])

    def test_a_file_that_grows_while_packed_is_refused(self):
        relative = self.add("2026-11-22", "a.log", b"alpha")
        path = self.archive / relative
        real_read = backup.HashingReader.read

        def read_and_append(reader, size=-1):
            data = real_read(reader, size)
            with path.open("ab") as stream:
                stream.write(b"-late")
            return data

        with mock.patch.object(backup.HashingReader, "read", read_and_append):
            with self.assertRaisesRegex(backup.BackupError, "changed while it was packed"):
                backup.back_up(self.config, TODAY)
        self.assertEqual(self.parts("2026-11-22"), [])

    def test_a_wrong_identity_fails_cleanly(self):
        self.add("2026-11-22", "a.log", b"alpha")
        backup.back_up(self.config, TODAY)
        other = Path(self.tmp.name) / "other.agekey"
        subprocess.run([KEYGEN, "-o", str(other)], check=True, capture_output=True)
        with self.assertRaises(backup.BackupError):
            backup.verify_all(self.config, other)

    def test_verify_catches_a_duplicated_member(self):
        relative = self.add("2026-11-22", "a.log", b"alpha")
        backup.back_up(self.config, TODAY)
        base = self.backup_root / "2026-11-22.part01"
        cipher = Path(str(base) + ".tar.zst.age")
        tar_path = Path(self.tmp.name) / "dup.tar"
        import tarfile
        with tarfile.open(tar_path, "w", format=tarfile.PAX_FORMAT) as tar:
            for _ in range(2):
                tar.add(self.archive / relative, arcname=relative)
        packed = subprocess.run([ZSTD, "-q", "-c", str(tar_path)], check=True, capture_output=True).stdout
        subprocess.run([AGE, "-r", self.config.recipient, "-o", str(cipher)], input=packed, check=True)
        Path(str(base) + ".sha256").write_text(f"{backup.sha256_file(cipher)}  {cipher.name}\n")
        with self.assertRaisesRegex(backup.BackupError, "twice"):
            backup.verify_all(self.config, self.identity)

    def test_verifying_a_day_without_parts_fails(self):
        self.add("2026-11-22", "a.log", b"alpha")
        backup.back_up(self.config, TODAY)
        with self.assertRaisesRegex(backup.BackupError, "no committed part for 2026-11-21"):
            backup.verify_all(self.config, self.identity, ["2026-11-21"])
        self.assertEqual(backup.verify_all(self.config, self.identity, ["2026-11-22"]), {"parts_verified": 1})

    def test_a_refused_file_leaves_no_running_children(self):
        self.add("2026-11-22", "a.log", b"changed", record=hashlib.sha256(b"original").hexdigest())
        before = set(subprocess.run(["pgrep", "-P", str(os.getpid())], capture_output=True, text=True).stdout.split())
        with self.assertRaises(backup.BackupError):
            backup.back_up(self.config, TODAY)
        after = set(subprocess.run(["pgrep", "-P", str(os.getpid())], capture_output=True, text=True).stdout.split())
        self.assertEqual(after - before, set())

    def test_a_failing_day_does_not_block_later_days_or_leave_partials(self):
        self.add("2026-11-20", "bad.log", b"changed", record=hashlib.sha256(b"original").hexdigest())
        self.add("2026-11-22", "good.log", b"good")
        for _ in range(2):
            with self.assertRaisesRegex(backup.BackupError, "1 day\\(s\\) failed: 2026-11-20"):
                backup.back_up(self.config, TODAY)
        self.assertEqual(self.parts("2026-11-22"), ["2026-11-22.part01"])
        self.assertEqual([p.name for p in self.backup_root.glob("*.partial")], [])
        self.assertEqual(list(self.backup_root.glob("2026-11-20.*")), [])

    def test_publishing_never_replaces_an_existing_name(self):
        self.backup_root.mkdir(parents=True)
        final = self.backup_root / "taken"
        final.write_text("committed")
        partial = self.backup_root / "taken.partial"
        partial.write_text("new")
        with self.assertRaises(FileExistsError):
            backup.publish(partial, final)
        self.assertEqual(final.read_text(), "committed")

    def test_a_failure_after_the_marker_keeps_the_committed_part(self):
        # An archive run may remove Mac copies as soon as the marker exists.
        self.add("2026-11-22", "a.log", b"alpha")
        marker = self.backup_root / "2026-11-22.part01.sha256"
        real = backup.fsync_path

        def flush(path, **kwargs):
            if path == self.backup_root and marker.exists():
                raise OSError("injected folder flush failure")
            real(path, **kwargs)

        with mock.patch.object(backup, "fsync_path", side_effect=flush):
            with self.assertRaisesRegex(backup.BackupError,
                                        "1 day\\(s\\) failed: 2026-11-22: 2026-11-22.part01 is committed"):
                backup.back_up(self.config, TODAY)
        self.assertEqual(self.parts("2026-11-22"), ["2026-11-22.part01"])
        self.assertEqual(list(self.backup_root.glob("*.partial")), [])
        self.assertEqual(backup.back_up(self.config, TODAY), {"parts_written": 0, "files_written": 0})

    def test_an_interrupt_as_the_marker_is_linked_keeps_the_part(self):
        self.add("2026-11-22", "a.log", b"alpha")
        real = os.link

        def link_then_interrupt(source, target, *args, **kwargs):
            real(source, target, *args, **kwargs)
            if str(target).endswith(".sha256"):
                raise KeyboardInterrupt

        with mock.patch.object(backup.os, "link", side_effect=link_then_interrupt):
            with self.assertRaises(KeyboardInterrupt):
                backup.back_up(self.config, TODAY)
        self.assertEqual(self.parts("2026-11-22"), ["2026-11-22.part01"])
        self.assertEqual(list(self.backup_root.glob("*.partial")), [])

    def test_each_file_is_flushed_before_it_is_linked_and_the_folder_after(self):
        self.add("2026-11-22", "a.log", b"alpha")
        events = []
        real_flush, real_link = backup.fsync_path, os.link

        def flush(path, **kwargs):
            events.append(("flush", Path(path).name))
            real_flush(path, **kwargs)

        def link(source, target, *args, **kwargs):
            events.append(("link", Path(target).name))
            real_link(source, target, *args, **kwargs)

        with (mock.patch.object(backup, "fsync_path", side_effect=flush),
              mock.patch.object(backup.os, "link", side_effect=link)):
            backup.back_up(self.config, TODAY)
        links = []
        for suffix in (".tar.zst.age", ".members", ".sha256"):
            name = "2026-11-22.part01" + suffix
            links.append(events.index(("link", name)))
            self.assertLess(events.index(("flush", name + ".partial")), links[-1])
        # The folder is flushed after each link, before the next file is published.
        folder = [index for index, event in enumerate(events) if event == ("flush", self.backup_root.name)]
        for start, end in zip(links, links[1:] + [len(events)]):
            self.assertTrue(any(start < index < end for index in folder), events[start:end])

    def test_a_marker_that_cannot_be_checked_keeps_the_part(self):
        # Path.exists returns False on any error from Python 3.14, so this
        # checks the marker with os.lstat; EIO there must not delete the part.
        self.add("2026-11-22", "a.log", b"alpha")
        marker = self.backup_root / "2026-11-22.part01.sha256"
        real_flush, real_lstat = backup.fsync_path, os.lstat

        def flush(path, **kwargs):
            if path == self.backup_root and marker.exists():
                raise OSError(errno.EIO, "injected folder flush failure")
            real_flush(path, **kwargs)

        def lstat(path, *args, **kwargs):
            if Path(path) == marker:
                raise OSError(errno.EIO, "injected stat failure")
            return real_lstat(path, *args, **kwargs)

        with (mock.patch.object(backup, "fsync_path", side_effect=flush),
              mock.patch.object(backup.os, "lstat", side_effect=lstat)):
            with self.assertRaisesRegex(backup.BackupError, "2026-11-22.part01 may be committed"):
                backup.back_up(self.config, TODAY)
        self.assertEqual(self.parts("2026-11-22"), ["2026-11-22.part01"])

    def test_a_failing_cleanup_still_reports_the_committed_part(self):
        self.add("2026-11-22", "a.log", b"alpha")
        real = os.unlink

        def unlink(path, *args, **kwargs):
            if str(path).endswith(".sha256.partial"):
                raise OSError(errno.EIO, "injected unlink failure")
            real(path, *args, **kwargs)

        with mock.patch.object(backup.os, "unlink", side_effect=unlink):
            with self.assertRaisesRegex(backup.BackupError, "2026-11-22.part01 is committed"):
                backup.back_up(self.config, TODAY)
        self.assertEqual(self.parts("2026-11-22"), ["2026-11-22.part01"])

    def test_a_marker_link_that_fails_removes_the_whole_part(self):
        self.add("2026-11-22", "a.log", b"alpha")
        real = os.link

        def link(source, target, *args, **kwargs):
            if str(target).endswith(".sha256"):
                raise OSError(errno.EIO, "injected link failure")
            real(source, target, *args, **kwargs)

        with mock.patch.object(backup.os, "link", side_effect=link):
            with self.assertRaisesRegex(backup.BackupError, "injected link failure"):
                backup.back_up(self.config, TODAY)
        self.assertEqual(list(self.backup_root.glob("2026-11-22.part01*")), [])

    def test_a_staging_file_whose_write_fails_is_removed(self):
        self.add("2026-11-22", "a.log", b"alpha")
        real = os.fdopen

        def full_card(fd, *args, **kwargs):
            stream = real(fd, *args, **kwargs)
            stream.write = mock.Mock(side_effect=OSError(errno.ENOSPC, "injected full card"))
            return stream

        with mock.patch.object(backup.os, "fdopen", side_effect=full_card):
            with self.assertRaisesRegex(backup.BackupError, "injected full card"):
                backup.back_up(self.config, TODAY)
        self.assertEqual(list(self.backup_root.glob("2026-11-22.part01*")), [])

    def test_runs_from_any_checkout_share_one_lock(self):
        import fcntl
        self.add("2026-11-22", "a.log", b"alpha")
        self.backup_root.mkdir(parents=True)
        holder = (self.backup_root / backup.LOCK_NAME).open("a")
        self.addCleanup(holder.close)
        fcntl.flock(holder.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        argv = ["--archive-root", str(self.archive), "--backup-root", str(self.backup_root),
                "--backup-mount", str(self.config.backup_mount), "--recipient", self.config.recipient]
        with mock.patch.dict(os.environ, {"CLIPROXY_ROOT": self.tmp.name}):
            self.assertEqual(backup.main(argv), 0)  # a scheduled run simply waits for tomorrow
            self.assertEqual(backup.main(argv[:6] + ["--verify", "--identity", str(self.identity)]), 1)
        self.assertEqual(self.parts("2026-11-22"), [])

    def test_verify_reports_an_orphan_marker_and_still_checks_later_parts(self):
        self.add("2026-11-20", "a.log", b"alpha")
        self.add("2026-11-22", "b.log", b"beta")
        backup.back_up(self.config, TODAY)
        (self.backup_root / "2026-11-20.part01.tar.zst.age").unlink()
        backup.back_up(self.config, TODAY)  # repacks the 20th as part02
        with self.assertRaisesRegex(backup.BackupError, "2026-11-20.part01.tar.zst.age"):
            backup.verify_all(self.config, self.identity)
        self.assertTrue((self.backup_root / "2026-11-20.part02.verified.json").exists())
        self.assertTrue((self.backup_root / "2026-11-22.part01.verified.json").exists())

    def test_the_documented_verify_command_needs_no_recipient(self):
        self.add("2026-11-22", "a.log", b"alpha")
        backup.back_up(self.config, TODAY)
        argv = ["--archive-root", str(self.archive), "--backup-root", str(self.backup_root),
                "--backup-mount", str(self.config.backup_mount),
                "--verify", "--identity", str(self.identity)]
        # main() uses the Homebrew paths the LaunchAgent runs with; hand it the tools found on this host.
        tools = functools.partial(backup.Config, age=AGE, zstd=ZSTD)
        with mock.patch.dict(os.environ, {"CLIPROXY_ROOT": self.tmp.name}), \
                mock.patch.object(backup, "Config", tools):
            os.environ.pop("CLIPROXY_LOG_BACKUP_RECIPIENT", None)
            self.assertEqual(backup.main(argv), 0)
            self.assertEqual(backup.main(argv + ["--day", "2026-11-19"]), 1)

    def test_check_finds_a_changed_ciphertext_without_a_key(self):
        self.add("2026-11-22", "a.log", b"alpha")
        backup.back_up(self.config, TODAY)
        self.assertEqual(backup.check_all(self.config), {"parts_checked": 1})
        cipher = self.backup_root / "2026-11-22.part01.tar.zst.age"
        cipher.write_bytes(cipher.read_bytes()[:-1])
        with self.assertRaisesRegex(backup.BackupError, "does not match its .sha256"):
            backup.check_all(self.config)

    def test_too_little_free_space_is_refused_before_writing(self):
        self.add("2026-11-22", "a.log", b"alpha")
        config = backup.Config(self.archive, self.backup_root, self.config.backup_mount,
                               self.config.recipient, AGE, ZSTD, 3, reserve=1 << 62)
        with self.assertRaisesRegex(backup.BackupError, "not enough free space"):
            backup.back_up(config, TODAY)
        self.assertEqual(list(self.backup_root.iterdir()), [])

    def test_a_failing_encryptor_reports_its_own_message(self):
        self.add("2026-11-22", "a.log", b"alpha")
        fake = Path(self.tmp.name) / "fake-age"
        fake.write_text("#!/bin/sh\necho 'age: disk full' >&2\nexit 1\n")
        fake.chmod(0o755)
        config = backup.Config(self.archive, self.backup_root, self.config.backup_mount,
                               self.config.recipient, str(fake), ZSTD, 3)
        with self.assertRaisesRegex(backup.BackupError, "age: disk full"):
            backup.back_up(config, TODAY)
        self.assertEqual(list(self.backup_root.glob("*")), [])

    def test_day_needs_a_reading_mode(self):
        with self.assertRaises(SystemExit):
            backup.main(["--day", "2026-11-22"])


class DefaultsTest(unittest.TestCase):
    def test_defaults_match_the_shipped_launch_agent(self):
        plist = Path(__file__).resolve().parent / "com.rever.cliproxy-log-backup.plist"
        environment = plistlib.loads(plist.read_bytes())["EnvironmentVariables"]
        self.assertEqual(str(backup.DEFAULT_ARCHIVE_ROOT), environment["CLIPROXY_LOG_ARCHIVE_ROOT"])
        self.assertEqual(str(backup.DEFAULT_BACKUP_ROOT), environment["CLIPROXY_LOG_BACKUP_ROOT"])
        self.assertEqual(str(backup.DEFAULT_BACKUP_MOUNT), environment["CLIPROXY_LOG_BACKUP_MOUNT"])
        self.assertRegex(environment["CLIPROXY_LOG_BACKUP_RECIPIENT"], backup.RECIPIENT)


if __name__ == "__main__":
    unittest.main()
