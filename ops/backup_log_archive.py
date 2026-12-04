#!/usr/bin/env python3
"""Encrypted, never-deleting daily backup of the Mac CLIProxy log archive.

The archive job (archive_logs.py) copies closed request logs to the archive root
and records each copy in the append-only SHA256SUMS manifest. This job packs the
manifest's files for each closed UTC day into one tar stream, compresses it with
zstd and encrypts it with age to a public recipient. Each part is written as:

    <day>.partNN.tar.zst.age   ciphertext
    <day>.partNN.members       "<sha256>  <path>" for every file in the part
    <day>.partNN.sha256        "<sha256>  <ciphertext name>", written last

A part counts only once all three exist. Files are created exclusively and
published with a hard link, so no existing name is ever replaced, part numbers
are never reused, and committed parts are never deleted. A failed attempt
removes only the uncommitted files it created itself. Files that reach a day
after its first part go into the next part. Every file's SHA-256 is checked
against the manifest while it is packed. One failing day does not stop later
days; the run reports every failure and exits 1.

The backup needs only the public recipient. `--check` re-hashes each committed
ciphertext against its .sha256 without any key. `--verify --identity FILE`
decrypts each committed part with the private key, checks the ciphertext and
every member, and publishes <day>.partNN.verified.json as a restore receipt.
"""

from __future__ import annotations

import argparse
import datetime
import fcntl
import hashlib
import json
import logging
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from dataclasses import dataclass
from pathlib import Path
from stat import S_ISREG
from typing import BinaryIO, Iterable

DEFAULT_ARCHIVE_ROOT = Path("/Volumes/Storage/backups/llm-logs/cliproxy/m5/live")
DEFAULT_BACKUP_ROOT = Path("/Volumes/Innie/backups/llm-logs-encrypted/cliproxy/m5")
DEFAULT_BACKUP_MOUNT = Path("/Volumes/Innie")
AGE = "/opt/homebrew/bin/age"
ZSTD = "/opt/homebrew/bin/zstd"
CHUNK = 1024 * 1024
FREE_SPACE_RESERVE = 2 * 1024**3
LOCK_NAME = ".backup.lock"
MANIFEST_LINE = re.compile(r"^([0-9a-f]{64})  (requests/(\d{4})/(\d{2})/(\d{2})/[^/\0]+)$")
PART_NAME = re.compile(r"^(\d{4}-\d{2}-\d{2})\.part(\d{2,})\.")
PART_EVIDENCE = re.compile(r"^(\d{4}-\d{2}-\d{2}\.part\d{2,})\.(?:sha256(?:\.retired)?|verified(?:\.json)?)$")
RESTORE_RECEIPT_SUFFIX = ".verified.json"
SHA256 = re.compile(r"[0-9a-f]{64}")
RECIPIENT = re.compile(r"^age1[0-9a-z]{58}$")
RUN_ERRORS = (OSError, ValueError, subprocess.SubprocessError, tarfile.TarError)

log = logging.getLogger("backup_log_archive")


class BackupError(RuntimeError):
    """A precondition or integrity check failed."""


@dataclass(frozen=True)
class Config:
    archive_root: Path
    backup_root: Path
    backup_mount: Path
    recipient: str
    age: str = AGE
    zstd: str = ZSTD
    level: int = 6
    reserve: int = FREE_SPACE_RESERVE


@dataclass(frozen=True)
class RestoreReceipt:
    ciphertext_sha256: str
    ciphertext_state: tuple[int, int, int, int, int]
    members: dict[str, str]


def manifest_by_day(archive_root: Path) -> dict[str, list[tuple[str, str]]]:
    """Map each UTC day to its (sha256, relative path) manifest records.

    An unterminated last line is ignored: the archiver may still be writing it.
    """
    data = (archive_root / "SHA256SUMS").read_bytes()
    days: dict[str, list[tuple[str, str]]] = {}
    seen: set[str] = set()
    for raw in data.split(b"\n")[:-1]:
        match = MANIFEST_LINE.match(raw.decode("utf-8"))
        if match is None:
            raise BackupError(f"unexpected manifest line: {raw[:120]!r}")
        digest, relative, year, month, day = match.groups()
        if relative in seen:
            continue  # the archiver never re-records a path with new content
        seen.add(relative)
        days.setdefault(f"{year}-{month}-{day}", []).append((digest, relative))
    return days


def known_parts(backup_root: Path, day: str | None = None) -> list[Path]:
    """Find witnessed publications, including parts that lost their marker."""
    pattern = "*.part*.*" if day is None else f"{day}.part*.*"
    names = {match[1] for path in backup_root.glob(pattern) if (match := PART_EVIDENCE.fullmatch(path.name))}
    return sorted((backup_root / name for name in names),
                  key=lambda base: (base.name.split(".part")[0], int(base.name.split(".part")[1])))


def published_parts(backup_root: Path, day: str) -> list[Path]:
    """Find publication markers even when a ciphertext or member list is gone."""
    parts = []
    for path in backup_root.glob(f"{day}.part*.sha256"):
        match = PART_NAME.match(path.name)
        if match and path.name[match.end():] == "sha256":
            parts.append((int(match.group(2)), path.with_suffix("")))
    return [base for _, base in sorted(parts)]


def committed_parts(backup_root: Path, day: str) -> list[Path]:
    """Find parts with all three files so backup can pack missing members again."""
    parts = []
    for base in published_parts(backup_root, day):
        if Path(str(base) + ".tar.zst.age").is_file() and Path(str(base) + ".members").is_file():
            parts.append(base)
        else:
            log.warning("Ignoring %s.sha256: its ciphertext or .members file is missing", base.name)
    return parts


def next_part_number(backup_root: Path, day: str) -> int:
    """One above every part number in use, committed or not, so no file is reused."""
    numbers = [int(m.group(2)) for p in backup_root.glob(f"{day}.part*")
               if (m := PART_NAME.match(p.name))]
    return max(numbers, default=0) + 1


def read_members(base: Path) -> list[tuple[str, str]]:
    members = []
    seen: set[str] = set()
    day = PART_NAME.match(base.name + ".")[1].replace("-", "/")
    with open_regular(Path(f"{base}.members")) as stream:
        data = stream.read().decode("utf-8")
    for line in data.splitlines():
        match = MANIFEST_LINE.fullmatch(line)
        if match is None or not match[2].startswith(f"requests/{day}/"):
            raise BackupError(f"{base.name}.members has an invalid record")
        digest, relative, *_ = match.groups()
        if relative in seen:
            raise BackupError(f"{base.name}.members lists {relative} twice")
        seen.add(relative)
        members.append((digest, relative))
    if not members or not data.endswith("\n"):
        raise BackupError(f"{base.name}.members is empty or incomplete")
    return members


def open_regular(path: Path) -> BinaryIO:
    """Open a part file without following links or blocking on a FIFO."""
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        if not S_ISREG(os.fstat(fd).st_mode):
            raise BackupError(f"{path.name} is not a regular file")
        return os.fdopen(fd, "rb")
    except BaseException:
        os.close(fd)
        raise


class HashingReader:
    """A file wrapper that hashes what tarfile reads."""

    def __init__(self, stream: BinaryIO) -> None:
        self.stream = stream
        self.hash = hashlib.sha256()

    def read(self, size: int = -1) -> bytes:
        data = self.stream.read(size)
        self.hash.update(data)
        return data


def fsync_path(path: Path, *, strict: bool = False) -> None:
    """Flush a file or directory to the device (F_FULLFSYNC on macOS).

    With strict=True a failing F_FULLFSYNC raises instead of falling back to
    fsync, which on macOS leaves the drive's write cache alone.
    """
    fd = os.open(path, os.O_RDONLY)
    try:
        full = getattr(fcntl, "F_FULLFSYNC", None)
        if full is not None:
            try:
                fcntl.fcntl(fd, full)
                return
            except OSError:
                if strict:
                    raise
        os.fsync(fd)
    finally:
        os.close(fd)


def create_exclusive(path: Path) -> int:
    return os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)


def write_exclusive(path: Path, text: str, created: list[Path]) -> None:
    """Create path exclusively and write text, recording path in created before the write."""
    fd = create_exclusive(path)
    created.append(path)
    with os.fdopen(fd, "w", encoding="utf-8") as stream:
        stream.write(text)


def publish(partial: Path, final: Path) -> None:
    """Make a finished file durable under its final name, refusing an existing name."""
    fsync_path(partial)
    os.link(partial, final)
    os.unlink(partial)
    fsync_path(final.parent)


def file_state(status: os.stat_result) -> tuple[int, int, int, int, int]:
    return status.st_dev, status.st_ino, status.st_size, status.st_mtime_ns, status.st_ctime_ns


def add_member(tar: tarfile.TarFile, path: Path, relative: str, digest: str) -> None:
    """Add one archive file, refusing it if it changes while it is read."""
    if path.is_symlink() or not path.is_file():
        raise BackupError(f"{relative} is not a regular file")
    with path.open("rb") as stream:
        before = os.fstat(stream.fileno())
        info = tarfile.TarInfo(relative)
        info.size, info.mtime, info.mode = before.st_size, int(before.st_mtime), 0o600
        reader = HashingReader(stream)
        tar.addfile(info, reader)
        after = os.fstat(stream.fileno())
    if file_state(after) != file_state(before) or file_state(os.lstat(path)) != file_state(before):
        raise BackupError(f"{relative} changed while it was packed")
    if reader.hash.hexdigest() != digest:
        raise BackupError(f"{relative} does not match its manifest SHA-256")


def close_pipe(stream: BinaryIO | None) -> None:
    if stream is None:
        return
    try:
        stream.close()
    except (BrokenPipeError, OSError):
        pass


def sha256_stream(stream: BinaryIO) -> str:
    digest = hashlib.sha256()
    while chunk := stream.read(CHUNK):
        digest.update(chunk)
    return digest.hexdigest()


def sha256_file(path: Path) -> str:
    with open_regular(path) as stream:
        return sha256_stream(stream)


def child_message(stream: BinaryIO) -> str:
    stream.seek(0)
    return stream.read(2000).decode("utf-8", "replace").strip() or "no message"


def check_space(config: Config, members: list[tuple[str, str]]) -> None:
    """Refuse a part that could not fit, counting the uncompressed size plus a reserve."""
    pending = sum(os.lstat(config.archive_root / relative).st_size for _, relative in members)
    free = shutil.disk_usage(config.backup_root).free
    if free < pending + config.reserve:
        raise BackupError(f"not enough free space on {config.backup_mount}: {free} bytes free, "
                          f"{pending} pending plus a {config.reserve}-byte reserve")


def write_part(config: Config, day: str, members: list[tuple[str, str]]) -> Path:
    """Pack, compress and encrypt members as the day's next part, then commit it.

    The ciphertext and .members are durable under their final names before the
    .sha256 marker is published, so a crash never leaves a marker without them.
    A failure before the marker is linked removes every file this call created.
    Once the marker exists the part is committed and stays, even when a later
    step fails or the run is interrupted, because an archive run may already
    have removed Mac copies on its strength.
    """
    base = config.backup_root / f"{day}.part{next_part_number(config.backup_root, day):02d}"
    cipher = Path(str(base) + ".tar.zst.age")
    partial = Path(str(cipher) + ".partial")
    marker = Path(str(base) + ".sha256")
    commit_partial = Path(str(marker) + ".partial")
    created: list[Path] = []
    try:
        fd = create_exclusive(partial)
        created.append(partial)
        with tempfile.TemporaryFile() as age_err, tempfile.TemporaryFile() as zstd_err:
            try:
                age = subprocess.Popen([config.age, "-r", config.recipient],
                                       stdin=subprocess.PIPE, stdout=fd, stderr=age_err)
            finally:
                os.close(fd)
            zstd = None
            try:
                zstd = subprocess.Popen([config.zstd, "-q", "-T0", f"-{config.level}", "-c"],
                                        stdin=subprocess.PIPE, stdout=age.stdin, stderr=zstd_err)
                close_pipe(age.stdin)
                with tarfile.open(fileobj=zstd.stdin, mode="w|", format=tarfile.PAX_FORMAT) as tar:
                    for digest, relative in members:
                        add_member(tar, config.archive_root / relative, relative, digest)
                close_pipe(zstd.stdin)
            except BaseException:
                for process in (zstd, age):
                    if process is not None:
                        process.kill()
                raise
            finally:
                if zstd is not None:
                    close_pipe(zstd.stdin)
                close_pipe(age.stdin)
                zstd_rc = zstd.wait() if zstd is not None else None
                age_rc = age.wait()
            if zstd_rc != 0 or age_rc != 0:
                raise BackupError(f"zstd exited {zstd_rc} ({child_message(zstd_err)}), "
                                  f"age exited {age_rc} ({child_message(age_err)})")
        publish(partial, cipher)
        created.append(cipher)
        members_partial = Path(str(base) + ".members.partial")
        write_exclusive(members_partial, "".join(f"{d}  {r}\n" for d, r in members), created)
        publish(members_partial, Path(str(base) + ".members"))
        created.append(Path(str(base) + ".members"))
        write_exclusive(commit_partial, f"{sha256_file(cipher)}  {cipher.name}\n", created)
        fsync_path(commit_partial)
        os.link(commit_partial, marker)
        os.unlink(commit_partial)
        fsync_path(base.parent)
    except BaseException as error:
        # Ask the disk whether the marker is linked, so an interrupt during
        # the link is covered too. A marker that cannot be checked counts as
        # linked: keeping an uncommitted part costs only space. os.lstat is
        # used because Path.exists returns False on any error from Python 3.14.
        try:
            os.lstat(marker)
            state = "is committed"
        except FileNotFoundError:
            state = None
        except OSError:
            state = "may be committed"
        for path in [commit_partial] if state else created:
            try:
                path.unlink()
            except FileNotFoundError:
                pass
            except OSError as cleanup_error:
                log.warning("Could not remove %s: %s", path.name, cleanup_error)
        if state and isinstance(error, Exception):
            raise BackupError(f"{base.name} {state}, but finishing it failed: {error}") from error
        raise
    return base


def decrypted_members(config: Config, cipher: BinaryIO, identity: Path, part_name: str) -> dict[str, str]:
    age = subprocess.Popen([config.age, "-d", "-i", str(identity)], stdin=cipher,
                           stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    try:
        zstd = subprocess.Popen([config.zstd, "-q", "-dc"], stdin=age.stdout,
                                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    except BaseException:
        age.kill()
        close_pipe(age.stdout)
        age.wait()
        raise
    close_pipe(age.stdout)
    found: dict[str, str] = {}
    try:
        with tarfile.open(fileobj=zstd.stdout, mode="r|") as tar:
            for member in tar:
                if not member.isfile():
                    raise BackupError(f"{part_name} holds a non-file entry {member.name!r}")
                if member.name in found:
                    raise BackupError(f"{part_name} holds {member.name} twice")
                with tar.extractfile(member) as stream:
                    found[member.name] = sha256_stream(stream)
        # Tar ends before its padding. Let both filters process the whole
        # encrypted stream and report any failure before issuing a receipt.
        while zstd.stdout.read(CHUNK):
            pass
    except tarfile.TarError as err:
        raise BackupError(f"{part_name} could not be read after decryption: {err}") from None
    finally:
        close_pipe(zstd.stdout)
        zstd_rc = zstd.wait()
        age_rc = age.wait()
    if zstd_rc != 0 or age_rc != 0:
        raise BackupError(f"decrypting {part_name}: zstd exited {zstd_rc}, age exited {age_rc}")
    return found


def verify_part(config: Config, base: Path, identity: Path) -> RestoreReceipt:
    """Check the ciphertext and decrypt the same open file before publishing proof."""
    cipher = Path(f"{base}.tar.zst.age")
    recorded, members = read_part_metadata(base)
    with open_regular(cipher) as stream:
        before = file_state(os.fstat(stream.fileno()))
        if sha256_stream(stream) != recorded:
            raise BackupError(f"{cipher.name} does not match its .sha256")
        stream.seek(0)
        found = decrypted_members(config, stream, identity, base.name)
        if (file_state(os.fstat(stream.fileno())) != before or file_state(cipher.lstat()) != before
                or read_part_metadata(base) != (recorded, members)):
            raise BackupError(f"{base.name} changed during restore verification")
    if found != {relative: digest for digest, relative in members}:
        raise BackupError(f"{base.name} members differ from its .members list")
    receipt = RestoreReceipt(recorded, before, found)
    publish_restore_receipt(base, receipt)
    return receipt


def read_part_metadata(base: Path) -> tuple[str, list[tuple[str, str]]]:
    cipher = Path(f"{base}.tar.zst.age")
    with open_regular(Path(f"{base}.sha256")) as stream:
        marker = stream.read(256).decode("utf-8")
    match = re.fullmatch(r"([a-f0-9]{64})  " + re.escape(cipher.name) + r"\n", marker)
    if match is None:
        raise BackupError(f"{base.name}.sha256 is malformed")
    return match[1], read_members(base)


def check_part(base: Path) -> tuple[str, list[tuple[str, str]]]:
    """Re-hash one ciphertext and read its member claims without a key."""
    cipher = Path(f"{base}.tar.zst.age")
    recorded, members = read_part_metadata(base)
    if sha256_file(cipher) != recorded:
        raise BackupError(f"{cipher.name} does not match its .sha256")
    return recorded, members


def read_restore_receipt(base: Path) -> RestoreReceipt | None:
    path = Path(f"{base}{RESTORE_RECEIPT_SUFFIX}")
    try:
        with open_regular(path) as stream:
            record = json.load(stream)
    except FileNotFoundError:
        return None
    if (not isinstance(record, dict) or type(record.get("version")) is not int
            or record["version"] != 1 or record.get("part") != base.name):
        raise BackupError(f"{path.name} has an invalid restore receipt")
    digest, state, members = (record.get(key) for key in ("ciphertext_sha256", "ciphertext_state", "members"))
    day = PART_NAME.match(base.name + ".")[1].replace("-", "/")
    if (not isinstance(digest, str) or not SHA256.fullmatch(digest)
            or not isinstance(state, list) or len(state) != 5 or any(type(value) is not int for value in state)
            or not isinstance(members, dict) or not members
            or any(not isinstance(member_digest, str) or not relative.startswith(f"requests/{day}/")
                   or not MANIFEST_LINE.fullmatch(f"{member_digest}  {relative}")
                   for relative, member_digest in members.items())):
        raise BackupError(f"{path.name} has an invalid restore receipt")
    return RestoreReceipt(digest, tuple(state), members)


def confirm_restore_receipt(base: Path, receipt: RestoreReceipt, metadata: tuple[str, list[tuple[str, str]]]) -> None:
    digest, members = metadata
    if digest != receipt.ciphertext_sha256 or {relative: value for value, relative in members} != receipt.members:
        raise BackupError(f"{base.name} does not match its restore receipt")


def publish_restore_receipt(base: Path, receipt: RestoreReceipt) -> None:
    path = Path(f"{base}{RESTORE_RECEIPT_SUFFIX}")
    existing = read_restore_receipt(base)
    if existing is not None:
        if (existing.ciphertext_sha256, existing.members) != (receipt.ciphertext_sha256, receipt.members):
            raise BackupError(f"{path.name} belongs to different contents")
        return
    record = {
        "version": 1,
        "part": base.name,
        "verified_at": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds"),
        "ciphertext_sha256": receipt.ciphertext_sha256,
        "ciphertext_state": receipt.ciphertext_state,
        "members": receipt.members,
    }
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=base.parent,
                                     prefix=f".{base.name}.verify-", delete=False) as stream:
        partial = Path(stream.name)
        try:
            json.dump(record, stream, sort_keys=True)
            stream.write("\n")
            stream.flush()
            fsync_path(partial, strict=True)
            os.link(partial, path)
            fsync_path(path.parent, strict=True)
        finally:
            partial.unlink(missing_ok=True)


def prepare_destination(config: Config, create: bool) -> None:
    mount = config.backup_mount.resolve(strict=True)
    if not os.path.ismount(mount):
        raise BackupError(f"{mount} is not a mounted volume")
    if create:
        config.backup_root.mkdir(parents=True, exist_ok=True)
    elif not config.backup_root.is_dir():
        raise BackupError(f"{config.backup_root} does not exist")
    if not config.backup_root.resolve(strict=True).is_relative_to(mount):
        raise BackupError(f"{config.backup_root} is not on {mount}")


def committed_members_for_backup(root: Path, day: str) -> set[tuple[str, str]]:
    done: set[tuple[str, str]] = set()
    for base in committed_parts(root, day):
        try:
            metadata = read_part_metadata(base)
            receipt = read_restore_receipt(base)
            if receipt is not None:
                confirm_restore_receipt(base, receipt, metadata)
                cipher = Path(f"{base}.tar.zst.age")
                # This identity only skips duplicate packing. A prune reads
                # the complete current ciphertext even when it fits.
                if file_state(cipher.lstat())[1:] != receipt.ciphertext_state[1:]:
                    check_part(base)
            done.update(metadata[1])
        except (BackupError, *RUN_ERRORS) as error:
            log.warning("Will repack available members of %s: %s", base.name, error)
    return done


def back_up(config: Config, today: datetime.date) -> dict:
    """Write a part for every closed day that has unbacked-up manifest files.

    A failing day is logged and skipped; the remaining days still run, and the
    failures are raised together at the end.
    """
    prepare_destination(config, create=True)
    if not RECIPIENT.match(config.recipient):
        raise BackupError("the age recipient is missing or malformed")
    closed = (today - datetime.timedelta(days=1)).isoformat()
    written = members_written = 0
    failures = []
    for day, records in sorted(manifest_by_day(config.archive_root).items()):
        if day >= closed:
            continue  # the archiver may still add files for the last full day
        try:
            done = committed_members_for_backup(config.backup_root, day)
            pending = [record for record in records if record not in done]
            if not pending:
                continue
            check_space(config, pending)
            base = write_part(config, day, pending)
        except (BackupError, *RUN_ERRORS) as err:
            log.error("Backing up %s failed: %s", day, err)
            failures.append(f"{day}: {err}")
            continue
        written += 1
        members_written += len(pending)
        log.info("Wrote %s with %d files", base.name, len(pending))
    if failures:
        log.info("Backup wrote %d parts with %d files before failing", written, members_written)
        raise BackupError(f"{len(failures)} day(s) failed: " + "; ".join(failures))
    return {"parts_written": written, "files_written": members_written}


def audit_parts(config: Config, days: Iterable[str] | None, *, identity: Path | None = None) -> dict:
    prepare_destination(config, create=False)
    wanted = set(days or ())
    seen: set[str] = set()
    count = 0
    restored: set[tuple[str, str]] = set()
    damaged: list[tuple[Path, RestoreReceipt | None, str]] = []
    for base in known_parts(config.backup_root):
        day = PART_NAME.match(base.name + ".")[1]
        if wanted and day not in wanted:
            continue
        seen.add(day)
        receipt = None
        try:
            receipt = read_restore_receipt(base)
            if identity is not None:
                receipt = verify_part(config, base, identity)
            else:
                metadata = check_part(base)
                if receipt is not None:
                    confirm_restore_receipt(base, receipt, metadata)
        except (BackupError, *RUN_ERRORS) as err:
            damaged.append((base, receipt, str(err)))
            continue
        count += 1
        if receipt is not None:
            restored.update(receipt.members.items())
            if identity is not None:
                log.info("Verified %s: %d files", base.name, len(receipt.members))
    failures = []
    recovered = 0
    for base, receipt, reason in damaged:
        if receipt is not None and receipt.members.items() <= restored:
            log.warning("%s is damaged but all its verified files are in intact restored parts: %s", base.name, reason)
            recovered += 1
        else:
            log.error("%s has no complete verified replacement: %s", base.name, reason)
            failures.append(reason)
    if missing := sorted(wanted - seen):
        failures.append(f"no committed part for {', '.join(missing)}")
    if failures:
        raise BackupError("; ".join(failures))
    summary = {"parts_verified" if identity is not None else "parts_checked": count}
    if recovered:
        summary["parts_recovered"] = recovered
    return summary


def verify_all(config: Config, identity: Path, days: Iterable[str] | None = None) -> dict:
    return audit_parts(config, days, identity=identity)


def check_all(config: Config, days: Iterable[str] | None = None) -> dict:
    return audit_parts(config, days)


def repack_part(config: Config, name: str) -> dict:
    """Write a replacement from Storage without removing or editing the damaged part."""
    match = PART_NAME.fullmatch(name + ".")
    if match is None or config.backup_root / name not in known_parts(config.backup_root, match[1]):
        raise BackupError("repack needs the name of a known part, such as YYYY-MM-DD.part01")
    if not RECIPIENT.fullmatch(config.recipient):
        raise BackupError("the age recipient is missing or malformed")
    day = match[1]
    receipt = read_restore_receipt(config.backup_root / name)
    if receipt is None:
        members = manifest_by_day(config.archive_root).get(day, [])
    else:
        members = [(digest, relative) for relative, digest in sorted(receipt.members.items())]
    if not members:
        raise BackupError(f"no archived members to repack for {name}")
    check_space(config, members)
    replacement = write_part(config, day, members)
    log.info("Repacked %s into %s, which still needs restore verification", name, replacement.name)
    return {"parts_written": 1, "files_written": len(members)}


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--archive-root", type=Path,
                        default=Path(os.environ.get("CLIPROXY_LOG_ARCHIVE_ROOT", DEFAULT_ARCHIVE_ROOT)))
    parser.add_argument("--backup-root", type=Path,
                        default=Path(os.environ.get("CLIPROXY_LOG_BACKUP_ROOT", DEFAULT_BACKUP_ROOT)))
    parser.add_argument("--backup-mount", type=Path,
                        default=Path(os.environ.get("CLIPROXY_LOG_BACKUP_MOUNT", DEFAULT_BACKUP_MOUNT)))
    parser.add_argument("--recipient", default=os.environ.get("CLIPROXY_LOG_BACKUP_RECIPIENT", ""))
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--verify", action="store_true", help="decrypt and check committed parts")
    mode.add_argument("--check", action="store_true", help="re-hash committed ciphertexts, no key needed")
    mode.add_argument("--repack-part", metavar="PART", help="write a replacement for this known part from Storage")
    parser.add_argument("--identity", type=Path, help="age private key, required with --verify")
    parser.add_argument("--day", action="append", help="limit --verify or --check to this UTC day (repeatable)")
    parser.add_argument("--verbose", action="store_true")
    args = parser.parse_args(argv)
    if args.verify and args.identity is None:
        parser.error("--verify needs --identity")
    if args.day and not (args.verify or args.check):
        parser.error("--day needs --verify or --check")
    logging.basicConfig(level=logging.INFO if args.verbose else logging.WARNING,
                        format="%(asctime)s %(levelname)s %(message)s")
    config = Config(args.archive_root, args.backup_root, args.backup_mount, args.recipient)
    manual_action = args.verify or args.check or args.repack_part is not None
    runtime = Path(os.environ.get("CLIPROXY_ROOT", Path(__file__).resolve().parent.parent)) / "ops" / "runtime"
    runtime.mkdir(parents=True, exist_ok=True)
    handler = logging.FileHandler(runtime / "log-backup.log")
    handler.setFormatter(logging.Formatter("%(asctime)s %(levelname)s %(message)s"))
    log.addHandler(handler)
    log.setLevel(logging.INFO)
    try:
        prepare_destination(config, create=not manual_action)
        # The lock lives with the backup, so runs from any checkout exclude each other.
        with (config.backup_root / LOCK_NAME).open("a") as lock:
            try:
                fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                log.warning("Another backup run holds the lock")
                return 1 if manual_action else 0
            if args.verify:
                summary = verify_all(config, args.identity, args.day)
            elif args.check:
                summary = check_all(config, args.day)
            elif args.repack_part:
                summary = repack_part(config, args.repack_part)
            else:
                summary = back_up(config, datetime.datetime.now(datetime.timezone.utc).date())
                (runtime / "log-backup-last-success").write_text(
                    datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds") + "\n")
    except (BackupError, *RUN_ERRORS) as err:
        log.error("Backup run failed: %s", err)
        return 1
    except Exception:
        log.exception("Backup run failed unexpectedly")
        return 1
    log.info("Backup run %s", " ".join(f"{k}={v}" for k, v in summary.items()))
    return 0


if __name__ == "__main__":
    sys.exit(main())
