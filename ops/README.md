# CLIProxy recovery operations

This directory owns host-side recovery and log archiving for the localhost CLIProxy service. It does not contain credentials. Runtime state and the jobs' bounded logs live in ignored `ops/runtime/`.

The primary Linux instance has its own secret-free owner contract under
[`instances/will/`](instances/will/README.md). That contract is separate from
the M5 Compose contract and gives PiSec a stable source for Will's image,
loopback exposure, health, and configuration-policy expectations.

## Choosing a Claude account in T3 Code

Use a **Claude - CLIProxy pool** profile when any subscribed Claude account
may handle the request. Set `CLIPROXY_CLAUDE_ROUTE=shared-pool` and leave
`CLIPROXY_ACCOUNT_PREFIX` empty. The launcher forwards unprefixed Claude
model IDs to CLIProxy, which selects eligible credentials and handles
credential retries. The launcher does not retry requests. It switches hosts
only when its profile sets `CLIPROXY_FALLBACK_URL` (see
[Host failover](#host-failover-for-the-shared-pool)). Its model list contains only unprefixed Claude models. Account-qualified
models are rejected in pool mode.

Use a named profile when a specific account must handle the request.
`CLIPROXY_CLAUDE_ROUTE=account` is the default. A valid account prefix remains
required in this mode. Pool mode rejects a nonempty account prefix.

The native **Claude - Direct login** profile uses the local Claude login.
It does not use CLIProxy. A turn rejected by that login cannot execute an
instruction to find another account. Select a pool profile before resuming
that thread. Existing running sessions keep their launch environment.

`claude_account_launcher.mjs` lets separate T3 Claude provider entries use
specific CLIProxy accounts. Each entry runs the normal Claude binary through
the same launcher. The launcher starts an ephemeral loopback listener for that
Claude process and adds the selected account's model prefix before forwarding
requests to the existing proxy. It streams replies and forwards errors without
trying a different account. The listener closes when Claude exits.

The launcher sends `x-should-retry: false` so Claude Code can stop retrying
when CLIProxy returns HTTP 429 without `Retry-After` and a JSON body of at
most 64 KiB reports a cooldown reset more than 180 seconds away. Shorter
cooldowns keep Claude Code's normal retries, which absorb waits of up to about
three minutes; CLIProxy itself waits up to 75 seconds before it answers.

The launcher accepts only `POST /v1/messages`, `POST /v1/messages/count_tokens`,
and `GET /v1/models`. Message requests require an `application/json` body.
Unsupported routes are rejected before they reach the shared account pool.

### Configure a shared pool profile

Run `configure_claude_pool.mjs` on the T3 host. It uses the running server's
settings API, stores the proxy key in T3's secret store, and revokes its
temporary configuration session. It preserves existing profiles and labels
the native login explicitly. An existing pool profile can be updated by
running the command again with a new backup directory.

On the Mac, new profiles use the launcher under the M5 `bundle_root` in
[`fleet/hosts.json`](fleet/hosts.json). Follow the
[Mac ops bundle cutover](FLEET.md#mac-ops-bundle-cutover) before creating a Mac
pool profile. A rerun keeps the profile's saved absolute launcher path.
On Will, new profiles use the launcher next to the configuration script.

```sh
node ops/configure_claude_pool.mjs \
  --base-dir <T3-base-directory> \
  --profile-id claude_cliproxy \
  --label 'Claude - CLIProxy pool (Will primary)' \
  --upstream <proxy-origin> \
  --claude-binary <absolute-Claude-binary> \
  --api-key-file <private-file-containing-only-the-proxy-key> \
  --backup-dir <new-private-backup-directory>
```

The key file must have mode `0600`. Delete that temporary file after setup.
The backup contains redacted settings before and after the change. The tool
uses the installed T3 runtime and its `undici` package. It requires
orchestration protocol 2. It does not restart T3 or either proxy.

On the Mac, configure `claude_cliproxy` for Will and
`claude_cliproxy_mac` for the local proxy. On Will, use its own loopback
proxy. Pass `--fallback <origin>` to give a pool profile a second host. The
tool rewrites the profile's whole environment, so pass `--fallback` again on
every rerun or the fallback is removed. A rerun clears a pool `launchArgs` value that equals
the direct profile's (an inherited `--chrome`); if the direct profile's
arguments changed after a pool copied them, clear the pool's value once by
hand in T3 settings. No route can produce a reply while
every eligible account is at its upstream limit.

To roll back, use `server.updateSettings` to remove only the added profile
IDs and restore the prior native display name from the backup. Preserve
later edits to other settings. Restore the previous launcher from the host's
private deployment backup after confirming no task-owned client uses it.

### Host failover for the shared pool

`CLIPROXY_FALLBACK_URL` names a second CLIProxy origin for a shared-pool
profile. On the Mac, `claude_cliproxy` uses it for Will-to-Mac failover,
and `codex_cliproxy` has used it for session-start failover since November 18, and `codex_kimi_mac` since November 21 (see [Codex failover](#codex-failover)).
The Claude launcher refuses it on a named account route, because a pinned
account must never move to another host. Without the variable, the Claude
launcher keeps the default connection agent and starts no timers or probes.

With the variable set, the launcher:

- Gives each upstream connection 3 seconds to connect
  (`CLIPROXY_CONNECT_TIMEOUT_MS`, 100 to 60000). No timer ends a client
  request after its connection exists; only health probes are bounded after
  connect.
- Checks a host with `GET /healthz`, which must return 200 with
  `{"status":"ok"}` within 3 seconds. It checks the primary at startup.
- Replays any request on the fallback when the primary refused it, could not
  be resolved, or did not connect in time. Nothing reached the primary.
- Replays any request on the fallback when the primary answers 5xx with a dial
  error: CLIProxy's last attempt could not connect to its upstream. An earlier
  attempt in the same retry round can still have reached the provider if
  egress failed in the middle of it, so in that moment a message can run
  twice. Claude Code would usually resend the message after that 5xx
  anyway, and the replay sends that retry to the host that can serve it; it
  adds a run only when Claude Code had no retries left. New requests
  then stay on the fallback for 120 seconds. Requests that hit the same
  outage together share that hold; a repeat after it ends doubles the next
  hold, up to 600 seconds. A 2xx or 3xx from the primary returns the next
  hold to 120 seconds without ending one that is running.
- Passes 401, 403, 429, 529 and other 5xx responses through unchanged. Both
  hosts hold the same accounts, so the fallback would answer the same way.
- Probes the host once when a connection closes with no response bytes.
  `count_tokens` and the model list replay on the other host. A message
  request gets a retryable 502 (`x-should-retry: true`) instead, because the
  primary may already be generating; Claude Code's retry takes the fallback
  if the probe failed.
- Destroys the client response, without replay, when a stream breaks after
  it started.
- Probes each host with open requests every 20 seconds. Three failed probes of
  the primary in a row take it out of service for new requests. An open
  request on either host is ended only after three failed probes of its host
  during which it received no bytes, counting only probes it was open for a
  whole interval before, so a stream that is still delivering is never cut.
- Returns the primary to service after two passing probes 15 seconds apart,
  and no sooner than 30 seconds after it left.
- Fails over at most once per request. A request that starts on the fallback
  while the primary is out of service tries the primary once if the fallback
  cannot be reached. A request that has already moved from the primary gets a
  502.

Every response from a CLIProxy host carries `X-CLIProxy-Host: primary` or
`fallback`. The launcher's own 502s after a failed attempt carry it too,
naming the host last tried; its 400, 404 and 415 rejections do not. A launcher
without `CLIPROXY_FALLBACK_URL` sends no such header. Host
transitions are appended to `ops/runtime/fleet/failover.jsonl` (ignored by git;
`CLIPROXY_FAILOVER_LOG` overrides the path) as one JSON line each, with no
request bodies, URLs or keys.

Confirmed Claude and Codex fallback starts have separate, UTC-dated files in
the same runtime directory. Changing a decision log path leaves the start
files in that directory. For a drill that needs separate start files, set
`CLIPROXY_FAILOVER_STARTS_LOG` or `CLIPROXY_CODEX_FAILOVER_STARTS_LOG` to the same
absolute base path in the launcher and the monitor. The launcher adds a UTC
date suffix. The monitor also reads the undated file at that base path.

Turn failover on or off for one pool profile with `set_pool_fallback.mjs`.
It changes only `CLIPROXY_BASE_URL` and `CLIPROXY_FALLBACK_URL`. T3 returns
the profile's key redacted, so the tool stores the key passed on stdin again
as a sensitive variable. That key must be the client key the profile already
uses. Before it opens a T3 session, the tool sends `GET /v1/models` with the
key to the primary and, when `--fallback` is given, to the fallback, and
stops unless each returns HTTP 200. Pass `--no-key-check` to skip that check,
for example while one host is down. The tool keeps private before and after
settings (mode `0600`) in the backup directory. They hold no value for the
key or any sensitive variable: T3 returns those empty, and the tool replaces
any it did not with `<redacted>`. To restore, rerun the tool with the
previous URLs and the key. It also checks that the profile's
`config` block and every other profile are unchanged. Its report lists only
an allowlisted set of variables, with tailnet names masked; the key is never
printed. New sessions use the change; running sessions keep their launch
environment until they end.

```sh
node ops/set_pool_fallback.mjs --base-dir ~/.t3 --profile-id claude_cliproxy \
  --primary <primary-origin> --fallback http://127.0.0.1:8317 \
  --backup-dir <new-private-backup-directory> < <private-key-file>
node ops/set_pool_fallback.mjs --base-dir ~/.t3 --profile-id claude_cliproxy \
  --primary <primary-origin> --no-fallback \
  --backup-dir <new-private-backup-directory> < <private-key-file>
```

To check failover end to end without touching T3, run the drill. It starts
the launcher once per primary with a stub in place of Claude Code, sends one
`count_tokens` request, and prints one JSON line per primary with the status,
the answering host and the transitions. The key comes from
`~/.local/bin/cliproxy-codex-token`. When `CLIPROXY_DRILL_KEY` is set, its
value is used as the key instead, and `--key-command <path>` overrides both.
The key is never printed.

A closed port, an unresolvable name and a blackholed address should all
answer from the fallback. A closed port and an unresolvable name answered in
under 0.5 seconds on November 18. An address that silently drops SYNs
answers from the fallback after about 3.4 seconds, because the launcher's
3-second startup health probe must fail first. Will's tailnet name should answer from the primary.

```sh
node ops/claude_failover_drill.mjs --primary http://127.0.0.1:1 \
  --primary http://will.invalid:8317 \
  --primary http://<address-that-drops-SYNs>:8317 \
  --primary <primary-origin>
```

Exit 0 means only that every run returned 200. It does not say which side
answered, so check each line's `host` (`primary` or `fallback`) against the
expectation above. Exit 1 means at least one run did not return 200 or the
drill could not run, for example because the key command failed. Exit 2
means a usage error, such as no `--primary`. On `SIGINT`, `SIGTERM`,
`SIGHUP` or `SIGQUIT` the drill stops the running launcher and its stub, removes its
temporary directory, and exits with 128 plus the signal number.

On `SIGTERM`, `SIGINT`, or `SIGHUP`, the launcher closes its listener and
connections, then forwards the signal to its child. If the child has not exited
after five seconds, the launcher terminates that child with `SIGKILL`.

Give each Claude auth file a unique `prefix` through the management API. The
local iCloud and Gmail accounts use `t3-icloud` and `t3-gmail`. Keep
`force-model-prefix` false so existing applications can continue using the
unprefixed shared pool.

Add one T3 Claude provider instance per account, with this launcher's absolute
path as its binary. Set these instance environment variables:

| Variable | Value |
| --- | --- |
| `CLIPROXY_ACCOUNT_PREFIX` | The account's unique prefix |
| `CLIPROXY_BASE_URL` | The existing proxy origin |
| `CLIPROXY_CLAUDE_BINARY` | Absolute path to the real Claude executable |
| `ANTHROPIC_API_KEY` | Proxy API key, stored as a sensitive T3 variable |
| `ANTHROPIC_AUTH_TOKEN` | Empty |
| `CLAUDE_CODE_OAUTH_TOKEN` | Empty |

Use the same Claude config directory for both entries to keep them compatible
with existing Claude threads. Choose the named account entry in T3's model
picker. A selected account's cooldown is returned to that chat; choosing another
account is a manual action. The launcher's model list only includes its chosen
account, with ordinary model names. Give subagents the same provider entry to
keep their requests on that account too.

Apply T3 provider changes through its settings UI or `server.updateSettings`
API. Do not edit the running instance's database or settings file directly.
The launcher needs Node.js on the provider process's PATH and has no additional
package dependencies. No separate long-running service or fixed port is needed.

Verify the launcher with
`node --test ops/claude_account_launcher.test.mjs ops/claude_account_launcher_process.test.mjs ops/claude_account_failover.test.mjs ops/claude_failover_drill.test.mjs ops/set_pool_fallback.test.mjs ops/configure_claude_pool.test.mjs`.
For live verification, check a streamed response through the chosen account and
an unavailable account's error. The `X-CPA-TRACE-ID` header identifies which
proxy auth entry served the response. To undo this setup, remove the two T3
provider entries through Settings, then clear their auth-file prefixes; existing
unprefixed clients continue to use the shared pool.

## Codex failover

On the Mac, the Will-primary `codex_cliproxy` profile has used session-start
failover since the approved rollout on November 18, after the Mac bundle cutover.
To enable it again after a rollback, set:

| Profile field | Value |
| --- | --- |
| `config.binaryPath` | `/Users/rever/cliproxy-live/ops/codex_fallback_launcher.mjs` (enable only after the Mac bundle cutover) |
| Profile environment `CLIPROXY_FALLBACK_URL` | `http://127.0.0.1:8317` |
| Profile environment `CODEX_REAL_BINARY` | `/opt/homebrew/bin/codex` |

Keep the existing launch arguments and auth command, including the
`-c` argument followed by the single string
`model_providers.cliproxy.base_url="http://will.<tailnet>.ts.net:8317/v1"`.
The executable needs Node.js on T3's PATH and
`claude_account_launcher.mjs` beside it for the shared health probe.

The launcher probes both hosts in parallel. A host passes if a fresh
connection to `GET /healthz` returns HTTP 200 with JSON `{"status":"ok"}`.
The probes share a startup budget of about three seconds. Will wins if
healthy, and the launcher cancels any pending Mac probe. If Will fails and
the Mac passes, only the base URL changes, to `http://127.0.0.1:8317/v1`.
If both fail, Codex starts with its original arguments so it can report
its usual connection error. A running session stays on its selected host
until its Codex process ends.

Each invocation with the fallback variable and a config override decides
and logs independently. This includes sessions, provider status probes,
and `exec` and `mcp` helpers. The launcher skips both probing and logging
when the fallback variable is absent or the invocation has no config
overrides, as with `--version`. Each decision appends one JSON line to
`ops/runtime/fleet/codex-failover.jsonl` under the instance root (the
launcher's checkout, or `/Users/rever/cliproxy` when it runs from the Mac
bundle), or to the file selected by `CLIPROXY_CODEX_FAILOVER_LOG`. Records contain the
timestamp, process ID, subcommand (`app-server`, `exec`, `mcp`, or `none`
when there is no recognized subcommand), selected route, and reason.
The log omits URLs, hostnames, and credentials. If the launcher cannot
identify a single supported base URL, the fallback URL is invalid, or the
probe module cannot load, it keeps the original arguments and records
`invalid_configuration`.

The launcher rewrites only a quoted URL assigned directly to the bare key
`model_providers.cliproxy.base_url`. Quoted key paths and whole provider
table overrides count when checking for ambiguity and pass through unchanged.

See the [fleet runbook](FLEET.md#enable-or-roll-back-codex-failover) for the
rollout, closed-port drill and rollback.

## Recovery behavior

`com.rever.cliproxy-watchdog` runs at login and every 120 seconds. While
`ops/runtime/fleet/mac-paused.json` exists under the Mac instance root, the
watchdog skips every check and recovery action. The marker stays in place
until `mac resume` confirms the Docker engine is up. A cycle that starts while
`mac pause` or `mac resume` holds the transition lock is skipped. See
[Quitting Docker on the Mac](FLEET.md#quitting-docker-on-the-mac).

During normal operation the watchdog performs these checks in order:

1. A direct HTTP `GET /_ping` on the configured Docker Unix socket must return
   `200` and `OK`. The socket timeout is three seconds. This does not start the
   Docker CLI or its plugins.
2. `curl -fsS --max-time 3 http://127.0.0.1:8317/healthz` must succeed.
3. From inside `cli-proxy-api`, Docker DNS and a verified TLS handshake must work for `chatgpt.com`, `platform.claude.com`, and `auth.kimi.com`.
4. OAuth metadata and the latest refresh outcome are summarized without reading token values into output. Warnings (for example `expires_soon`) are logged but do not fail the job; only critical auth failures exit non-zero, so launchd keeps running recovery on schedule.

Recovery is deliberately narrow:

- Docker socket and CLIProxy health must both fail on three consecutive runs
  before Desktop recovery is considered. Either recovering clears the count,
  and failures more than five minutes apart do not accumulate. Both checks
  are repeated immediately before `docker desktop stop --force --timeout 30`
  and `docker desktop start --detach`. Recovery polls the socket for up to two
  minutes.
- While any Docker lease is live or unreadable, the watchdog never stops Docker
  Desktop. It starts Desktop only when `docker desktop status` reports
  `stopped`, and container-level recovery of `cli-proxy-api` still runs.
- Healthy engine but dead CLIProxy port: try guarded Compose repair from the
  instance root. If the activation receipt is missing or the inputs have
  changed, try starting the existing container.
- Total container DNS failure twice in a row: restart only `cli-proxy-api`.
  Persistent DNS failure is logged for investigation. CLI execution errors
  and timeouts are reported separately and do not justify a container or
  Desktop restart. Desktop recovery requires the repeated socket and service
  failures above.

Desktop restarts are limited to once per 30 minutes by default, Compose
repairs once per 2 minutes, and container restarts once per 2 minutes. The
state file is `ops/runtime/state.json`. `--check-only` does not change that
state or perform recovery actions. The watchdog log rotates at 1 MB with
three backups and records bounded socket failure diagnostics and completed
checks.

Socket discovery honors `CLIPROXY_DOCKER_SOCKET`, then Docker's
`DOCKER_CONTEXT`/`DOCKER_HOST` selection and active context metadata under
`DOCKER_CONFIG` (default `~/.docker`). The default context uses
`/var/run/docker.sock`. Remote Docker endpoints are rejected because this job
recovers the local Desktop installation. A socket override must point to the
same engine used by the configured Docker CLI. The September 7 false-restart
diagnosis and validation are recorded in `RECOVERY-2026-09-07.md`.

The Mac's Compose guard requires the running container and Compose inputs
to match the approved activation receipt before running `compose up`. The
[Mac ops bundle cutover](FLEET.md#mac-ops-bundle-cutover) covers recording
that receipt and using `ops/runtime/watchdog.pause` before an approved Compose
activation. That maintenance pause suppresses repairs for up to 30 minutes
while checks continue. Remove the pause file after checking the refreshed
receipt.

Factory reset, Docker volume deletion, and deleting `Docker.raw` are never watchdog actions.

`com.rever.cliproxy-log-archive` runs at login and every 300 seconds with
`--prune`. It considers `.log` and `.log.gz` files at least one hour old.
It copies each one to Storage and verifies the copy. It can retire single-link
request logs with the `-closed--` marker and closed Lumberjack rotations once
a committed encrypted backup part on Innie holds the same bytes. The backup
normally follows 1.5 to 2.5 days later. Legacy requests and `incomplete-*.log`
captures remain on the Mac. The active `main.log` stays local. When Storage is
not mounted, the job copies and removes nothing. When Innie is not mounted, it
still copies but removes nothing.


Before promoting the closed-log producer on the Mac, verify the running
instance with `python3 ops/verify_fleet_instance.py --require-unlimited-request-logs`
before and after activation. It requires full request logging and zero for
both loaded producer deletion limits, `error-logs-max-files` and
`logs-max-total-size-mb`. Ship the marker-aware archive bundle
under its own approval before allowing automatic source retirement during the
transition. Before promotion, record the disposition of the legacy Mac log
backlog. On the Mac Docker log bind mount, run an isolated probe for file sync,
directory sync and hard-link publication. Record p50 and p99 request log
finalization latency for buffered and streaming fixtures on that same mount.

The server allows up to five seconds for HTTP handlers, Responses WebSocket
sessions and their log finalizers to drain on shutdown. Before a recreate,
coordinate with clients and check for active SSE streams and Responses
WebSocket sessions. The container stop grace must exceed the application drain.
An interrupted stream or Responses WebSocket that finalizes writes an
`incomplete-*.log` file. A forced exit can leave request and response spools
named with a shared capture ID. Preserve them for inspection. The scheduled
archive covers `.log` and `.log.gz` files.

After restart, GET `/healthz` includes `request_log_recovery` when the logger
finds retained spools or unresolved stages, or cannot read the log directory.
Its `retained_spools_at_startup` and `unresolved_stages_at_startup` values
are counts from startup. When `scan_failed_at_startup` is true, the counts
are unavailable. Use the startup warnings to locate the directory and
preserved stages on disk. The response also includes
`request_log_failures` when this process sees a finalization failure. The
warning includes the request's HTTP status.

## Install and inspect

For the log archiver, follow [Install or resume the log archive job](#install-or-resume-the-log-archive-job).
The [Mac ops bundle cutover](FLEET.md#mac-ops-bundle-cutover) records the first
installation of the bundled jobs. The fleet monitor's LaunchAgent,
`com.rever.cliproxy-fleet-monitor`, installs with the block in
[Install or resume on the Mac](FLEET.md#install-or-resume-on-the-mac) and logs to
`~/Library/Logs/cliproxy-fleet-monitor.log`. Inspect the installed jobs and their
logs from the instance checkout.

```bash
cd /Users/rever/cliproxy
launchctl print gui/$(id -u)/com.rever.cliproxy-watchdog
launchctl print gui/$(id -u)/com.rever.cliproxy-log-archive
launchctl print gui/$(id -u)/com.rever.cliproxy-fleet-monitor
tail -n 100 ops/runtime/watchdog.log
tail -n 100 ops/runtime/archive.log
tail -n 100 ~/Library/Logs/cliproxy-fleet-monitor.log
```

Run the infrastructure checks without recovery actions or auth gating:

```bash
python3 ops/cliproxy_watchdog.py --check-only --skip-auth --verbose
python3 ops/archive_logs.py --check-only --verbose
```

Run the full test suite and validate the launchd property list:

```bash
python3 -m unittest -v \
  ops.test_auth_health \
  ops.test_archive_logs \
  ops.test_cliproxy_watchdog \
  ops.test_launchd_plist
plutil -lint \
  ops/com.rever.cliproxy-watchdog.plist \
  ops/com.rever.cliproxy-log-archive.plist
```

A controlled container-recovery drill is:

```bash
docker stop cli-proxy-api
launchctl kickstart -k gui/$(id -u)/com.rever.cliproxy-watchdog
curl -fsS --max-time 3 http://127.0.0.1:8317/healthz
docker inspect cli-proxy-api --format '{{.State.Status}} {{.State.Health.Status}}'
```

Announce a controlled engine-recovery drill in the coordination notes at
`/Users/rever/omxlapi/out/coordination/THREADS.md`. Run the lease check and the
stop while holding the Mac transition lock, so no thread can acquire a lease
between them (`mac lease acquire`, `renew` and `release` wait at most 30 seconds
for that lock, then refuse). The block stops before touching Docker if any lease
record exists, live, expired or of unknown owner. Before rolling back to a bundle
whose watchdog predates leases, follow the lease and restart policy steps under
Mac rollback safety in [Mac ops bundle cutover](FLEET.md#mac-ops-bundle-cutover).

```bash
/usr/bin/lockf -k -t 30 "$HOME/cliproxy/ops/runtime/fleet/mac-transition.lock" /bin/zsh -s <<'EOF'
set -e
python3 ~/cliproxy-live/ops/fleetctl.py mac lease list
/usr/bin/python3 -I - <<'PY'
import sys
from pathlib import Path
sys.path.insert(0, str(Path.home() / "cliproxy-live/ops"))
import fleet_mac
sys.exit(1 if fleet_mac.read_leases(Path.home() / "cliproxy") else 0)
PY
docker desktop stop --force --timeout 30
EOF
```

After the lock is released, start the watchdog's recovery. It takes the same
lock, so it skips its cycle while the block above holds it.

```bash
launchctl kickstart -k gui/$(id -u)/com.rever.cliproxy-watchdog
```

Then poll `docker info`, healthz, and the container health. This briefly interrupts every local Docker workload, so do it only as an intentional maintenance test.

## OAuth health and reauthentication

The reporter prints only provider, email when present, expiry, disabled state, refresh result, file name, and permissions:

```bash
cd /Users/rever/cliproxy
python3 ops/auth_health.py
```

It alerts on `disabled`, expired or long-lived tokens within 3 days of expiry, repeated refresh failures, `invalid_grant`, and 401/403-style grant failures. Kimi access tokens are intentionally short-lived; a recent successful refresh is reported as `short_lived_auto_refresh_ok` instead of a false alarm.

### Claude

Use the supported callback flow from the running container:

```bash
docker exec -it cli-proxy-api \
  /CLIProxyAPI/CLIProxyAPI \
  -config /CLIProxyAPI/config.yaml \
  -claude-login \
  -no-browser
```

The command prints an authorization URL and waits up to 5 minutes. Open that URL manually; do not have automation preview or fetch it. When the browser and login process run on the same host, the callback to `http://localhost:54545/callback` reaches the login process through the existing loopback-only Compose port. A successful login saves the matching credential under `auths/` with mode `0600`.

Do not restart CLIProxy while testing or waiting on a token refresh. Claude refresh tokens rotate; killing the process after the provider consumes the old token but before CLIProxy saves the response can strand the old token on disk.

#### Recover a Claude login on Will from the Mac

Use the management API on Will through SSH. Preserve the existing credential's
prefix and account identity. Keep rotating tokens local to each proxy instance.

1. Create a targeted session with `POST /v8/management/oauth/auth-url`. Set
   `provider` to `claude` and `name` to the existing credential filename. Set
   `verify` to `true` and `verify_model` to the exact model you need to restore.
   Retain the returned `state` privately. Have Andrew open the authorization
   URL and approve the intended account.
2. Ensure the completed callback reaches Will. With `is_webui: true`, the callback
   forwarder redirects the browser to `127.0.0.1:8317/anthropic/callback`. On the
   Mac, that address belongs to the Mac proxy. Forwarding port `54545` alone
   does not correct this second hop. The legacy callback page displays
   "Authentication successful" even when that instance has no matching session.
3. If the callback landed on the Mac, submit its response to Will with
   `POST /v8/management/oauth/callback`. Put `provider: claude`, the exact session
   `state`, and the returned `code` in the request body. Keep the code out of
   logs. Do not reopen the authorization URL or copy credentials between hosts.
4. Poll `GET /v8/management/oauth/status?state=...` on Will. Confirm `saved`,
   `adopted`, and `inference_verified` are `true`. Then call
   `POST /v8/management/credentials/refresh` with the same credential `name`.
   Confirm `renewal_verified: true`, `status: active`, `unavailable: false`, and
   no `refresh_error`. Check that the saved file still has mode `0600`.

The targeted session expires after five minutes. If the session has expired,
create a new one. Verify recovery on Will before resuming the affected T3 chat.

### Kimi

Kimi currently refreshes automatically. Only reauthenticate after the reporter shows a real post-network refresh failure:

```bash
docker exec -it cli-proxy-api \
  /CLIProxyAPI/CLIProxyAPI \
  -config /CLIProxyAPI/config.yaml \
  -kimi-login \
  -no-browser
```

Visit the printed device URL and enter the printed code. Do not preview the one-time URL with automation.

### Codex

Do not reauthenticate a Codex account merely because Docker or 8317 failed. A real post-recovery OpenAI/Codex 401 or `invalid_grant` for that auth file is required. If proven, use the supported device flow:

```bash
docker exec -it cli-proxy-api \
  /CLIProxyAPI/CLIProxyAPI \
  -config /CLIProxyAPI/config.yaml \
  -codex-device-login \
  -no-browser
```

## Claude usage resets

`claude_usage_resets.py` reads each Claude account's weekly and per-model
limits, plus its Anthropic reset grants. It can also watch a limit or redeem a
grant. Every request goes through a proxy's management API, so tokens never
leave CLIProxy. `status` and `watch` are read-only and ask Will first over SSH,
falling back to the local proxy only when Will is unreachable. `claim` consumes
a grant, runs only on the host it names, and needs Andrew's approval for that
account and grant.

```sh
python3 ops/claude_usage_resets.py status
python3 ops/claude_usage_resets.py watch --account <email> --limit Fable --threshold 99 --notify
python3 ops/claude_usage_resets.py claim --host will --account <email> --grant <grant-id> --dry-run
python3 -m unittest -v ops.test_claude_usage_resets
```

[`CLAUDE_USAGE_RESETS.md`](CLAUDE_USAGE_RESETS.md) documents the endpoints, the
claim request copied from Claude Code, and the 2026-11-11 Fable reset record.

## Log retention

`config.yaml` deliberately sets `logs-max-total-size-mb: 0`, disabling CLIProxy's delete-based cleaner. Do not set a positive cap: the cleaner deletes immediately on config reload and cannot verify an archive first.

The durable archive is:

```text
/Volumes/Storage/backups/llm-logs/cliproxy/m5/live/
```

Andrew chose Storage on November 25, 2026. It is an APFS volume on a 4 TB external USB disk, which supports the hard links the archive needs. It shares that disk's space with the T9 volume: on November 25 the container had 348 GB unallocated before the Innie copy, about 126 GB after it. The archive previously grew 18 to 41 GB a day on Innie. The Storage archive continues to grow as it receives logs. Pruning Mac copies frees space on the Mac, so track Storage capacity separately. Check `diskutil info /Volumes/Storage` (Container Free Space); `df` overstates the free space on a shared container. From November 18 to 25 the archive was on Innie (`/Volumes/Innie/backups/llm-logs/cliproxy/m5/live/`). Its copies are moved to Storage and verified with `shasum -a 256 --strict -c SHA256SUMS` before the Storage job is installed and before Innie is cleaned up. Until November 18 the archive was `/Users/rever/Volumes/TheCloud/backups/llm-logs/cliproxy/m5/live/`. That NAS share filled up (0 bytes free), so no log was archived or pruned and the Mac data volume fell to about 6 GiB free. Logs archived before that date stay on TheCloud. To switch destinations, update in one PR the two archive variables in `ops/com.rever.cliproxy-log-archive.plist` and `ops/test_launchd_plist.py`, the defaults in `ops/archive_logs.py`, and `mount=` in the repair procedure below, then follow the installation steps below. Copy the old archive with its `SHA256SUMS` before installing the new plist, and never copy `SHA256SUMS` over again once the new job runs: that would drop the lines it appended.

Closed logs are grouped by UTC modification date under `requests/YYYY/MM/DD/`.
Each new copy is SHA-256 verified and recorded in the append-only `SHA256SUMS`
manifest. The command keeps local copies by default. `--archive-only` explicitly
selects that mode, and `--prune` explicitly allows deletion after verification.
The flags are mutually exclusive. The scheduled job passes `--prune`. Andrew
chose on November 29, 2026 to remove each Mac copy only while two other copies
remain: the Storage copy and the [encrypted backup](#encrypted-backup-of-the-archive)
on Innie. From November 22 the job ran `--archive-only`, and by November 28
`~/cliproxy/logs` had grown to 25.4 GiB.

Every run copies each eligible log at least an hour old
(`CLIPROXY_LOG_MIN_AGE_SECONDS`, 3600) as before. A prune run then deletes a
Mac copy only after all of these hold:

- the source has one link and its name identifies a published `-closed--`
  request log or a closed Lumberjack `main-<timestamp>.log` rotation;
- the archive root and `SHA256SUMS` already exist on the mounted volume (a prune
  run never creates them, so a different disk mounted as Storage is refused);
- the run creates each archive folder level itself and refuses symlinks, so no
  copy or folder can end up outside the archive root;
- the file and its Storage copy hash to the same SHA-256 in this run, and the
  copy is recorded in `SHA256SUMS`;
- an Innie part has a restore receipt created by `backup_log_archive.py --verify`.
  It binds the part name and ciphertext SHA-256 to every path and SHA-256
  recovered from the decrypted archive. A checksum marker, member list, or
  older count-only `.verified` record by itself cannot authorize a prune.
  The job reads the backup from `CLIPROXY_LOG_BACKUP_ROOT` on the mounted
  `CLIPROXY_LOG_BACKUP_MOUNT`;
- in this run, the ciphertext hashes to both the publication marker and
  the restore receipt, and the current member list matches the receipt.
  The selected part's files are checked again for changes before each unlink;
- every copy about to lose its Mac twin, its folders and `SHA256SUMS` are
  flushed with `F_FULLFSYNC`, which empties the USB drive's write cache, and so
  are the ciphertext, member list, marker, restore receipt and backup
  folder on Innie's SD card. A failing `F_FULLFSYNC`, or a part that has gone
  since it was read, keeps the Mac copy; the run never falls back to plain
  `fsync`.

An eligible closed log stays on the Mac until the backup has packed it and
an operator has verified that part with the recovery key. Packing happens at
04:30 after the log's UTC day and the following day have ended, about 1.5 to
2.5 days. Verification and the next prune pass can add time. The scheduled
pass selects one part before rereading the Mac and Storage copies. Unchanged
logs waiting for other parts continue through the archive index. Before
rehashing the selected logs, a run flushes the Storage archive and the Innie
backup folder once. If either disk refuses `F_FULLFSYNC`, every log goes
through the index and nothing is removed. Files that reach a day after its
first backup part wait for the next part.

Each scheduled pass reads at most one eligible ciphertext and remembers its
position for the next pass, including after a failed part. If the cursor cannot
be saved, the job reports a failure and uses the current five-minute timer
interval to select one part. A staged source
with multiple links does not trigger a read. A damaged part can delay its own
logs, while later passes continue with independent eligible parts. A single
large part can still take longer than the five-minute timer. Its bytes are
checked again whenever a pass needs them to retire a source.

The run counts a failure and keeps every Mac copy when Storage is unmounted or
read-only, the `SHA256SUMS` tail is malformed, the archive root or manifest is
missing, an initial root flush fails, or Innie is unmounted or its backup root missing or
unreadable. When Storage is full, logs not yet copied stay, while logs already
on Storage and in a verified backup part can still be removed. Check `failures=`
in `ops/runtime/archive.log` when `~/cliproxy/logs` starts growing. A log
without a restore receipt waits without counting as a failure.

On macOS the job records `container_free_bytes` using `diskutil` for the mounted
archive. It warns in `archive.log` below 41 GB, the high end of the observed
daily archive growth, and sends a warning to the system log when the APFS
container has zero free bytes. The fleet monitor texts after two consecutive
ticks see low capacity and rearms after two healthy ticks. It
uses observations at most 15 minutes old and retries only a confirmed
delivery failure. The archive continues to grow as it receives
logs. Check `diskutil info /Volumes/Storage` for current Container Free Space.
Read older logs
under `/Volumes/Storage/backups/llm-logs/cliproxy/m5/live/requests/YYYY/MM/DD/`.
Both modes keep a verification index in
`ops/runtime/archive-index.json` under the instance root. A log about to be
removed is always hashed again instead. The job counts a
file as `skipped_by_index` when the source and archive metadata still match,
and `SHA256SUMS` has the recorded inode and is at least as long as recorded.
Device numbers assigned during attachment are excluded from the index.
A missing or corrupt index or a missing, replaced, or
shortened manifest triggers fresh verification. The first index miss in a
run reads the full manifest. A run with only index hits checks metadata and
the manifest's final byte. The job reports an unterminated tail as a failure
and completes it with a newline only when the record names a regular archive
file with a matching SHA-256. A malformed tail blocks index hits and new
archive records until the manifest is repaired.
Publishing a new archive copy requires hard-link support on the archive
filesystem so competing writers can preserve both copies. Archive failures
are reported in `ops/runtime/archive.log`.

### Encrypted backup of the archive

`com.rever.cliproxy-log-backup` runs `ops/backup_log_archive.py` daily at 04:30. It keeps a second, encrypted copy of the archive on Innie at `/Volumes/Innie/backups/llm-logs-encrypted/cliproxy/m5/`. Andrew chose this on November 25, 2026: a copy for recovery on Innie, encrypted, kept forever. Will's OpenObserve provides redacted search separately.

The separate M5 OpenObserve sweeper still needs its first restore drill.
With approval, put the Storage job in archive-only mode for the entire
first batch and Will restore drill, then restore its scheduled prune mode.
Use the shipped archive helper on the Mac to hold scheduled pruning without
editing the LaunchAgent plist. Check that the command succeeds and the hold
file exists before selecting the first batch. If the archive job owns the
lock, wait for that run to finish and retry the hold command.

```sh
cd /Users/rever/cliproxy
CLIPROXY_ROOT="$PWD" /opt/homebrew/bin/python3 /Users/rever/cliproxy-live/ops/archive_logs.py --hold-prune --verbose &&
  test -f ops/runtime/archive-prune.hold
```

The hold has no time limit. After the drill and with approval, confirm
ownership is enabled on both volumes and both CLIProxy roots belong to
`rever` with mode `0700`. Then run the same command with
`--resume-prune --verbose` and confirm the hold file is gone.
Keep the sweeper archive-only. The Storage job owns source retirement under
the two-copy rule. Before ongoing sweeper use, verify it can complete ingest
without relying on Mac files already eligible for Storage pruning.

- **One part per finished UTC day.** The job reads `SHA256SUMS`, skips the current and previous UTC day because the archiver may still add to them, and packs each older day's files that no committed part holds yet. It tars, compresses with zstd and encrypts with age to the public recipient in the plist. Later arrivals for a day go into the next part.
- **Checked while packing.** Each file's SHA-256 must match its manifest record, and the file must not change while it is read. Otherwise that day's part is not committed and is logged as a failure. Later days still run, and the run exits 1 at the end.
- **Committed last, never replaced.** A part is `<day>.partNN.tar.zst.age`, then `.members`, then `.sha256`, which holds the ciphertext digest. Files are created exclusively and published with a hard link, so an existing name is never replaced, and each step is flushed to the card first. A part counts only when all three files exist. A failed attempt removes only the unfinished files it created. Once its `.sha256` is linked a part stays, even if a later step fails or the run is interrupted, because the archive job may already have removed Mac copies on its strength. The log then says the part is committed, or may be committed when its marker cannot be checked, but finishing it failed. A marker that cannot be checked counts as linked. A run killed outright leaves its `.partial` files; the next run skips that part number, and they can be removed while no backup run holds the lock. Committed parts are never deleted.
- **Free space.** A part is refused unless the card has its uncompressed size plus 2 GiB free. Messages from age and zstd go to the log.
- **Key.** The recipient is the public half of the age key the OpenObserve backup work made on November 24. Its private half has a passphrase-protected recovery copy on Will, and a copy on this Mac. The daily job never reads the private key.
- **What stays readable.** The `.members` lists and `.sha256` markers are not encrypted, so file names and plaintext SHA-256 values are visible on Innie. That lets `--check`, restores and later runs work without the private key.
- **Lock and logs.** The lock file `.backup.lock` lives in the backup folder, so runs from any checkout exclude each other. Runs log to `ops/runtime/log-backup.log` under the instance root. A successful backup run writes `ops/runtime/log-backup-last-success`.

Check every ciphertext against its `.sha256` without a key, or decrypt and
check every member with the designated recovery key. `--verify` publishes a
`.verified.json` receipt after a successful decrypt and hash comparison.
The receipt records the part name, the ciphertext hash and every recovered
member's path and hash. Older `.verified` files are retained as audit history.
Neither the scheduled backup job nor the prune job uses the private key.

Receipts protect against backup bugs and accidental corruption. They are
unsigned and trust the local `rever` account. A process running as `rever` or
root can forge a receipt or alter the archive files. The Mac requires ownership
enforcement on both Storage and Innie and `rever`-owned CLIProxy archive and
backup roots with mode `0700` before prune is resumed. Prune stays off until the
reviewed release is installed and Andrew approves its activation.

```sh
python3 ops/backup_log_archive.py --check --verbose
python3 ops/backup_log_archive.py --verify --identity <age identity file> --verbose
```

Use `--day YYYY-MM-DD` to limit verification to a closed UTC day. Both health
commands report known publications with missing markers or companions. Storage
keeps a restore inventory alongside the archive so both commands can also
detect an entire verified part missing from Innie. Verify surviving older
parts to seed this inventory. Parts already missing before the inventory was
created require a separate records check. A damaged part is reported as
recovered only after other intact restore-verified parts cover every path and
hash in its original receipt. When neither copy of that receipt is readable,
the health check keeps reporting the part for investigation.

The nightly job caches a ciphertext file's identity after verifying a changed
file, so a byte-identical restore needs only one fresh read for deduplication.
Prune still hashes the selected ciphertext afresh.

**Restore a file.** Find its part, then decrypt and extract only that path:

```sh
cd /Volumes/Innie/backups/llm-logs-encrypted/cliproxy/m5
rg -l '<log file name>' *.members
age -d -i <age identity file> <day>.partNN.tar.zst.age | zstd -dc | tar -xf - requests/YYYY/MM/DD/<log file name>
```

A part is one stream, so damage inside a ciphertext loses the files after it in that part. Run `--check` after anything unusual happens to Innie.

**Recover a damaged part.** Keep its files and metadata in place. The nightly
job can repack available members when companions are missing or a modified
part fails its recorded checks. To explicitly repack a known damaged part,
run `python3 ops/backup_log_archive.py --repack-part YYYY-MM-DD.partNN` with
the same public recipient the backup job uses. A verified part supplies its
exact member list. A missing or unreadable receipt falls back to the Storage
manifest for that UTC day, and its original damage stays visible
for investigation. The command writes a new part under a new number. Verify
that part with the recovery key before relying on it.

**Install.** Run from a clean worktree at the reviewed, merged commit, after Andrew's `promote fleet <id>` phrase. Ship the bundle, then install the plist verbatim: P0 requires an installed copy to match the shipped bytes.

```sh
commit=$(git rev-parse HEAD)
python3 ops/fleetctl.py ship --host m5 --commit "$commit" --apply
label=com.rever.cliproxy-log-backup
install -m 0644 "$HOME/cliproxy-live/ops/$label.plist" "$HOME/Library/LaunchAgents/$label.plist"
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/$label.plist"
launchctl kickstart "gui/$(id -u)/$label"   # first run now; it takes hours on the SD card
```

After the first run, verify the initial parts and then verify later parts
before pruning Mac originals. Use the recovery key only in an approved
verification run. Keep the current job archive-only until the verification
workflow and separate approval to resume pruning are in place. Innie is an SD
card that writes about 7 MB/s.

### Repair a malformed manifest tail

Use this procedure for a reported malformed unterminated final record. Keep
every archive copy during repair. Confirm the configured archive mount is
present and adjust `mount` and `archive` below if the job's settings differ.
The checksum check runs from the archive root over every complete record
before the damaged last line. If a complete record fails verification, stop
and investigate before changing the manifest.

```sh
(
  set -e
  set -o pipefail
  label=com.rever.cliproxy-log-archive
  domain="gui/$(id -u)"
  export instance="$HOME/cliproxy"
  bundle="$HOME/cliproxy-live/ops"
  mount=/Volumes/Storage
  export archive="$mount/backups/llm-logs/cliproxy/m5/live"
  launchctl disable "$domain/$label"
  if launchctl print "$domain/$label" >/dev/null 2>&1; then
    launchctl bootout "$domain/$label"
  fi
  # bootout can return before the job exits, so wait until launchd no longer lists it.
  for _ in {1..60}; do
    launchctl print "$domain/$label" >/dev/null 2>&1 || break
    sleep 1
  done
  ! launchctl print "$domain/$label" >/dev/null 2>&1

  repair=$(cat <<'EOS'
set -e
set -o pipefail
cd "$archive"
test -f SHA256SUMS && test ! -L SHA256SUMS && test -s SHA256SUMS || exit 1
test "$(stat -f '%l' SHA256SUMS)" -eq 1
test "$(tail -c 1 SHA256SUMS | od -An -tu1 | tr -d '[:space:]')" != 10
backup=$(mktemp -d "$instance/ops/runtime/archive-repair.XXXXXXXX")
cp -p SHA256SUMS "$backup/SHA256SUMS"
printf 'Saved manifest backup at %s\n' "$backup/SHA256SUMS"
repaired=$(mktemp "$archive/.SHA256SUMS.repair.XXXXXXXX")
trap 'rm -f -- "$repaired"' EXIT
complete_lines=$(wc -l < SHA256SUMS)
if [ "$((complete_lines))" -gt 0 ]; then
  head -n "$((complete_lines))" SHA256SUMS > "$repaired"
  shasum -a 256 --strict -c "$repaired"
fi
chmod "$(stat -f '%Lp' SHA256SUMS)" "$repaired"
mv -f "$repaired" SHA256SUMS
EOS
)
  # Hold the archiver's own lock (-k keeps the lock file), so no run can write
  # to the manifest during the repair. A busy lock fails after 60 seconds.
  /usr/bin/lockf -k -t 60 "$instance/ops/runtime/archive.lock" /bin/zsh -c "$repair"

  CLIPROXY_ROOT="$instance" /opt/homebrew/bin/python3 "$bundle/archive_logs.py" \
    --archive-only --verbose --source "$instance/logs" \
    --destination "$archive" --mount-point "$mount"
)
```

The manual run verifies and records an already-published copy from its retained
source. Confirm that run reports `pruned=0` and `failures=0`, then resume with
[Install the archive plist from the active bundle](#install-the-archive-plist-from-the-active-bundle).

### Install or resume the log archive job

From a clean worktree at the reviewed, merged commit, wait for Andrew's
`promote fleet <id>` phrase before shipping and installing the job. Run this
block for a new ship. Keep `commit` set for the installation check below.

```sh
commit=$(git rev-parse HEAD)
(
  set -e
  label=com.rever.cliproxy-log-archive
  domain="gui/$(id -u)"
  launchctl disable "$domain/$label"
  if launchctl print "$domain/$label" >/dev/null 2>&1; then
    launchctl bootout "$domain/$label"
  fi

  python3 ops/fleetctl.py ship --host m5 --commit "$commit" --apply
)
```

#### Install the archive plist from the active bundle

After the bundle ship succeeds, run this block from the reviewed checkout
with `commit` set to the full expected SHA. This also applies after a bundle
rollback. The block checks the active release and installs its plist without
shipping. It assumes the job is disabled and unloaded. Enable the job before
bootstrapping it.

```sh
(
  set -e
  label=com.rever.cliproxy-log-archive
  domain="gui/$(id -u)"
  bundle="$HOME/cliproxy-live/ops"
  installed="$HOME/Library/LaunchAgents/$label.plist"
  staged=$(mktemp -d "${TMPDIR:-/tmp}/cliproxy-archive.XXXXXXXX")
  trap 'rm -rf -- "$staged"' EXIT
  /opt/homebrew/bin/python3 - "$bundle" "${commit:?Set the expected bundle SHA}" "$staged/$label.plist" <<'PY'
from pathlib import Path
import plistlib
import sys

from ops import fleet_bundle

root = Path(sys.argv[1]).resolve()
commit = sys.argv[2]
staged = Path(sys.argv[3])
release = fleet_bundle.current_release(root)
manifest = fleet_bundle.active_manifest(root, release)
if release is None or manifest.get("commit") != commit:
    raise SystemExit("Active bundle does not match the expected SHA")
data, mode = fleet_bundle.read_regular(release / staged.name)
if fleet_bundle.file_record(data, mode) != manifest["files"].get(f"ops/{staged.name}"):
    raise SystemExit("Archive plist does not match the active bundle manifest")
arguments = plistlib.loads(data).get("ProgramArguments")
prefix = ["/opt/homebrew/bin/python3", str(root / "archive_logs.py")]
if (not isinstance(arguments, list) or arguments[:2] != prefix
        or arguments[2:] not in (["--prune"], ["--archive-only"])):
    raise SystemExit("Unexpected log archive ProgramArguments")
staged.write_bytes(data)
PY
  /usr/bin/plutil -lint "$staged/$label.plist"
  /usr/bin/install -m 0644 "$staged/$label.plist" "$installed"
  launchctl enable "$domain/$label"
  launchctl bootstrap "$domain" "$installed"
  launchctl print "$domain/$label"
)
```

Confirm the loaded arguments end with `--prune`, or with `--archive-only`
after a rollback to a bundle from November 22 to 28. Require a fresh completed
run after `bootstrap` with `failures=0` in its summary line in
`ops/runtime/archive.log` under the Mac instance root. With `--prune`, when an
eligible new log is available, confirm its archive copy and manifest entry
appear and the Mac copy stays, because no backup part holds it yet. For a day
already in a committed backup part, confirm a run counts its logs under
`pruned` and their Mac copies are gone. Logs younger than an hour stay. With
`--archive-only`, require `pruned=0` and confirm the Mac copy remains.

To roll back the activation, return the job to its disabled and unloaded state.

```sh
label=com.rever.cliproxy-log-archive
domain="gui/$(id -u)"
launchctl disable "$domain/$label"
if launchctl print "$domain/$label" >/dev/null 2>&1; then
  launchctl bootout "$domain/$label"
fi
```

The August 27 recovery set and downstream reconstruction are described in `ops/RECOVERY-2026-08-27.md`.
