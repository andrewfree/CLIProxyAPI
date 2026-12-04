#!/usr/bin/env python3
"""Watch the Mac fleet monitor and sync its heartbeat to Mint over SSH."""

import argparse
from datetime import datetime
from enum import Enum
import fcntl
import http.client
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

MAX_AGE = 20 * 60
POLL_INTERVAL = 300
MAX_TEXT_ATTEMPTS = 2
MAX_MAINTENANCE_MINUTES = 240
MAINTENANCE_LOCK_WAIT = 30
MAINTENANCE_STATE = "heartbeat-maintenance.json"
MINT = "olerever@mint"
MINT_SCRIPT = "/usr/bin/python3 -I -B ~/.local/lib/cliproxy-fleet-heartbeat/fleet_heartbeat.py"
MINT_STATE = "~/.local/state/cliproxy-fleet-heartbeat"
STATE_ERRORS = (OSError, ValueError, RecursionError)
SSH_ERRORS = (*STATE_ERRORS, subprocess.SubprocessError)


class TextResult(Enum):
    ACKNOWLEDGED = "acknowledged"
    UNSENT = "unsent"
    UNKNOWN = "unknown"


def read_state(path, default):
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return default
    if not isinstance(data, dict):
        raise ValueError("Invalid heartbeat state")
    return data


def write_state(path, data):
    staging = None
    try:
        with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=path.parent, delete=False) as out:
            staging = Path(out.name)
            json.dump(data, out)
            out.flush()
            os.fsync(out.fileno())
        staging.replace(path)
        directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        if staging is not None:
            staging.unlink(missing_ok=True)


def mint_status(state, now, sample=None, *, sync=False):
    path = state / "heartbeat.json"
    current = read_state(path, {"first_seen": now, "checked_at": None, "synced_at": None})
    checked_at = current["checked_at"]
    if (type(current["first_seen"]) is not int
            or (checked_at is not None and type(checked_at) is not int)
            or (current.get("synced_at") is not None and type(current["synced_at"]) is not int)):
        raise ValueError("Invalid Mint heartbeat state")
    if sync:
        if sample is not None and sample > now + 60:
            raise ValueError("Mac heartbeat is ahead of Mint")
        if sample is not None and sample > (checked_at or 0):
            current["checked_at"] = sample
        current["synced_at"] = now
        state.mkdir(mode=0o700, parents=True, exist_ok=True)
        write_state(path, current)
    age = now - (current["checked_at"] or current["first_seen"])
    synced_at = current.get("synced_at")
    status = "waiting" if current["checked_at"] is None else "stale" if age > MAX_AGE else "fresh"
    return {"status": status, "checked_at": current["checked_at"], "synced_at": synced_at}


def ask_mint(snapshot, now):
    result = subprocess.run(
        ["/usr/bin/ssh", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
         "-o", "StrictHostKeyChecking=yes", "-o", "HostKeyAlias=mint.local",
         "-o", "UpdateHostKeys=no", "-o", "ControlPath=none", "-o", "ClearAllForwardings=yes",
         MINT, MINT_SCRIPT + " sync"],
        input=f"{snapshot or '-'}\n", text=True, capture_output=True, check=True, timeout=15,
    )
    status = json.loads(result.stdout)
    if (not isinstance(status, dict) or status.get("status") not in ("fresh", "stale", "waiting")
            or type(status.get("synced_at")) is not int
            or (status.get("checked_at") is not None and type(status["checked_at"]) is not int)
            or (status["status"] == "waiting") != (status.get("checked_at") is None)):
        raise ValueError("Mint returned an invalid heartbeat status")
    if abs(status["synced_at"] - now) > 60:
        raise ValueError("Mint and Mac heartbeat clocks differ")
    if snapshot is not None and status.get("checked_at") != snapshot:
        raise ValueError("Mint did not record the Mac heartbeat")
    return status["status"]


def snapshot_epoch(runtime):
    try:
        value = read_state(runtime / "health.json", {}).get("checked_at")
        if isinstance(value, str):
            stamp = datetime.fromisoformat(value[:-1] + "+00:00" if value.endswith("Z") else value)
            if stamp.tzinfo is not None:
                return int(stamp.timestamp())
    except (*STATE_ERRORS, OverflowError):
        pass
    return None


def awake_since():
    output = subprocess.check_output(["/usr/sbin/sysctl", "-n", "kern.boottime", "kern.waketime"],
                                     text=True, timeout=3, stderr=subprocess.DEVNULL)
    values = re.findall(r"\bsec = (\d+)", output)
    if len(values) != 2:
        raise ValueError("Missing Mac wake time")
    return max(map(int, values))


def post_text(message, key):
    connection = http.client.HTTPConnection("127.0.0.1", 8787, timeout=10)
    try:
        try:
            connection.connect()
        except OSError:
            return TextResult.UNSENT
        connection.request("POST", "/text", json.dumps({"text": message}),
                           {"Content-Type": "application/json", "Idempotency-Key": key})
        response = connection.getresponse()
        result = json.load(response)
        if isinstance(result, dict):
            ok = result.get("ok")
            if response.status == 200 and ok is True:
                return TextResult.ACKNOWLEDGED
            if ok is False and (response.status, result.get("error")) in (
                    (404, "not found"), (400, "empty message"),
                    (500, "No recipient. Run: text-me --setup"), (500, "Empty message.")):
                return TextResult.UNSENT
            # Text Me can fail while running Messages or writing the reply.
            # A generic HTTP error cannot prove the message was unsent.
    except (*STATE_ERRORS, http.client.HTTPException):
        pass
    finally:
        connection.close()
    return TextResult.UNKNOWN


def report_failure(message, *, desktop=False):
    print(message, file=sys.stderr)
    if not desktop:
        return False
    try:
        subprocess.run(
            ["/usr/bin/osascript", "-e", "on run argv",
             "-e", 'display notification (item 1 of argv) with title "CLIProxy fleet heartbeat"',
             "-e", "end run", message], check=True, timeout=5,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        return True
    except (OSError, subprocess.SubprocessError):
        print("Fleet heartbeat could not post a macOS notification.", file=sys.stderr)
        return False


def check_heartbeat(runtime, now):
    watch_path = runtime / "heartbeat-watch.json"
    receipt_path = runtime / "heartbeat-alert.json"
    try:
        watch = read_state(watch_path, {})
        for field in ("first_seen", "checked_at", "peer_failed_at", "wake_failed_at", "notification_failed_at"):
            if field not in watch or (field == "checked_at" and watch[field] is None):
                continue
            timestamp = watch[field]
            if type(timestamp) is not int or not 0 < timestamp <= now + 60:
                raise ValueError("Invalid heartbeat timestamp")
    except (ValueError, RecursionError):
        report_failure("Fleet heartbeat watch state is invalid. Rebuilding it from the current snapshot if available.")
        watch = {}
    observed = snapshot_epoch(runtime)
    if observed is None:
        report_failure("Fleet heartbeat cannot read a timestamp from health.json.")
    elif observed > now + 60:
        report_failure("Fleet heartbeat health.json timestamp is ahead of the Mac clock.")
        observed = None
    # Keep the last valid observation if health.json is missing, corrupt or older.
    snapshot = max(observed or 0, watch.get("checked_at") or 0) or None
    first_seen = watch.setdefault("first_seen", now)
    try:
        awake = awake_since()
        if not 0 < awake <= now:
            raise ValueError("Invalid Mac wake time")
    except SSH_ERRORS:
        awake = None
        wake_failed_at = watch.setdefault("wake_failed_at", now)
        warn = now - wake_failed_at > MAX_AGE and not watch.get("wake_warned")
        if report_failure("Fleet heartbeat cannot read Mac wake time. Holding texts until wake time is verified.",
                          desktop=warn):
            watch["wake_warned"] = True
    else:
        watch.pop("wake_failed_at", None)
        watch.pop("wake_warned", None)

    watch.update(checked_at=snapshot, awake_since=awake, polled_at=now)
    try:
        status = ask_mint(snapshot, now)
    except SSH_ERRORS as error:
        status = None
        peer_since = max(watch.setdefault("peer_failed_at", now), awake or now)
        # Wall clock corrections or overnight sleep cannot age a Mint failure.
        if peer_since > now:
            peer_since = now
        watch["peer_failed_at"] = peer_since
        message = f"Fleet heartbeat could not sync with Mint ({type(error).__name__})."
        desktop = now - peer_since > MAX_AGE and not watch.get("peer_warned")
        if report_failure(message, desktop=desktop):
            watch["peer_warned"] = True
    else:
        watch.pop("peer_failed_at", None)
        watch.pop("peer_warned", None)

    try:
        delivery = read_state(runtime / "health.json", {}).get("last_notification")
        delivery_status = delivery.get("status") if isinstance(delivery, dict) else None
    except STATE_ERRORS:
        delivery_status = None
    if delivery_status == "sent":
        watch.pop("notification_failed_at", None)
        watch.pop("notification_warned", None)
    delivery_failed = (delivery_status in ("not-sent", "unconfirmed", "attempting")
                       or "notification_failed_at" in watch)
    if delivery_failed:
        failed_since = max(watch.setdefault("notification_failed_at", now), awake or now)
        watch["notification_failed_at"] = min(failed_since, now)
        warn = now - failed_since > MAX_AGE and not watch.get("notification_warned")
        if report_failure("Fleet monitor notification delivery has not succeeded. Check the monitor and Text Me logs.",
                          desktop=warn):
            watch["notification_warned"] = True
    write_state(watch_path, watch)

    if awake is None:
        return 1
    episode = str(snapshot) if snapshot is not None else f"missing-{first_seen}"
    try:
        receipt = read_state(receipt_path, {})
        receipt_status = receipt.get("status")
        if receipt:
            if (not isinstance(receipt.get("episode"), str)
                    or receipt_status not in ("pending", "acknowledged", "exhausted")):
                raise ValueError("Invalid heartbeat alert")
            if receipt_status == "pending":
                attempts = receipt.get("attempts")
                if (not isinstance(receipt.get("message"), str)
                        or type(attempts) is not int or not 0 <= attempts <= MAX_TEXT_ATTEMPTS):
                    raise ValueError("Invalid pending heartbeat alert")
    except (ValueError, RecursionError):
        if snapshot is not None and 0 <= now - snapshot <= MAX_AGE:
            write_state(receipt_path, {})
            report_failure("Fleet heartbeat cleared an invalid alert receipt while the snapshot was fresh.", desktop=True)
        else:
            # This snapshot could already have used the entire send budget.
            write_state(receipt_path, {"episode": episode, "status": "exhausted"})
            report_failure("Fleet heartbeat alert state is invalid. Suppressing texts for this snapshot.", desktop=True)
        return 1

    peer_failed = status is None
    stale = now - max(snapshot or first_seen, awake) > MAX_AGE and status != "fresh"
    if not stale:
        if receipt.get("status") == "pending":
            return max(deliver_alert(receipt_path, receipt, peer_failed), int(delivery_failed))
        return int(peer_failed or delivery_failed)
    if receipt.get("episode") == episode:
        if receipt_status == "acknowledged":
            return int(peer_failed or delivery_failed)
        if receipt_status == "exhausted":
            return 1
    else:
        if receipt_status == "pending":
            report_failure("A new stale snapshot superseded the pending text for the previous outage.", desktop=True)
        age = now - (snapshot or first_seen)
        age_text = f"The last monitor snapshot was {age // 60} minutes old." if snapshot else (
            f"No monitor snapshot had been readable for {age // 60} minutes.")
        peer_text = " The heartbeat check could not reach or validate its Mint peer." if peer_failed else ""
        message = "CLIProxy fleet monitor heartbeat was detected stale. " + age_text + peer_text
        receipt = {"episode": episode, "status": "pending", "message": message, "attempts": 0}
    return max(deliver_alert(receipt_path, receipt, peer_failed), int(delivery_failed))


def deliver_alert(receipt_path, receipt, peer_failed):
    key = f"cliproxy-fleet-heartbeat-{receipt['episode']}"
    attempts = receipt["attempts"]
    if attempts == MAX_TEXT_ATTEMPTS:
        receipt["status"] = "exhausted"
        write_state(receipt_path, receipt)
        report_failure("Fleet heartbeat Text Me attempt budget is exhausted.", desktop=not receipt.get("text_warned"))
        return 1

    # Reserve before sending so a crash after the POST cannot reset the retry budget.
    receipt["attempts"] = attempts + 1
    write_state(receipt_path, receipt)
    result = post_text(receipt["message"], key)
    if result is not TextResult.ACKNOWLEDGED:
        if result is TextResult.UNSENT:
            receipt["attempts"] = attempts
            message = "Fleet heartbeat confirmed Text Me did not send. The relay will retry."
        elif receipt["attempts"] == MAX_TEXT_ATTEMPTS:
            receipt["status"] = "exhausted"
            message = "Fleet heartbeat has no Text Me acknowledgment. The relay will stop retrying this episode."
        else:
            message = "Fleet heartbeat has no Text Me acknowledgment. The relay will retry once."
        write_state(receipt_path, receipt)
        if report_failure(message,
                          desktop=not receipt.get("text_warned")):
            receipt["text_warned"] = True
            write_state(receipt_path, receipt)
        return 1
    receipt["status"] = "acknowledged"
    write_state(receipt_path, receipt)
    return int(peer_failed)


def relay(runtime, *, maintenance_minutes=None):
    runtime.mkdir(mode=0o700, parents=True, exist_ok=True)
    with os.fdopen(os.open(runtime / "heartbeat-alert.lock", os.O_CREAT | os.O_WRONLY, 0o600), "w") as lock:
        deadline = time.monotonic() + MAINTENANCE_LOCK_WAIT if maintenance_minutes is not None else None
        while True:
            try:
                fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if maintenance_minutes is None:
                    report_failure("Fleet heartbeat relay is already running.")
                    return 1
                if time.monotonic() >= deadline:
                    report_failure("Fleet heartbeat relay is still running after 30 seconds. Retry the maintenance command.")
                    return 1
                time.sleep(0.1)
        now = int(time.time())
        marker = runtime / MAINTENANCE_STATE
        if maintenance_minutes is not None:
            if maintenance_minutes:
                until = now + maintenance_minutes * 60
                write_state(marker, {"started_at": now, "until": until})
                print("Fleet heartbeat maintenance expires at Unix time", until)
            else:
                snapshot = snapshot_epoch(runtime)
                if snapshot is None or not 0 <= now - snapshot <= MAX_AGE // 2:
                    report_failure("Cannot clear heartbeat maintenance without a fresh monitor snapshot.")
                    return 1
                write_state(marker, {})
            return 0
        try:
            maintenance = read_state(marker, {})
            if maintenance:
                started, until = maintenance["started_at"], maintenance["until"]
                if (type(started) is not int or type(until) is not int
                        or not 0 < until - started <= MAX_MAINTENANCE_MINUTES * 60):
                    raise ValueError("Invalid maintenance deadline")
                if started <= now < until:
                    return 0
        except (*STATE_ERRORS, KeyError):
            report_failure("Fleet heartbeat ignored an unreadable or invalid maintenance deadline.")
        return check_heartbeat(runtime, now)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("watch", "sync", "relay", "maintenance"))
    parser.add_argument("--state", type=Path, default=Path(MINT_STATE).expanduser())
    parser.add_argument("--runtime", type=Path, default=Path("~/cliproxy/ops/runtime/fleet").expanduser())
    parser.add_argument("--minutes", type=int, help="Maintenance minutes, or 0 to clear after recovery.")
    args = parser.parse_args(argv)
    if args.mode == "maintenance":
        if args.minutes is None or not 0 <= args.minutes <= MAX_MAINTENANCE_MINUTES:
            parser.error(f"maintenance needs --minutes between 0 and {MAX_MAINTENANCE_MINUTES}")
    elif args.minutes is not None:
        parser.error("--minutes is only valid for maintenance")
    try:
        if args.mode in ("relay", "maintenance"):
            return relay(args.runtime, maintenance_minutes=args.minutes)
        sample = None
        if args.mode == "sync":
            value = sys.stdin.readline(32).strip()
            if value != "-":
                sample = int(value)
                if sample <= 0:
                    raise ValueError("Invalid Mac heartbeat")
        print(json.dumps(mint_status(args.state, int(time.time()), sample, sync=args.mode == "sync")))
    except (*SSH_ERRORS, KeyError, TypeError) as error:
        report_failure(f"Fleet heartbeat {args.mode} failed ({type(error).__name__}).",
                       desktop=args.mode == "relay")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
