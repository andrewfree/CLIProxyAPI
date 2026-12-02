#!/bin/bash
# Activate fleet.8 on Will. Approved by Andrew: "promote fleet claude-signin with activity" (2026-12-01).
# Usage (from the Mac): ssh will.local bash -s -- <stage-dir> < activate_will.sh
set -eu -o pipefail
STAGE=$1
cd /home/andrew/cliproxy
NEW=sha256:47b143d131c0b3cd8906f15f23cd99b0e52de11467fedfde3395d5b35824f81f
OLD=sha256:65113a32b31e47e651ff3baed2098179f205ad979368c84a28e67d00f5203088
declare -A TARGET=([docker-compose.yml]=docker-compose.yml [fleet-release.json]=ops/fleet-release.json
                   [workload-contract.json]=ops/instances/will/workload-contract.json)
# Deployed copies must still be the fleet.7 tracked versions.
declare -A FLEET7=([docker-compose.yml]=baf6971132eacf0b [fleet-release.json]=9a973dcd57b4808e
                   [workload-contract.json]=496f134f9042281a)

(cd "$STAGE" && sha256sum -c --quiet SHA256SUMS)
[ "$(docker inspect cli-proxy-api --format '{{.Image}}')" = "$OLD" ] || { echo "running image is not fleet.7" >&2; exit 1; }
for name in "${!TARGET[@]}"; do
  [ "$(sha256sum "${TARGET[$name]}" | cut -c1-16)" = "${FLEET7[$name]}" ] || { echo "${TARGET[$name]} drifted from fleet.7" >&2; exit 1; }
done

ts=$(date -u +%Y%m%dT%H%M%SZ)
backup=ops/runtime/fleet/claude-signin/backup-$ts
mkdir -m 700 "$backup"
cp -p .env "$backup/.env"
for name in "${!TARGET[@]}"; do cp -p "${TARGET[$name]}" "$backup/$name"; done
chmod 600 "$backup"/* "$backup/.env"
docker ps -a --format '{{.Names}} {{.Image}} {{.Status}}' > "$backup/containers.txt"
echo "BACKUP=$backup"

for name in "${!TARGET[@]}"; do
  target=${TARGET[$name]}
  mode=$(stat -c %a "$target")
  install -m "$mode" "$STAGE/$name" "$target.fleet8.tmp"
  mv -f "$target.fleet8.tmp" "$target"
  printf '%s %s %s\n' "$(sha256sum "$target" | cut -c1-16)" "$(stat -c '%a %U:%G' "$target")" "$target"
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
until curl -fsS --max-time 2 http://127.0.0.1:8317/healthz >/dev/null 2>&1; do
  [ $(( $(date +%s) - start )) -lt 90 ] || { echo "healthz not ready after 90 s" >&2; exit 1; }
  python3 -c 'import time; time.sleep(1)'
done
echo "healthz 200 after $(( $(date +%s) - start )) s"
running=$(docker inspect cli-proxy-api --format '{{.Image}} {{.State.StartedAt}}')
echo "$running"
[ "${running%% *}" = "$NEW" ]
echo DONE_OK
