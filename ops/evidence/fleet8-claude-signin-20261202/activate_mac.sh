#!/bin/zsh
# Activate fleet.8 on the Mac. Approved by Andrew: "promote fleet claude-signin with activity" (2026-12-01).
# Run from the instance root. Prints DONE_OK only after every step succeeds.
set -eu -o pipefail
cd /Users/rever/cliproxy
COMMIT=846551baab85305e685b4e20bc7c99c8c23bb9f3
NEW=sha256:60a869754fc54f446100aac71df87a5201c37781adb2a7a9614f9833cde20bf8
OLD=sha256:c08a3aac87d305de21eb95d29ad43cdc5e1878a1c99a7f25711d3b38d4216c43

[ ! -e ops/runtime/fleet/mac-paused.json ] || { echo "Mac pause marker present; stop" >&2; exit 1; }
launchctl print "gui/$(id -u)/com.rever.cliproxy-watchdog" | grep -q 'state = not running' || { echo "watchdog run active; stop" >&2; exit 1; }
[ "$(docker inspect cli-proxy-api --format '{{.Image}}')" = "$OLD" ] || { echo "running image is not fleet.7" >&2; exit 1; }
touch ops/runtime/watchdog.pause

ts=$(date -u +%Y%m%dT%H%M%SZ)
backup=ops/runtime/fleet/claude-signin/backup-$ts
mkdir -p -m 700 ops/runtime/fleet/claude-signin
mkdir -m 700 "$backup"
for f in .env docker-compose.yml docker-compose.override.yml ops/fleet-release.json ops/workload-contract.json ops/runtime/fleet/compose-activation.json; do
  cp -p "$f" "$backup/${f//\//_}"
done
chmod 600 "$backup"/*
docker ps -a --format '{{.Names}} {{.Image}} {{.Status}}' > "$backup/containers.txt"
git rev-parse HEAD > "$backup/checkout-head.txt"
git branch -f backup/m5-ops-before-fleet8 HEAD
echo "BACKUP=$backup"

git fetch -q fork
git reset -q --keep "$COMMIT"
[ "$(git rev-parse HEAD)" = "$COMMIT" ]
for f in docker-compose.yml ops/fleet-release.json ops/workload-contract.json; do
  grep -q "$NEW" "$f" || { echo "$f does not pin fleet.8" >&2; exit 1; }
done

python3 - "$OLD" "$NEW" <<'PY'
import os, sys
old, new = sys.argv[1:]
path = ".env"
mode = os.stat(path).st_mode & 0o777
lines = open(path).read().split("\n")
hits = [i for i, line in enumerate(lines) if line == "CLI_PROXY_IMAGE=" + old]
assert len(hits) == 1, "expected one fleet.7 CLI_PROXY_IMAGE line"
lines[hits[0]] = "CLI_PROXY_IMAGE=" + new
tmp = path + ".fleet8.tmp"
with open(tmp, "w") as out:
    out.write("\n".join(lines))
os.chmod(tmp, mode)
os.replace(tmp, path)
print("CLI_PROXY_IMAGE", old[:19], "->", new[:19], "mode", oct(mode))
PY

date -u +%Y-%m-%dT%H:%M:%SZ
docker compose up -d --no-deps --pull never --no-build cli-proxy-api
start=$(date +%s)
until curl --noproxy '*' -fsS --max-time 2 http://127.0.0.1:8317/healthz >/dev/null 2>&1; do
  [ $(( $(date +%s) - start )) -lt 90 ] || { echo "healthz not ready after 90 s" >&2; exit 1; }
  perl -e 'select(undef,undef,undef,1)'
done
echo "healthz 200 after $(( $(date +%s) - start )) s"
running=$(docker inspect cli-proxy-api --format '{{.Image}} {{.State.StartedAt}}')
echo "$running"
[ "${running%% *}" = "$NEW" ]
echo DONE_OK
