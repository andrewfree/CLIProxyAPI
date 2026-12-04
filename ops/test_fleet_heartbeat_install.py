"""Execute the heartbeat runbook against local substitutes, never the live fleet."""

from datetime import datetime, timezone
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


OPS = Path(__file__).resolve().parent
LABEL = "com.rever.cliproxy-fleet-heartbeat"


def install_block():
    section = (OPS / "FLEET.md").read_text(encoding="utf-8").split(
        "### Install the independent heartbeat watcher", 1)[1]
    return section.split("```bash\nbash <<'BASH'\n", 1)[1].split("\nBASH\n```", 1)[0]


# Every remote/service command is replaced before executing the unmodified block.
# The fake bootstrap runs the real relay with local Mint state and no network/texts.
FAKE_COMMAND = r'''
import importlib.util
import json
import os
from pathlib import Path
import shutil
import sys
import time
from unittest.mock import patch

home = Path(os.environ["HOME"])
ops = Path(os.environ["HEARTBEAT_TEST_OPS"])
state_file = home / "fake-state.json"
state = json.loads(state_file.read_text())
command, *args = sys.argv[1:]
with (home / "trace.jsonl").open("a") as out:
    out.write(json.dumps([command, *args]) + "\n")
bundle = home / "cliproxy-live/ops"
runtime = home / "cliproxy/ops/runtime/fleet"
mode = state["failure"]
script = bundle / "fleet_heartbeat.py"
spec = importlib.util.spec_from_file_location("heartbeat", script if script.exists() else ops / script.name)
heartbeat = importlib.util.module_from_spec(spec)
spec.loader.exec_module(heartbeat)

def save():
    state_file.write_text(json.dumps(state))

if command == "git":
    if args[0] == "rev-parse":
        print(os.environ.get("HEARTBEAT_TEST_COMMIT", "2" * 40))
    elif args[0] == "show":
        commit, source = args[1].split(":", 1)
        selected = home / "previous" / Path(source).name if commit == "1" * 40 else ops.parent / source
        sys.stdout.write(selected.read_text())
    else:
        sys.exit(90)
elif command == "ship":
    if args[-1] == "--dry-run":
        print('{"status":"dry-run"}')
    else:
        if mode == "pre-ship":
            print('{"status":"error","error":"local pre-change ship failure"}')
            sys.exit(7)
        for name in ("fleet_heartbeat.py", "com.rever.cliproxy-fleet-heartbeat.plist"):
            source = home / "previous" / name if args[-2] == "1" * 40 else ops / name
            shutil.copyfile(source, bundle / name)
        (bundle / "bundle-manifest.json").write_text(json.dumps({"commit": args[-2]}))
        if mode == "post-ship":
            print('{"status":"error","error":"local failure after bundle change"}')
            sys.exit(7)
        print('{"status":"shipped"}')
elif command == "ssh":
    if "set -- " in " ".join(args):
        (home / "mint-helper.py").write_text(sys.stdin.read())
    else:
        state["watch_calls"] += 1
        save()
        if mode == "mint-baseline" and state["watch_calls"] == 2:
            sys.exit(8)
        print(json.dumps(heartbeat.mint_status(home / "mint", int(time.time()))))
elif command == "launchctl":
    action = args[0]
    if action == "print":
        if args[1].endswith("com.rever.cliproxy-fleet-monitor"):
            sys.exit(113 if mode == "monitor-missing" else 0)
        if not state["loaded"]:
            sys.exit(113)
        print("state = not running\nruns = " + str(state["runs"]) +
              "\nlast exit code = " + str(state["last_exit"]))
    elif action == "bootout":
        state["loaded"] = False
    elif action in ("enable", "disable"):
        state["enabled"] = action == "enable"
    elif action == "bootstrap":
        if mode == "bootstrap":
            sys.exit(9)
        def exchange(snapshot, now):
            if mode == "relay-exit":
                raise ValueError("local Mint rejection")
            if mode == "no-new-sync":
                return "fresh"
            return heartbeat.mint_status(home / "mint", now, snapshot, sync=True)["status"]
        with patch.object(heartbeat, "awake_since", return_value=int(time.time()) - 3600), \
             patch.object(heartbeat, "ask_mint", side_effect=exchange), \
             patch.object(heartbeat, "post_text", side_effect=AssertionError("unexpected text")), \
             patch.object(heartbeat, "report_failure", return_value=False):
            state["last_exit"] = heartbeat.relay(runtime)
        state["loaded"] = True
        state["runs"] = 1
    else:
        sys.exit(90)
    save()
else:
    sys.exit(90)
'''


class HeartbeatInstallTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.home = Path(directory.name)
        self.bundle = self.home / "cliproxy-live/ops"
        self.runtime = self.home / "cliproxy/ops/runtime/fleet"
        self.agent = self.home / "Library/LaunchAgents" / (LABEL + ".plist")
        self.bundle.mkdir(parents=True)
        self.runtime.mkdir(parents=True)
        self.agent.parent.mkdir(parents=True)
        self.fake = self.home / "fake.py"
        self.fake.write_text(FAKE_COMMAND)
        for name in ("fleet_heartbeat.py", LABEL + ".plist"):
            shutil.copyfile(OPS / name, self.bundle / name)
        with (self.bundle / "fleet_heartbeat.py").open("a") as out:
            out.write("\n# Previously qualified release.\n")
        shutil.copytree(self.bundle, self.home / "previous")
        (self.bundle / "bundle-manifest.json").write_text(json.dumps({"commit": "1" * 40}))
        shutil.copyfile(self.bundle / (LABEL + ".plist"), self.agent)
        now = int(datetime.now(timezone.utc).timestamp())
        stamp = datetime.fromtimestamp(now, timezone.utc).isoformat()
        (self.runtime / "health.json").write_text(json.dumps({"checked_at": stamp}))
        (self.home / "mint").mkdir()
        (self.home / "mint/heartbeat.json").write_text(json.dumps(
            {"first_seen": now - 10, "checked_at": now - 10, "synced_at": now - 10}))

    def run_install(self, *, failure="", loaded=True, notification=None, commit=None):
        if notification is not None:
            health = json.loads((self.runtime / "health.json").read_text())
            health["last_notification"] = {"status": notification, "at": "2026-01-01T00:00:00Z"}
            (self.runtime / "health.json").write_text(json.dumps(health))
        state_file = self.home / "fake-state.json"
        state_file.write_text(json.dumps({"loaded": loaded, "enabled": loaded, "runs": 4,
                                          "last_exit": 0, "failure": failure, "watch_calls": 0}))
        harness = '''
git() { /usr/bin/python3 -B "$HEARTBEAT_TEST_FAKE" git "$@"; }
python3() { /usr/bin/python3 -B "$HEARTBEAT_TEST_FAKE" ship "$@"; }
ssh() { /usr/bin/python3 -B "$HEARTBEAT_TEST_FAKE" ssh "$@"; }
launchctl() { /usr/bin/python3 -B "$HEARTBEAT_TEST_FAKE" launchctl "$@"; }
curl() { :; }
plutil() { :; }
sleep() { if [ "$1" = 1 ]; then /bin/sleep 1; fi; }
'''
        environment = dict(os.environ, HOME=str(self.home), HEARTBEAT_TEST_OPS=str(OPS),
                           HEARTBEAT_TEST_FAKE=str(self.fake))
        environment.pop("HEARTBEAT_COMMIT", None)
        if commit is not None:
            environment["HEARTBEAT_COMMIT"] = commit
        run = subprocess.run(["/bin/bash", "-s"], input=harness + install_block(), text=True,
                             capture_output=True, timeout=15, cwd=OPS.parent,
                             env=environment)
        state = json.loads(state_file.read_text())
        actions = [json.loads(line) for line in (self.home / "trace.jsonl").read_text().splitlines()]
        return run, state, actions

    def test_prechange_ship_failure_preserves_previously_qualified_watcher(self):
        before_script = (self.bundle / "fleet_heartbeat.py").read_bytes()
        before_agent = self.agent.read_bytes()
        run, state, actions = self.run_install(failure="pre-ship")
        self.assertEqual(run.returncode, 7, run.stderr)
        self.assertTrue(state["loaded"], actions)
        self.assertTrue(state["enabled"], actions)
        self.assertEqual((self.bundle / "fleet_heartbeat.py").read_bytes(), before_script)
        self.assertEqual(self.agent.read_bytes(), before_agent)
        self.assertNotIn("disable", [action[1] for action in actions if action[0] == "launchctl"])

    def test_normal_startup_and_upgrade_qualify_a_new_sync(self):
        for loaded in (False, True):
            with self.subTest(previously_loaded=loaded):
                if not loaded:
                    self.agent.unlink()
                    (self.bundle / "fleet_heartbeat.py").unlink()
                    (self.bundle / (LABEL + ".plist")).unlink()
                run, state, actions = self.run_install(loaded=loaded)
                self.assertEqual(run.returncode, 0, run.stderr)
                self.assertTrue(state["loaded"], actions)
                self.assertTrue(state["enabled"], actions)
                self.assertIn("Mint sync and snapshot verified", run.stdout)

    def test_historical_monitor_delivery_does_not_disable_a_healthy_upgrade(self):
        for status in ("not-sent", "unconfirmed", "attempting"):
            with self.subTest(status=status):
                run, state, actions = self.run_install(notification=status)
                self.assertEqual(run.returncode, 0, run.stderr)
                self.assertTrue(state["loaded"], actions)
                self.assertTrue(state["enabled"], actions)
                self.assertIn("Mint sync and snapshot verified", run.stdout)

    def test_partial_install_failures_disable_the_unqualified_candidate(self):
        for failure in ("post-ship", "mint-baseline", "monitor-missing", "bootstrap", "relay-exit", "no-new-sync"):
            with self.subTest(failure=failure):
                run, state, actions = self.run_install(failure=failure)
                self.assertNotEqual(run.returncode, 0, run.stdout)
                self.assertFalse(state["loaded"], actions)
                self.assertFalse(state["enabled"], actions)

    def test_failed_install_retains_recovery_inputs_and_can_requalify_the_saved_commit(self):
        watch = self.runtime / "heartbeat-watch.json"
        alert = self.runtime / "heartbeat-alert.json"
        hold = self.runtime / "heartbeat-maintenance.json"
        watch.write_text('{"checked_at": 1795440000}')
        alert.write_text('{}')
        hold.write_text('{}')
        saved_receipts = [file.read_bytes() for file in (watch, alert, hold)]
        old_script = (self.bundle / "fleet_heartbeat.py").read_bytes()
        old_agent = self.agent.read_bytes()
        run, state, _ = self.run_install(failure="mint-baseline")
        self.assertNotEqual(run.returncode, 0)
        self.assertFalse(state["loaded"])
        self.assertEqual([file.read_bytes() for file in (watch, alert, hold)], saved_receipts)
        recovery = Path(run.stdout.split("Heartbeat recovery directory: ", 1)[1].splitlines()[0])
        self.assertEqual((recovery / "fleet_heartbeat.py").read_bytes(), old_script)
        self.assertEqual((recovery / "installed.plist").read_bytes(), old_agent)
        self.assertFalse((recovery / "stage").exists())
        commit = json.loads((recovery / "bundle-manifest.json").read_text())["commit"]
        self.assertEqual(commit, "1" * 40)
        run, state, actions = self.run_install(loaded=False, commit=commit)
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertTrue(state["loaded"], actions)
        self.assertTrue(state["enabled"], actions)
        self.assertEqual(json.loads((self.bundle / "bundle-manifest.json").read_text())["commit"], commit)
        self.assertEqual((self.bundle / "fleet_heartbeat.py").read_bytes(), old_script)
        self.assertEqual((self.home / "mint-helper.py").read_bytes(), old_script)
        self.assertEqual(self.agent.read_bytes(), old_agent)
        self.assertIn("Mint sync and snapshot verified", run.stdout)


if __name__ == "__main__":
    unittest.main()
