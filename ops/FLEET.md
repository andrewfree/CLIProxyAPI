# CLIProxy fleet

## Fleet contract

Will is the primary and the M5 Mac is the fallback. The fleet target is the
same release, effective config, model catalog, and accounts under the same
prefixes on both hosts. Keep each host's OAuth files, cooldown state, secrets,
and logs local. Change both hosts together or record the exact difference,
reason, decision reference, and review date in [exceptions.json](fleet/exceptions.json).

For why the fleet is set up this way, and which problem each part solves, read
[FLEET_ARCHITECTURE.md](FLEET_ARCHITECTURE.md) before changing it.

Run these checks from a worktree before and after a fleet change, login, or
logout:

```sh
python3 ops/fleetctl.py check
python3 ops/fleetctl.py health
python3 ops/fleetctl.py fingerprint --host m5
python3 ops/fleetctl.py parity
```

`check` checks tracked pins against Will's owner policy offline. `health`
probes each host's `/healthz`. `fingerprint` checks one instance against the
available pins and reports counts and allowlisted settings. `parity` compares
the loaded config, selected disk-only settings, static key and account tags,
account errors, the catalog for every client key, Cursor overlap, and plugin
registrations. The tool checks the server version and the pinned Cursor
library. It reads Will over SSH with a loopback worker and prints differences
without account identities or tags. Exit 0 means the selected checks passed.
Exit 1 indicates drift or an invalid offline contract. Exit 2 indicates the
probe could not complete. An expired exception fails live parity. The parity
report lists exception scopes with no observed difference in `unused_exceptions`.

The [release manifest](fleet-release.json) pins the shared config projection
and the observed full M5 fingerprint, last updated on December 2 for the
OpenCode Go provider (see [Operations on November 19, 2026](#operations-on-november-19-2026))
and the `glm-5.4` alias (see [GLM_ROUTING.md](GLM_ROUTING.md#december-1-2026-activation)). The shared projection sets aside debug logging, NVIDIA, and
the quota plugin for scoped comparison. Since the November 18 parity cleanup NVIDIA is on
both hosts and the quota plugin is gone, so only debug logging differs. Discovery
and the log size cap are intentionally host-specific. Will's legacy YAML and
M5's v8 YAML feed the same loaded config view.

For `model_not_supported` cooldowns, parity resolves served model IDs through
the credential channel's global `oauth-model-alias` table and checks whether an
unrestricted upstream model remains. The management API omits per-credential
alias attributes, so parity cannot account for those overrides.

The read-only checks cover the management API contract. Use the existing
instance verifiers for Docker image and Compose checks. The bundle can be
shipped separately from the proxy. The Mac cutover below adds the P0 check
for deployed files and configured launch paths. The Mac's scheduled monitor
adds [in-container egress and quota checks](#health-and-quota-monitor). It has
run every five minutes since the evening of November 18, on Apple's `/usr/bin/python3`.

Operational differences recorded on November 18, 2026, for review by December 2, 2026:

- Will uses flat legacy YAML until the layout migration (fleet design November 17, unit 7).
- Will has a hand-copied ops subset pending its first bundle ship (unit 2c). The Mac
  runs its ops jobs and T3 launchers from the bundle since the November 18 cutover.
- The installed Mac token helper differed from the tracked copy and reachable history
  during prechecks (unit 0). Closed that evening: the cutover reinstalled it from the bundle.

The Mac cutover ran on November 18, 2026, at commit `9273f727`. Since then a
checkout edit reaches no job or new T3 session. These are live changes that
require Andrew's promote phrase: a Mac `fleetctl ship --apply`, reinstalling a
LaunchAgent or the token helper from the bundle, changing a T3 profile's launch
settings, and any Compose configuration in the primary checkout. T3 sessions
started before 17:54 Pacific that day keep the checkout launcher until they
end, so until then updating the Claude launcher in the primary checkout is a
live change too. Edit ops files and Compose configuration in a worktree.
Activate the Mac first, then Will. If verification fails, roll back the host
just changed. A host that already passed requires Andrew's instruction to roll
back.

## Mac ops bundle cutover

The first cutover ran on November 18, 2026 (see the
[activation record](evidence/live-activation-20261118/README.md)). These steps
stay as the record and as the procedure for a first cutover. Run from a clean worktree at
the reviewed, merged unit 2b commit. Wait for Andrew's `promote fleet <id>`
phrase before publishing, installing, or repointing profiles. Coordinate a
window for the two LaunchAgents and new Claude CLIProxy sessions. Existing
sessions keep the launcher they started with. The primary checkout remains
the instance root for Compose, the host's logs, and private runtime state.

1. Preview the exact commit and record the five current T3 launcher paths.
   Stop if either command fails or the paths differ from the expected checkout
   launcher. In T3 Settings, also check that `codex_cliproxy`'s
   `config.binaryPath` is still `/opt/homebrew/bin/codex`. Codex failover is
   enabled only after this cutover, from the bundle, so stop if the profile
   has any other value.

   ```sh
   commit=$(git rev-parse HEAD)
   instance=/Users/rever/cliproxy
   bundle="$HOME/cliproxy-live/ops"
   python3 ops/fleetctl.py ship --host m5 --commit "$commit" --dry-run
   node ops/repoint_claude_launchers.mjs --base-dir "$HOME/.t3" --report
   ```

2. After approval, save the installed plists and token helper for rollback,
   publish the bundle, and check that the current container matches the
   Compose inputs before recording them. If the receipt command refuses,
   investigate the mismatch before continuing. This cutover needs no
   container recreate. The destination needs Node.js on its PATH so ship
   can start the staged launcher alias with a fake Claude binary before
   publishing.

   ```sh
   backup=$(mktemp -d "$instance/ops/runtime/mac-bundle-cutover.XXXXXXXX")
   for label in com.rever.cliproxy-watchdog com.rever.cliproxy-log-archive; do
     cp -p "$HOME/Library/LaunchAgents/$label.plist" "$backup/$label.plist"
   done
   cp -p "$HOME/.local/bin/cliproxy-codex-token" "$backup/cliproxy-codex-token"
   python3 ops/fleetctl.py ship --host m5 --commit "$commit" --apply
   (cd "$instance" && CLIPROXY_ROOT="$instance" /opt/homebrew/bin/python3 \
     "$bundle/cliproxy_watchdog.py" --record-compose-activation --verbose)
   ```

   Keep the printed ship receipt and the value of `backup`. The activation
   receipt is `ops/runtime/fleet/compose-activation.json` under the instance
   root. It records the Compose file hashes, resolved image, and service
   config hash. For later approved activations, refresh it after the new
   container is running and verified. A missing or mismatched receipt blocks
   `compose up`. The watchdog logs the refusal and tries `docker start` on
   the existing named container. Running the bundled watchdog from any
   directory other than the instance root blocks the repair outright.

3. Reinstall both LaunchAgents and update the five T3 profiles. The T3
   helper uses `server.updateSettings` to change `config.binaryPath` and
   checks the saved profile settings. It writes private redacted before and
   after snapshots and prints the five path strings. The shipped token helper
   replaces the locally edited copy so P0 can verify its checksum.
   For later archive job reinstalls, follow
   [Install or resume the log archive job](README.md#install-or-resume-the-log-archive-job).

   ```sh
   /bin/zsh ops/install_watchdog.sh "$bundle"
   /usr/bin/install -m 0700 "$bundle/cliproxy-codex-token" "$HOME/.local/bin/cliproxy-codex-token"
   node ops/repoint_claude_launchers.mjs --base-dir "$HOME/.t3" \
     --apply --backup-dir "$backup/t3-apply"
   ```

4. Confirm both loaded jobs show the bundled scripts in their arguments.
   Check that the installed token helper exits successfully and returns
   nonempty output, measuring its length without displaying the token.
   The cutover receipt records the helper replacement. Verify P0, then
   check the watchdog log for a normal cycle and the archiver
   log for its usual status. Start one new `claude_cliproxy_mac` session
   and one new named Claude session and verify that each can answer
   `count_tokens` through its intended route. In a scratch worktree, a
   local edit to a shipped script should leave the deployed hash unchanged.
   Keep treating a checkout launcher edit as live until sessions using the old
   launcher have ended. The token and P0 checks run in a subshell, so a failure stops
   only that block and leaves `commit` and `backup` set for the rollback.

   ```sh
   for label in com.rever.cliproxy-watchdog com.rever.cliproxy-log-archive; do
     launchctl print "gui/$(id -u)/$label"
   done
   (
     set -o pipefail
     if ! token_length=$("$HOME/.local/bin/cliproxy-codex-token" | wc -c) ||
       [ "$token_length" -le 0 ]; then
       printf '%s\n' 'Installed Codex token helper failed to return a token. Stop and roll back.' >&2
       exit 1
     fi
     printf 'Replaced the installed Codex token helper with the shipped copy from %s. Token check passed.\n' \
       "$commit" > "$backup/token-helper-replacement.txt"
     node ops/repoint_claude_launchers.mjs --base-dir "$HOME/.t3" --report |
       python3 ops/fleetctl.py check --host m5 --bundle-commit "$commit" --launcher-paths -
   )
   ```

For a later Compose activation, run these from the instance root immediately
before and after the approved operation. Confirm an in-flight watchdog repair
has finished before changing Compose inputs. The watchdog keeps observing and
logs the pause once per cycle. The pause expires after 30 minutes using its
modification time. Remove the file when the activation and receipt check finish.

```sh
touch ops/runtime/watchdog.pause
# Run the approved activation and confirm the new container.
CLIPROXY_ROOT="$PWD" /opt/homebrew/bin/python3 \
  "$HOME/cliproxy-live/ops/cliproxy_watchdog.py" --record-compose-activation --verbose
rm -f ops/runtime/watchdog.pause
```

**Mac rollback safety.** Before any bundle rollback, disable the log archive
job and unload it if loaded. Stop if either operation fails. The shipped
job passes `--prune`: Andrew chose on November 29, 2026 to remove each Mac
copy only once its Storage copy and the encrypted Innie backup both hold it. A rollback to a bundle from November 22
to 28 passes `--archive-only` and keeps every Mac copy again. Keep the job
disabled and unloaded when the rollback bundle's archive plist passes neither
flag. Those bundles predate November 22, and their job pruned by default
after archiving to an older drive. A rollback across a destination change
also returns the job to the old drive, and P0 still reports ok because the
installed plist matches the shipped one. Check the rollback bundle's
`CLIPROXY_LOG_ARCHIVE_ROOT` before installing its plist.

```sh
domain="gui/$(id -u)"
archive_label=com.rever.cliproxy-log-archive
launchctl disable "$domain/$archive_label"
if launchctl print "$domain/$archive_label" >/dev/null 2>&1; then
  launchctl bootout "$domain/$archive_label"
fi
```

**Docker leases before a Mac rollback.** A bundle whose watchdog predates leases
does not honor them, and a lease check is only a snapshot. Before such a rollback,
announce a maintenance window in the coordination notes at
`/Users/rever/omxlapi/out/coordination/THREADS.md` that forbids new Docker leases
until a lease-aware bundle is installed again. Immediately before the rollback,
confirm `mac lease list` shows no leases at all, including expired leases and
leases with an unknown owner. Keep the window open until the lease-aware bundle is
back and `mac lease list` still works; a lease acquired inside the window is not
protected.

**Restart policy before a Mac rollback.** A lease-aware pause sets `cli-proxy-api`
to `--restart=no` and records the old policy in `mac-paused.json`. Only a
lease-aware `mac resume` restores it; an older bundle's resume deletes the marker
and leaves the proxy at `no`, so it stays off after every Docker Desktop restart.
If the marker records `restart_policy`, note its value and run the lease-aware
`mac resume` before the rollback; pause again after the rollback if the Mac should
stay paused. If the rollback happened while paused, the older bundle's resume has
already deleted the marker: run
`docker update --restart=<noted value, normally always> cli-proxy-api` after that
resume (Compose uses `always`) and confirm it with
`docker inspect -f '{{.HostConfig.RestartPolicy.Name}}' cli-proxy-api`. A later
lease-aware pause records the live policy as the original, so restore `always`
before pausing again.

**First cutover rollback.** Use the private `backup` from step 2. Restore the
T3 paths, the saved watchdog plist, and the token helper. Keep the saved
archive job disabled and unloaded.

```sh
rollback_settings=$(mktemp -d "$backup/t3-rollback.XXXXXXXX")
node ops/repoint_claude_launchers.mjs --base-dir "$HOME/.t3" \
  --rollback --backup-dir "$rollback_settings"
/usr/bin/install -m 0700 "$backup/cliproxy-codex-token" "$HOME/.local/bin/cliproxy-codex-token"
node ops/repoint_claude_launchers.mjs --base-dir "$HOME/.t3" --report
```

Reinstall the watchdog on its own with `plist_source` set to the private
backup. For a later bundle rollback, set `plist_source` to the shipped
`$HOME/cliproxy-live/ops` directory instead.

```sh
plist_source="$backup"
watchdog_label=com.rever.cliproxy-watchdog
installed="$HOME/Library/LaunchAgents/$watchdog_label.plist"
/usr/bin/plutil -lint "$plist_source/$watchdog_label.plist"
if launchctl print "$domain/$watchdog_label" >/dev/null 2>&1; then
  launchctl bootout "$domain/$watchdog_label"
fi
/usr/bin/install -m 0644 "$plist_source/$watchdog_label.plist" "$installed"
launchctl enable "$domain/$watchdog_label"
launchctl bootstrap "$domain" "$installed"
```

Check the loaded jobs again. The saved settings take effect for new T3
sessions. Use this checkout-path rollback for commits from before unit 2b.
To roll back a later bundle ship, use a previously shipped bundle-aware
commit. Set `commit` in the shell to that full SHA, complete the archive,
Docker lease and restart policy steps above, then run
`python3 ops/fleetctl.py ship --host m5 --commit "$commit" --apply`. Ship
refuses pre-bundle commits. Keep `commit` set to the rollback SHA.

After a later ship or bundle rollback, reinstall the token helper from the
bundle when it changed and use the watchdog-only block above for watchdog
plist changes. When the archive plist passes exactly one of `--archive-only`
or `--prune` and names the current archive root, use [Install the archive plist from the active bundle](README.md#install-the-archive-plist-from-the-active-bundle)
to resume it. That block verifies the already shipped release against `commit`
and installs from it. Before installing with `--prune`, confirm Andrew's
activation approval, that Storage and Innie enforce file ownership, and that
both CLIProxy roots belong to `rever` with mode `0700`. The
[backup runbook](README.md#encrypted-backup-of-the-archive) explains the local
trust required for its unsigned receipts. LaunchAgents are installed as copies. Reinstall the
monitor's plist with the block in
[Install or resume on the Mac](#install-or-resume-on-the-mac) when
`ops/com.rever.cliproxy-fleet-monitor.plist` changed. P0 reports
`P0/com.rever.cliproxy-fleet-monitor` while an installed copy differs from the
shipped one. Rerun the step 4 checks against the
shipped SHA. A ship publishes the tracked allowlist and
`bundle-manifest.json` together. Previous copies of managed files go under
`~/cliproxy-live/prev/<timestamp>/`. An identical retry reports unchanged.

The CLI can stage and publish on Will through its configured SSH destination.
Will's first ship is unit 2c. It needs its own approval and verification.
Coordinate a window without new Will launcher starts while the first ship
converts legacy managed files to bundle aliases. Subsequent ships switch the
active generation with one rename. Will's private `ops/runtime/` and other
unmanaged files stay in place.

## Running fleet

Will is the always-on primary at `http://100.98.74.67:8317`. This address is private to the Tailscale network; Tailscale encrypts transport. Will's container remains bound to loopback. Tailscale Serve forwards TCP 8317 to it. The M5 Mac runs a local fallback at `http://127.0.0.1:8317`. The Mac's `claude_cliproxy` and `codex_cliproxy` profiles reach Will by its tailnet name, `http://will.<tailnet>.ts.net:8317` (with `/v1` for Codex). Public resolvers answer NXDOMAIN for that name, so with Tailscale stopped the lookup should fail at once, instead of sending traffic and the client key to whatever holds Will's tailnet address on another network. The Claude launcher then fails over. Since November 18 the Codex launcher selects the Mac at session start after that failed lookup. M1 and the Will entry in CLIProxyBar (the Mac menu-bar quota app) still use the raw address.

`fleet-release.json` pins one application source commit, one Cursor plugin version, and the exact platform image and plugin hashes. Both images are built from the same commit. ARM64 runs on the Mac's Docker VM; AMD64 runs on Will. Compose uses immutable local image IDs with `pull_policy: never`, so a restart cannot silently select a new release. The two Compose files and owner contracts must be changed together for the next release.

The current release is `v8.0.66-fleet.8`, from source `c36f6b9a99e01a11ef3cf39991e36151ba9a4746`. It treats Anthropic's expired refresh grant ("Refresh token expired") as sign-in required at the first refused renewal ([PR #54](https://github.com/andrewfree/CLIProxyAPI/pull/54)). Before, a dead Claude login retried silently and left the pool when its access token expired; now it is flagged about four hours earlier and keeps serving until that expiry. The fleet monitor's text for a login that can no longer renew ([PR #55](https://github.com/andrewfree/CLIProxyAPI/pull/55)) shipped to the Mac bundle separately the same evening. Claude Opus 5.5 and Claude Fable 5.2 reviewed the pins in [PR #56](https://github.com/andrewfree/CLIProxyAPI/pull/56). Andrew approved the activation with `promote fleet claude-signin with activity`. The Mac activated at 18:15:30 and Will at 18:16:39 Pacific on December 1, 2026. Both fleet verifiers, Will's owner verifier and P0 passed, and both inference gates passed every turn, including the named `t3-gmail` turn. The [activation record](evidence/fleet8-claude-signin-20261202/README.md) has the images, checks, exceptions and rollback paths.

The previous release was `v8.0.66-fleet.7`, from source `bd51fdf09027bf9019f57a68e821698a122e9084`. It fixes the Codex client catalog: the fork built each non-OpenAI entry from the `gpt-5.5` template, which upstream's hosted catalog now marks `supported_in_api: false`, so the proxy's catalog marked only 11 of 169 models `supported_in_api` for Codex API-key logins and T3's `delegate_task` refused models such as `kimi-k3.1-pro`. [PR #49](https://github.com/andrewfree/CLIProxyAPI/pull/49) backports upstream `c39b20d45` and the `models.go` parts of `5f7c05536` and `5fec95cf4`. Fleet.7 also carries the guarded Claude pool recovery after subscription upgrades ([PR #46](https://github.com/andrewfree/CLIProxyAPI/pull/46)) and its metadata lock ([PR #47](https://github.com/andrewfree/CLIProxyAPI/pull/47)), which were built as `v8.0.66-fleet.6` ([PR #48](https://github.com/andrewfree/CLIProxyAPI/pull/48)). Fleet.6 was approved but never activated, because no quiet traffic window came on the evening of November 25 Pacific. Claude Fable 5.2 and Claude Opus 5.5 reviewed the pins in [PR #50](https://github.com/andrewfree/CLIProxyAPI/pull/50). Andrew approved the activation with `promote fleet codex-catalog with activity`, accepting dropped streams during each recreate. The Mac activated at 13:27:53 and Will at 13:30:50 Pacific on November 28, 2026. Both fleet verifiers and Will's owner verifier passed, and the Codex catalog on each host now marks 167 of 169 models `supported_in_api` instead of 11. On each host the inference gate's pool and subagent turns passed and a `kimi-k3.1-pro` request returned the exact reply. The named `t3-gmail` turn returned 429 because both Gmail-domain Claude accounts were weekly-capped; the same request to Will on fleet.5 just before the switch returned the same 429. The [activation record](evidence/fleet7-codex-catalog-20261128/README.md) has the images, checks, exceptions and rollback paths.

The previous release was `v8.0.66-fleet.5`, from source `312f2ef991d0ab18d4daea3afaa27751d9473d2a`. It adds per-model failure reporting: each credential keeps the latest upstream failure for each model (HTTP status, code, upstream `error.type` and time), `GET /v8/management/credentials` reports it as `model_failures`, and `claude_usage_resets.py status` prints it under each account. Kimi K3.1 Pro and Claude Fable 5.2 reviewed [PR #41](https://github.com/andrewfree/CLIProxyAPI/pull/41). Andrew approved the activation with `promote fleet model-failures`. The Mac activated at 23:30:54 and Will at 23:33:01 Pacific on November 24, 2026. The fleet verifier passed on both hosts, and Will passed the live inference gate. The Mac's Claude gate could not pass because of account state that existed before the activation. The [activation record](evidence/fleet5-model-failures-20261125/README.md) has the images, checks, exceptions and rollback paths.

The previous release was `v8.0.66-fleet.4`, from source `4a1d49c3c839d97411a6a29b5daa18e16212c3bf`. It adds the cloaked Claude date pin keyed to the client's Claude Code session, so the injected date no longer changes mid-conversation and rewrites cached history. Andrew approved Mac first, a live inference gate, then Will. The Mac activated at 10:00:32 and Will at 10:01:57 Pacific on November 18, 2026. Both fleet verifiers and Will's owner verifier passed, both plugins stayed registered on Will, and no persistent unrelated container changed. On each host, four Claude Code-shaped requests (streaming and non-streaming pool turns, a named `t3-gmail` turn and a subagent turn in one session) returned the exact reply with one injected date, and the second turn read 37,574 cached tokens. Each host's fleet.4 first turn read the 37,545 tokens that the Mac's fleet.3 baseline run had written just before (Will's own baseline read the same prefix), so the cached prefix survived the switch. The [activation record](evidence/fleet4-activation-20261118/README.md) has the images, checks and rollback paths.

The previous release was `v8.0.66-fleet.3`, from source `4b93cbb545d0f37fe2fdf619f91dd58e0e2f9955`. Andrew approved deploying Mac first, verifying the upgraded account and shared pool, then deploying Will. Mac activated at 23:05:06 and Will at 23:05:44 Pacific on November 14, 2026. Both fleet verifiers and Will's owner verifier passed. The upgraded third account reported Max 20x, completed account-pinned verification, and returned complete Opus 5.5 `POOL_OK` replies through both its named route and the shared pool on each host. Both accounts ended active with no cooldowns. All 67 unrelated containers retained their IDs, images, running state, and start time.

The [account recheck command](CLAUDE_ACCOUNT_RECHECK.md) validates live identity and expected tier before invoking account-pinned server verification. Only a completed response with allowed quota signals can release an old credential-wide quota cooldown. The server compares the credential generation under its mutation lock and preserves independent sibling model restrictions and disabled model shadows. This is an explicit operator action after an upgrade; ordinary traffic does not bypass cooldowns.

The same recovery runs for direct account-pinned credential verification and optional verification after an OAuth login. Only the helper checks the account identity and expected tier. The current server guard conservatively retains the cooldown if any reported unified quota window is rejected, including a scoped model window.

GPT-6 Astra reviewed the server fix, deployment steps, and final streaming correction. The first Mac candidate, fleet.2, passed health checks but failed inference verification because its new native request omitted `stream: true`. Mac was rolled back before the corrected fleet.3 release. The failed attempt and rollback remain recorded. Exact source and metadata local-ci runs each passed both jobs. Focused quota race checks and complete auth and management package tests passed. The complete Go suite passed only after excluding three failures reproduced on untouched HEAD: WebRTC DataChannel creation, websocket temporary-directory cleanup, and heartbeat failover. This is a validation workaround; no existing test assertion was weakened. Release image pins and new regression coverage changed.

The [activation receipt](evidence/claude-quota-recheck-20261115/activation-summary.json) records platform image identities, successful live checks, and rollback paths. Private rollback backups are under `ops/runtime/claude-upgrade-recheck-20261114/fleet3/backup-20261115T070416Z` on both hosts. On Mac, the `rollback/` subdirectory preserves the actual prior fleet.1 metadata separately from newer source-tree pins. Rollback restores only deployment pins and the old image selection, preserving current configuration and OAuth files. Retained fleet.1 images are `sha256:7d6204c451faa133207817b05515bff1c96959cafee677b810c33ac4854d4bdd` on Mac and `sha256:8169e6e322b7db49c1576a608d7b2c18d957ce05ccde45bbf4f4fd58c4a4553e` on Will.

The previous release was `v8.0.66-fleet.1`, based on upstream v8.0.66, from source `815987ae113117253b37c7c0755e209fadd01372`. It was deployed to Will at 21:21 and M5 at 21:27 on November 10 Pacific time after Andrew instructed the session to update, commit, deploy, and test. Both live fleet verifiers, the Will owner verifier, authenticated catalogs, and exact pooled Luna and named Gmail Claude Fable replies passed. All three Claude credential profiles and usage endpoints returned HTTP 200 on each host. The [activation receipt](evidence/upgrade-v8.0.66-20261110/activation.json) records image identities, checks, backups, and qualification limits.

The required compile, focused quota/cooldown/scheduler race tests, 24,206 remaining Go tests, and both local-ci jobs passed. The full Go suite retains two failures reproduced on untouched upstream v8.0.66 in the same environment: WebRTC DataChannel creation and websocket temporary-directory cleanup. The remaining suite excludes exactly those two tests. This is a validation workaround. A new upstream Claude header test was adapted to the fleet's existing rule that omits Retry-After values over one minute while preserving provider reset headers. No workflows changed. Local CI compares the maintained fleet changes against v8.0.66.

Rollback from v8.0.66-fleet.1 uses private `ops/runtime/upgrade-v8.0.66-20261110/backup-20261111T050853Z` on Will and `backup-20261111T050852Z` under the same relative directory on M5. Retained v8.0.63-fleet.1 images are `sha256:e3b0986909ae18210d239fb7ad769ea655f92ad70136a230f9a0e577ba1d298c` on Will and `sha256:e859340e0e1b11d4f0560d83ee347a85af0bf7151b2affaf098bffc91574f7e8` on M5. Restore only each host's image selection and matching Compose, manifest, and owner metadata. Preserve current configuration and refreshed OAuth files. Recreate only `cli-proxy-api` with `docker compose up -d --no-deps --pull never --no-build cli-proxy-api`, then run the restored fleet verifier, Will owner verifier, and authenticated client checks.

The previous v8.0.63 activation and its older rollback records remain in [the November 9 receipt](evidence/upgrade-v8.0.63-20261109/README.md).

Both hosts use `routing.strategy: quota-aware` with session affinity, enabled on November 18, 2026, on the Mac first and on Will after a soak. Quota-aware selection places each new session and each subagent on an eligible account using bounded weighted rotation based on remaining shared quota and reset urgency. Affinity then keeps that stream on its account, so the account's prompt cache stays warm. Observations older than five minutes, missing data, and ambiguous window signals receive a neutral share. If no candidate has a usable fresh forecast, the selector uses ordinary rotation. Named account routes, authoritative cooldowns, and model eligibility remain authoritative. Configured priorities decide every new binding; an existing binding stays on its credential, including a lower-priority one, until that credential is unavailable or the binding idles out. Balancing therefore happens per session, not per request. The Mac switched at 00:15:41 and Will at 01:59:46 Pacific on November 18, 2026. See [the activation record](evidence/cache-affinity-20261118/README.md).

The previous November 2 release was `v8.0.52-fleet.3`, from source `53ff3c26a440e9b35eefdfae4868a9106b223ce5`. `v8.0.52-fleet.4` retained the Kimi OAuth model fallback, the one-minute client retry-header limit, and the one-hour quota cooldown cap. Fleet.3 extended the cooldown cap to handle the upstream independent model cooldown layer during restore and reload. An expired credential quota cannot erase a still-active independent failure or a newer quota observation.

Full retry deadlines remain in trusted auth metadata. The one-minute limit is applied after outgoing client headers are merged, including Home, plugin, passthrough, direct-response and Codex realtime paths. Four auth-layer test files match upstream again. The HTTP issue7017 assertion intentionally expects omission of a 256-second hint under the fleet policy.

Local HTTP interrupts cancel the upstream context before writing the terminal acknowledgement, so acknowledgement backpressure cannot defer that cancellation. The cancellation-observation test retains its channel synchronization. The Home close-order test uses a numeric loopback fixture to avoid go-redis constructor DNS detection. Test time bounds are unchanged.

For the historical rollback from fleet.3, the private backups are `/Users/rever/cliproxy/ops/runtime/workaround-fixes-20261102/backup-20261103T022733Z` on M5 and `/home/andrew/cliproxy/releases/v8.0.52-fleet.3/backup-20261103T022733Z` on Will. Both previous images run fleet.2. Their digests are `sha256:9ecc0f8d67e4c39732695152ef421e7e730a70709c0baaaa8739015a062450a7` on M5 and `sha256:17bccfe8912daf3fa2fe7add8a8fd0f50b0bf751db2bbf17ae1b05ac982b2cd5` on Will. Each receipt records file hashes, permissions, and the previous container. Earlier upgrade backups remain available.

For the historical rollback from `v8.0.52-fleet.4` (not the current `v8.0.66-fleet.4`, whose rollback is in [its activation record](evidence/fleet4-activation-20261118/README.md)), private deployment backups are `/Users/rever/cliproxy/ops/runtime/quota-activation-20261106/backup-20261107T055818Z` on M5 and `/home/andrew/cliproxy/ops/runtime/quota-activation-20261106/backup-20261107T055819Z` on Will. The retained `v8.0.52-fleet.3` image IDs are `sha256:3615ac678a7b9b3e428d6dfd03e56d019b71a944df34d498012dbf6f4365ecaf` on M5 and `sha256:318107e9333148eac12889eacf8b1db5e1fc184f39869500377d25e243684168` on Will. Restore only the image pins and routing strategy while preserving later config changes, credentials, plugins, and logs. A policy-only rollback can hot-reload `routing.strategy: round-robin`; update the matching contracts too. Config hot reload also reconfigures plugins and can close Cursor bridges, so account for active plugin work.

Before rollback, confirm no OAuth refresh or protected request is in flight and save the current deployment files in a new private directory. Restore only affected deployment files from that host's receipt, including `.env` and the M5 override. Preserve subsequent config edits and refreshed OAuth files. Recreate only the proxy with `docker compose up -d --no-deps --pull never --no-build cli-proxy-api`. Run the restored fleet verifier, the Will owner verifier when applicable, and an authenticated client check.

Root-fix receipts are under `ops/runtime/workaround-fixes-20261102/`. OpenAI Codex reviewers examined the interrupt ordering, retry boundary and CI resolver changes. The CI runner now has a durable explicit DNS policy. Gateway EDNS A replies were malformed, while the existing ISP resolver returned valid answers. The policy avoids that gateway path without hosts-file injection. It does not repair the gateway itself or change production container DNS.

Keep host configuration, logs, and OAuth credentials local to each instance. Never synchronize rotating OAuth tokens between active servers. Both hosts have three Claude credentials. The existing Gmail and iCloud routes use the `t3-gmail` and `t3-icloud` prefixes. A third Pro account was added through a separate OAuth login on each host on November 2. Changing a named account route must never select another account implicitly.

Each host's `auths/` directory is bind-mounted at `/root/.cli-proxy-api`; all three Claude credential files contain refresh tokens and have mode `0600`. CLIProxy loads these files on startup and refreshes credentials automatically. Both containers use the `always` restart policy, and Will's Docker and Tailscale services are enabled at boot. After a fresh login, check the new credential file's permissions and restrict it to `0600` if necessary. These persistence settings and mounted files were verified without restarting active clients.

The third account passed one refresh through `/v8/management/credentials/refresh` on each host. Both access and refresh tokens rotated and were saved to the host-mounted credential file. File permissions remained `0600`, runtime renewal verification succeeded, and the refreshed account returned HTTP 200 from Anthropic's read-only OAuth usage endpoint. Both servers retained all three accounts and their original container start times. The final permission check also corrected the two older Mac Claude files from `0644` to `0600`. The [token retention receipt](evidence/claude-pro-retention-20261102.json) records sanitized results, the automatic-refresh source paths, focused tests, and the server build. No model inference or restart test was run.

Plugins are enabled on both hosts. The Cursor provider is `auth-cursor` 2.1.1; its provider key is `cursor`. Plugin archives were verified against the publisher's registry before extracting the shared libraries. The libraries are persisted under each instance's `plugins/linux/<arch>/` directory. The plugin uses the official Cursor SDK Bridge and supports one API key file per Cursor account, round-robin selection, and optional weighted routing. No Cursor API keys were present at preparation time.

Add an account on the host that will own it using the supported interactive prompt:

```sh
docker exec -it cli-proxy-api /CLIProxyAPI/CLIProxyAPI --config /CLIProxyAPI/config.yaml --cursor-login
```

Create the key in the Cursor dashboard. Keep it out of shell arguments and chat. Account Privacy Mode applies to SDK requests. The plugin has no separate telemetry switch; no analytics client was found in its source. Both services set `DO_NOT_TRACK=1`, and CLIProxy usage aggregation is disabled.

Run `python3 ops/verify_fleet_instance.py` from each instance root to check its live image, source revision, plugin checksum, version, health, analytics settings, cooldown and retry settings, and routing policy against the shared manifest. The verifier prints no credentials.

The manifest pins `session-affinity: true` for both hosts under the quota-aware policy; [the activation record](evidence/cache-affinity-20261118/README.md) gives each host's switch time. Without it, quota-aware rotation moved consecutive turns of one conversation between accounts whenever two or more were eligible. Upstream prompt caches belong to the account, so each switch rewrote cache. Mac request logs showed Claude pool switches on 20% of consecutive turns on November 12 and 38% on November 13. Switched turns wrote 3.4 times more cache, adding about 11% and 24% to those days' input cost at API-price equivalents. Codex pool switches reached 66% of turns on November 14. The November 2 trial that kept affinity off used 120 synthetic Luna requests and did not measure Claude or native T3 traffic. See [the comparison and operating decision](cache-affinity-validation.md).

`fleet-release.json` pins five routing fields separately for `arm64` and `amd64`. Will's `config-policy.json` must agree with the `amd64` tuple. The active settings are `session-affinity-ttl: 1h`, `session-affinity-subagents: false`, and `session-affinity-rebind-on: any`. With subagents false, each Claude Code subagent gets its own binding from the quota-aware selector instead of inheriting its parent's account. The manifest also pins `transient-error-cooldown-seconds: -1` and `max-retry-interval: 75` for both hosts. The negative value disables cooldowns after 408, 5xx and transient-capacity 429 responses, ignoring their retry hints, so one upstream error does not rebind every session on an account. Quota 429s still cool down and rebind. The 75-second interval lets a request wait for a cooldown that ends within 75 seconds instead of returning an immediate 429. The limit applies to each retry round, so with `request-retry: 3` a request can wait about 225 seconds in total. With no transient cooldown, a failing request can also make up to four immediate rounds, up to 12 attempts across three accounts. The manifest pins `request-retry: 3` and `max-retry-credentials: 0` too. Copy the manifest and verifier helper together when updating deployed ops files.

The earlier canary verified account continuity, independent child distribution, fork inheritance, and hot-reload rollback. Those functional results did not establish cache savings. Affinity binds per provider and model, refreshes its idle TTL on every hit, and can concentrate requests without a session ID when their opening text matches. Any future trial needs evidence that its benefit justifies that concentration. Named Claude prefixes continue to select their intended accounts; affinity only chooses among credentials the route already allows.

For an affinity-only change (on the Mac, host-side edits do not load at the moment; follow [FLEET_ARCHITECTURE section 4](FLEET_ARCHITECTURE.md#4-what-is-still-manual-or-accepted)), edit `routing.session-affinity` in place, preserving the configuration inode and all unrelated settings. Update the affected platform's manifest value and Will's owner policy when applicable. Verify the loaded configuration and mounted file with the fleet and owner verifiers, then check the `session-affinity:` lines in `logs/main.log`. Each change to the five routing fields replaces the selector and drops every binding, costing one cold cache write per active stream. Do not restore an old full configuration over later edits. Private backups and sanitized rollout receipts for the November 2 return to round robin are under `ops/runtime/affinity-validation-final-20261102/` on each host.

T3 on the Mac has explicit `Will primary` and `Mac fallback` entries for the shared Codex and Claude pools, plus the three named Claude accounts. The shared Claude profiles are `claude_cliproxy` and `claude_cliproxy_mac`. Both Will primary entries reach Will by its tailnet name: `claude_cliproxy` through `CLIPROXY_BASE_URL`, and `codex_cliproxy` ("CLIProxy pool · W") through `model_providers.cliproxy.base_url` in its launch args since November 18. Will's T3 has `claude_cliproxy` connected to its own loopback proxy. The native Claude entry is labeled `Claude - Direct login`.

`ops/claude_account_launcher.mjs` supports explicit `shared-pool` mode through `CLIPROXY_CLAUDE_ROUTE`. This mode forwards unprefixed Claude model IDs to the existing credential selector. Named profiles keep their account prefixes. `ops/configure_claude_pool.mjs` provisions pool profiles through the running T3 settings API and stores keys in its secret store. The [routing receipt](evidence/claude-pool-routing-20261103.json) records tests, deployed artifact hashes, and runtime-check limits. This host-side integration does not change the fleet's server images or manifest.

`claude_cliproxy` on the Mac fails over automatically: Will is its primary and `CLIPROXY_FALLBACK_URL=http://127.0.0.1:8317` names the Mac (see [host failover](README.md#host-failover-for-the-shared-pool)). A rerun of `configure_claude_pool.mjs` for `claude_cliproxy` must pass `--fallback http://127.0.0.1:8317` again, or failover is removed. The Mac's `codex_cliproxy` has used session-start failover from the bundle since November 18 (procedure and rollback below). `claude_cliproxy_mac`, `codex_cliproxy_mac`, the named Claude profiles (on Will since November 21) and Will's own `claude_cliproxy` use fixed hosts. Since November 21, `codex_kimi_mac` uses the same session-start failover as `codex_cliproxy`. Native provider entries retain their direct subscription routes. Cursor is reserved for Cursor-only models and Gemini under the owner's model-routing policy.

For exact-model discovery and an authorized T3 task, follow [the Kimi CLIProxy routing recipe](KIMI_ROUTING.md).

Since November 11, M5's proxy also serves three NVIDIA-hosted models as an OpenAI-compatible upstream, selected in T3 through `codex_cliproxy_mac`. Since November 18 Will serves the same three aliases too, so `codex_cliproxy` can select them as well (see [Operations on November 18, 2026](#operations-on-november-18-2026)). See [the NVIDIA routing guide](NVIDIA_ROUTING.md).

The November 14 direct Z.ai Coding Plan activation added GLM 5.3 routes on both hosts. See [the GLM routing guide](GLM_ROUTING.md) for verified aliases, client-key layout compatibility, and the extra-reload workaround required on Will. Since November 18 the client ID `glm-5.2` maps to upstream `glm-5.3` on both hosts.

On December 1, both hosts added `glm-5.4` and completed a request through
the same Coding Plan provider. See [activation and verification](GLM_ROUTING.md#december-1-2026-activation).

Since November 19 both hosts also serve `opencode-go-glm-5.3` and `opencode-go-glm-5.3-flash` from Andrew's OpenCode Go subscription, a separate GLM provider that does not take over the Z.ai aliases. See [the OpenCode Go routing guide](OPENCODE_GO_ROUTING.md).

M1 is a client, not a third proxy host. On November 2, its T3 instance gained an enabled `codex_cliproxy` profile named `Codex - CLIProxy Will primary`, using `http://100.98.74.67:8317/v1`. The profile uses the Responses API and a local token helper. The client key has mode `0600`, and the helper has mode `0700`. Setup preserved all existing profiles and unrelated settings, and revoked its temporary T3 setup session. This profile is available for selection in new sessions. Existing threads keep their selected providers.

Authenticated model-catalog and synthetic generation checks passed from M1 through Will, and from M5 through both Will and its local fallback. The [client validation receipt](evidence/cache-affinity-20261102/client-validation.json) records these checks and the native T3 smoke results. Both proxy instances then ran the verified quota-aware policy with affinity disabled; session affinity has been on for both since November 18, 2026. M1 could not be reached over SSH for a fresh client check during the November 6 rollout; the November 2 M1 receipt remains historical. M5's proxy remains loopback-only, so M1 cannot use it directly as a fallback. The M1 profile does not add a Claude account route or another proxy server.

The Will owner verifier additionally checks the exact private IPv4 and IPv6 listeners, the Tailscale Serve forwarding target, and all six loopback Docker bindings. PiSec records the private forwarding service separately from the Docker workload. The primary uses Will's own credentials and local storage, so the Mac is not in its request path.

For a future update, create one new release manifest, build its exact source on both platforms, verify both plugin artifacts, stage both configurations without production auth, run the app and contract checks, then recreate only the two proxy containers. Check the running image IDs, source revision labels, health endpoints, registered plugin version, authenticated model catalogs, and client routes against the manifest. Keep the previous images and private configuration backups for rollback.

On October 15, both hosts were updated to `v8.0.27-fleet.3` from source `07e5dff992f2ae93bd49f6a3de0ba158816a2dcc`, deployed sequentially with owner approval on October 15, 2026. It extends the one-minute client retry-header limit to auth-unavailable and Home errors and adds an optional quota cooldown maximum. Both live management APIs report `quota-cooldown-max-seconds: 3600` and `save-cooldown-status: true`. Their legacy configuration files use the root keys. Nested configurations use `routing.cooldown`. A binary upgrade alone leaves the cap disabled.

The cap applies to fresh quota errors, saved records and reloads, including different model deadlines on one account. It makes normal requests eligible to test recovery after at most the configured quota wait; another upstream 429 blocks the account again. It does not poll upstream or guarantee a strict request-per-hour limit under concurrency. Legacy state followed by a non-quota error remains conservative: that model and the model-less account summary may retain the old block, while an unaffected model can recover. The reported reset is retry eligibility, not a promise of an upstream quota reset.

Both live fleet verifiers passed exact image, source, health, Cursor plugin hash, analytics-off and cooldown policy checks. The Will owner verifier also passed. Real Codex requests and native T3 Gmail Claude requests returned the expected replies through both hosts. The iCloud Claude smoke on Will reported "Claude API rate limit" and its retry was stopped. Both hosts still report that account unavailable; the Mac iCloud generation was not attempted. This check does not prove a fresh upstream quota rejection or an upstream reset time.

The deployment retained both credential directories, mounts, loopback ports and restart settings. All ten unrelated containers retained their IDs and images. Receipts are under `/Users/rever/.t3/scratch/2026-10-15-why-is-this-thread-and-11d14e02/release-v8.0.27-fleet.3`. The full local-ci run passed both workflow jobs at metadata commit `79ccd55294e14cb2f914ec3d95d2bd7486270e12`. Runtime images retain source `07e5dff9`. GPT-6 Astra performed deployment verification; Claude Opus 5.5 reviewed runtime, release metadata and verifier changes in rounds R4 through R6.

The superseded prepared `v8.0.27-fleet.2` release built source `6376a061b448c62f099e0d48dcc480f9f5b8da59`. Cooldown responses omit `Retry-After` when the wait exceeds one minute, while retaining HTTP 429 and the full reset time in the JSON body. This prevents Codex 0.162.1 from sleeping for days on that response. It does not revalidate saved cooldowns. Both platform images passed isolated health, plugin, and analytics checks with no production credentials. Fleet.3 includes the later fixes and replaces this candidate.

The previous fleet.1 source is `d4fa77254e2922a834f6f97ddac0d7a88249b9ad`, based on upstream v8.0.27. Fleet.3 retains its local Kimi model fallback feature. Historical October 15 pre-deployment backups are `/Users/rever/cliproxy/ops/runtime/v8.0.27-fleet.3/backup-20261015T213909Z` and `/home/andrew/cliproxy/releases/v8.0.27-fleet.3/backup-20261015T213909Z`. Each private directory contains a receipt with the previous image, file hashes, permissions and presence. No OAuth credential directory is replaced during upgrade or rollback.

The following rollback record applies only to the October 15 fleet.3 deployment. First preserve the failed runtime configuration in a new private directory, stop only the proxy, and restore the backed-up Compose, `.env`, configuration and deployment metadata on that host. Restore the Mac's backed-up `docker-compose.override.yml` too. Both hosts had `.env` files before fleet.3; their image selections must be restored. Use the receipt to distinguish pre-existing files from metadata added during this deployment, and move added metadata into the failed-release backup. Recreate with `docker compose up -d --no-deps --pull never --no-build cli-proxy-api`, then run the restored verifier and a real client request. Preserve newly refreshed OAuth files. The retained Mac image is `sha256:1914227451c32a2e19cc3c1919c8e53fe48507dc2a09a2f0f1d76563bdae361e`. The retained Will image is `sha256:cff34aadce0684523ca94d7829be961954ce1bebfba7c8c3fb847c50b7281e0a`.

Tailscale Serve can remain in place during an application rollback. To remove only the new private route, use `sudo tailscale serve --tcp=8317 off` on Will. Do not reset Serve: HTTPS 443 belongs to T3. Revert T3 routes through `server.updateSettings` or the app settings, preserving secrets in the app's secret store.

### Enable or roll back Codex failover

It was enabled on November 18, 2026 (see the
[activation record](evidence/live-activation-20261118/README.md)). These steps stay
as the procedure and the rollback. Enable it only after the [Mac bundle cutover](#mac-ops-bundle-cutover)
has passed, so T3 runs the launcher from the bundle and never from the
checkout. The T3 path is
`/Users/rever/cliproxy-live/ops/codex_fallback_launcher.mjs`. The launcher
writes its decision log under the instance root, not inside the bundle.

1. After review and CI, obtain Andrew's live promote phrase for the T3
   profile change. Check that both hosts accept the profile's existing client
   key and serve the model IDs used by the profile.
2. From a Mac checkout at the shipped commit, run the local closed-port
   test. The two printed commits must match.

   ```sh
   jq -r '"shipped  " + .commit' "$HOME/cliproxy-live/ops/bundle-manifest.json"
   printf 'checkout %s\n' "$(git rev-parse HEAD)"
   node --test --test-name-pattern='connection refusal' ops/codex_fallback_launcher.test.mjs
   ```

3. Use those [profile settings](README.md#codex-failover) on a temporary
   copy of `codex_cliproxy` for a closed-port T3 drill. Generate a closed
   loopback URL and a separate decision log:

   ```sh
   node -e 'const s = require("node:net").createServer(); s.listen(0, "127.0.0.1", () => { const {port} = s.address(); s.close(() => console.log("http://127.0.0.1:" + port + "/v1")); });'
   codex_drill_dir=$(mktemp -d)
   printf '%s/codex-failover.jsonl\n' "$codex_drill_dir"
   ```

   Replace only the copy's primary `base_url` value with the printed
   loopback URL and set its `CLIPROXY_CODEX_FAILOVER_LOG` to the printed file.
   Note the time, start a new session on the copy, and check that the approved
   smoke request completes through the Mac. Run
   `cat "$codex_drill_dir/codex-failover.jsonl"` and match the decision by
   `"subcommand":"app-server"` and the `ts` for that session start. Check that
   the matching line has `"selected":"fallback"` and `"reason":"fallback_healthy"`.
   End that session and remove the temporary profile.
4. Apply the [profile settings](README.md#codex-failover) to
   `codex_cliproxy` in T3 Settings, with its original Will launch arguments.
   Note the time and start a fresh session while Will is healthy. In
   `ops/runtime/fleet/codex-failover.jsonl`, match `"subcommand":"app-server"`
   and the `ts` for that session start. Check that the matching line has
   `"selected":"primary"` and `"reason":"primary_healthy"`.

To roll back, restore `config.binaryPath` to `/opt/homebrew/bin/codex` and
remove `CLIPROXY_FALLBACK_URL` and `CODEX_REAL_BINARY` from that profile's
environment. Save the profile and use a fresh session. A session already
running stays on the host it started with until its Codex process exits.

## Quitting Docker on the Mac

Run these commands on the Mac from the shipped CLIProxy bundle. Keep the Mac on.
T3 and its agent sessions still run there.

```sh
python3 ~/cliproxy-live/ops/fleetctl.py mac status
python3 ~/cliproxy-live/ops/fleetctl.py mac pause
# When the Mac fallback is needed again:
python3 ~/cliproxy-live/ops/fleetctl.py mac resume
python3 ~/cliproxy-live/ops/fleetctl.py mac status
```

`pause` requires all of the following unless you pass `--force`:

- Will passes health checks over SSH and at the client origin in the T3
  `claude_cliproxy` profile's `CLIPROXY_BASE_URL`.
- If the monitor's `health.json` is no more than 20 minutes old, it reports
  Will as `ok`.
- No Mac-only T3 sessions are running. The check looks for a Claude launcher
  with a loopback base URL and no fallback, and for a Codex app-server on the
  Mac proxy.
- The shipped Mac bundle supports the pause marker in both the watchdog and
  the monitor.

Any live Docker lease blocks `pause`, including with `--force`. Ask each owner
to release their lease. To override deliberately, pass `--break-lease ID` for
each live lease and one `--break-reason 'why'`. The command records the reason
and container list with the broken leases and in the pause marker. An unreadable
lease file counts as live. If the lease directory itself is unreadable, restore
access before attempting a pause.

`pause` lists every running Docker Desktop container and any expired lease
that its owner has yet to release. `--yes` skips confirmation only when no
expired leases remain. Without a terminal, as from an agent or a script, `pause`
refuses while an expired lease is recorded: its owner releases it, or a person
runs `pause` in a terminal and confirms. An already-paused Mac with Docker down
needs no confirmation. Quitting Docker Desktop stops every container. On
November 21 the list also included `slk`, `staging-track` and the CodeOne wiki
backend. The command rechecks under a lock and writes
`ops/runtime/fleet/mac-paused.json` under the Mac instance root. It saves the
`cli-proxy-api` container's restart policy and sets it to `no` before quitting
Desktop, so an unrelated Docker start can leave the proxy off. If Docker is
already down, the command records the pause without starting the engine or
changing the restart policy.

While paused, `claude_cliproxy` keeps working through Will. New
`codex_cliproxy` and Kimi lean sessions start on Will and have no working
fallback if Will is down at startup. Named-account profiles work only while
Will is up. `claude_cliproxy_mac` and `codex_cliproxy_mac` use only the Mac
proxy, so they do not work while paused.

`resume` lists any live leases and requires `--yes-leases` to enable Mac recovery
during their use windows. It starts Docker Desktop if needed, restores the saved
restart policy and starts the proxy container, then clears the marker and waits
for the Mac proxy to become healthy. If the container is missing, the watchdog's
Compose recovery recreates it after the marker clears. `status` shows the marker,
whether the restart policy is recorded as disabled, Docker engine state, leases,
and both hosts' health.

### Mac Docker-use leases

Run Docker work on Will by default. Before deliberately using Mac Docker for
a workload, acquire a lease and share its ID and expiry with the owning thread.
Acquire records the use window. Start Docker separately if needed. If Mac
recovery is paused and `mac status` does not say `Mac proxy restart policy:
recorded as disabled`, run `mac proxy-off` right after starting Docker. It
disables the restart policy and stops only `cli-proxy-api`.

```sh
python3 ~/cliproxy-live/ops/fleetctl.py mac lease acquire \
  --thread THREAD --project PROJECT --purpose 'what will run' --why-mac 'why it needs M5'
python3 ~/cliproxy-live/ops/fleetctl.py mac lease list
python3 ~/cliproxy-live/ops/fleetctl.py mac lease renew ID --hours 3
python3 ~/cliproxy-live/ops/fleetctl.py mac lease release ID --thread THREAD
```

The default is three hours and the maximum is 12 hours from acquire or renewal.
Renew before expiry, or acquire a new lease after expiry. Keep secrets, prompts,
and paths to request logs out of lease text. When your work finishes, release the
lease, then run `mac pause` if `mac lease list` shows no other live lease. A lease
protects only runs that acquired one, and it guards against a fleet pause or a
watchdog Desktop restart. Direct Docker commands, a menu Quit, and a reboot can
still interrupt the workload.

## Health and quota monitor

One job on the Mac checks both proxies and does a TCP connect from inside each
container to the provider hosts every 300 seconds. It reads Codex, Kimi and
Z.ai quota each tick, Claude quota once at least 840 seconds have passed since
its last Claude poll (about every 900 seconds, and on the first tick after the
Mac wakes), and compares parity hourly. It uses the supported usage endpoints and sends no
inference requests. Kimi's usage reply sometimes omits its weekly and monthly entries;
that tick then records only the 5-hour window. Kimi's reply took about 10.5 seconds
on November 19, so each quota read may wait up to 20 seconds. Open CLIProxyBar for a
live glance. Its Z.ai rows read the Coding Plan's credit windows through a local,
unpublished parser fix (November 19), which an upstream update would drop. Its Will
entry still uses Will's raw address.

The monitor sends a text when Will becomes unreachable, Will's egress fails,
the Mac proxy goes down, or parity drifts. Opening and closing these alerts
takes two consecutive matching samples. An unknown result breaks the streak,
and parity counts only when a new comparison runs. An SSH-only Will failure
reports lost SSH access from the Mac. When Will's proxy is down and the Mac's
is up, the text says new `codex_cliproxy` sessions start on the Mac and open
ones need a restart or `codex_cliproxy_mac`, because the Codex wrapper picks a
host only at session start. A Will egress failure leaves `/healthz` green, so
that text advises selecting the `_mac` profile for Codex-family. The monitor also texts when an account
crosses 90% of a known weekly or monthly quota, becomes capped, or enters a
proxy quota cooldown without a known active cap. It texts once when a Claude,
Codex, Kimi or Z.ai login on either host can no longer renew. That warning
names the time the access token expires, because the proxy keeps an unexpired
token serving after the refusal, and re-arms after a fresh login. The monitor remembers caps
across deferred readings. The cooldown alert re-arms an hour after the
latest observed cooldown ends. Transitions in one tick share
a text. The first tick at or after 09:00 Mac local time sends the day's
summary. It includes quota resets, outages observed since the last summary,
and the previous Mac-local calendar day's Claude and Codex `app-server`
starts on the Mac fallback. Each launcher records a start after selecting
fallback and receiving Node's `spawn` event. This confirms the OS started
the child process. Application readiness and upstream requests are separate.
The monitor reads `failover-starts-YYYY-MM-DD.jsonl` and
`codex-failover-starts-YYYY-MM-DD.jsonl` for the UTC dates that overlap that
local day. It also reads the original undated start logs, which stay in place.
Each read uses the file size at open and bounded memory. Routing decisions
are recorded separately. The monitor skips malformed, incomplete, and
oversized rows. A missing log contributes zero and an unreadable log makes
the count unavailable. A launcher write failure emits a warning to stderr.
If the Mac was asleep, the next tick catches up that day's summary. Z.ai windows are named by type
and length (`credits-5h`, `credits-1w`, `mcp-monthly`) using the unit codes in
CodexBar's Z.ai plugin, so a weekly Z.ai window warns at 90%. Unknown codes keep
an opaque name, and windows of unknown length or between a day and a week alert
only when capped. Each host's quota reads stop 55 seconds after its collection
starts, inside Will's 63-second limit. Accounts not read by then show
`quota-deferred` and keep their remembered caps, and Will polls any account the
Mac deferred.
The summary includes those readings and any published reset timestamps. On
a tick that defers Claude, it can include a Claude reading less than 35 minutes
old, with its observation time.

While the [Mac fallback is paused](#quitting-docker-on-the-mac), the monitor
reports the Mac as `paused`, sends no Mac-down texts, and skips parity and
collection from the Mac. If Will's proxy is unreachable, the monitor sends
this text. If Will is unreachable over SSH, the text starts with "Will is not
reachable over SSH from the Mac." If Will's egress fails, the text names the
affected providers. Both end with the same `mac resume` advice.

> Will proxy unreachable and the Mac fallback is paused. Run `python3 ops/fleetctl.py mac resume` on the Mac. Open Codex sessions and named-account profiles stay on Will.

### Install or resume on the Mac

Install it after the [Mac bundle cutover](#mac-ops-bundle-cutover), from a
bundle shipped at a commit that contains this monitor. `ops/fleet/bundle.txt`
lists the monitor, its probe helper, the chart, the plist,
`claude_usage_resets.py`, and the `fleetctl.py` contract inputs. Install and
bootstrap the LaunchAgent only after Andrew approves the live change. Its
first run can text Andrew. The job uses the existing Text Me LaunchAgent's
default recipient. The job runs Apple's `/usr/bin/python3` (Python 3.9):
under launchd, macOS Local Network privacy refuses SSH to Will from Homebrew's
`python3` with `No route to host`, while Apple's interpreter is allowed. Keep the
monitor's modules compatible with Python 3.9; `test_fleet_monitor.py` checks the
syntax. Little Snitch on the Mac must also allow `ssh` started by launchd jobs.

Before replacing a loaded monitor, follow
[Pause the monitor for maintenance](#pause-the-monitor-for-maintenance).
For an install or reinstall, copy the shipped plist:

```bash
bash <<'BASH'
set -euo pipefail
bundle="$HOME/cliproxy-live/ops"
agent="$HOME/Library/LaunchAgents/com.rever.cliproxy-fleet-monitor.plist"
plutil -lint "$bundle/com.rever.cliproxy-fleet-monitor.plist"
curl --noproxy '*' --fail --silent --show-error --max-time 5 http://127.0.0.1:8787/health
install -m 644 "$bundle/com.rever.cliproxy-fleet-monitor.plist" "$agent"
BASH
```

Install or resume by bootstrapping the installed monitor plist. Wait for a new
completed monitor snapshot before clearing the heartbeat maintenance hold.
If the wait fails, inspect the monitor log and LaunchAgent status. The hold
expires on its own, so the heartbeat can still catch a monitor left stopped.
A heartbeat can retry a pending text from an earlier outage after the hold.
The maintenance command waits up to 30 seconds for an active relay run. If it
still reports that the relay is running, retry the command after that run
ends; a failed clear leaves the hold in place until it expires.

```bash
bash <<'BASH'
set -euo pipefail
domain="gui/$(id -u)"
agents="$HOME/Library/LaunchAgents"
health="$HOME/cliproxy/ops/runtime/fleet/health.json"
heartbeat="$HOME/cliproxy-live/ops/fleet_heartbeat.py"
started=$(/usr/bin/python3 -c 'import time; print(time.time_ns())')
launchctl bootstrap "$domain" "$agents/com.rever.cliproxy-fleet-monitor.plist"
/usr/bin/python3 - "$health" "$started" <<'PY'
from datetime import datetime
import json
import os
from pathlib import Path
import sys
import time

health = Path(sys.argv[1])
started = int(sys.argv[2])
deadline = time.monotonic() + 180
while time.monotonic() < deadline:
    try:
        with health.open(encoding="utf-8") as snapshot:
            value = json.load(snapshot)["checked_at"]
            written = os.fstat(snapshot.fileno()).st_mtime_ns
        checked_at = datetime.fromisoformat(value.replace("Z", "+00:00"))
        if (written >= started and checked_at.tzinfo is not None
                and started // 10**9 <= checked_at.timestamp() <= time.time()):
            print("Fresh monitor snapshot", checked_at.isoformat())
            break
    except (OSError, ValueError, KeyError, TypeError, AttributeError, OverflowError):
        pass
    time.sleep(2)
else:
    sys.exit("Monitor did not publish a new snapshot. The heartbeat hold will expire on its own.")
PY
launchctl print "$domain/com.rever.cliproxy-fleet-monitor"
if [ -f "$heartbeat" ] || launchctl print "$domain/com.rever.cliproxy-fleet-heartbeat" >/dev/null 2>&1; then
  /usr/bin/python3 -I -B "$heartbeat" maintenance --minutes 0
fi
BASH
```

After the first run, read the three output files below. Confirm that both
hosts have a result when run by launchd, and that the per-provider account
rows and Text Me status match what is available. To collect manually with
notifications disabled, [pause for maintenance](#pause-the-monitor-for-maintenance)
first and run:

```sh
CLIPROXY_ROOT="$HOME/cliproxy" /usr/bin/python3 -B "$HOME/cliproxy-live/ops/fleet_monitor.py" --no-notify
```

For a current Claude reading, run `python3 ops/claude_usage_resets.py status`
from the checkout. `ops/runtime/fleet/quota-history-YYYY-MM.jsonl` is history.
The monitor tracks its own read deadlines in `monitor-state.json`. A 429
defers that account for at least 20 minutes, and a Will SSH failure leaves
Mac polling available. The reset tool reads usage independently of the
monitor. Allow at least 300 seconds between usage reads of the same account.
Keep `monitor-state.json` with the history to preserve account labels, polling
deadlines and alert state.

For a different notifier, add `CLIPROXY_FLEET_NOTIFY_COMMAND` to
`EnvironmentVariables` in the tracked `ops/com.rever.cliproxy-fleet-monitor.plist`
in a reviewed change, ship it, and reinstall with the block above. Do not edit
the installed plist in place: P0 requires it to match the shipped copy, and a
reinstall replaces it. Use an absolute executable path and optional quoted
arguments. The command receives the text on stdin
and returns zero upon acceptance. If Text Me confirms failure or the
connection cannot be opened, the monitor retries pending alerts and the
day's summary on the next tick. Outcomes after an interrupted write or
response are recorded as unconfirmed and consumed to avoid duplicate texts.
A nonzero exit from a custom notifier is also unconfirmed. Delivery status
is in `health.json`, and failures are logged to
`~/Library/Logs/cliproxy-fleet-monitor.log`.

### Pause the monitor for maintenance

For approved maintenance, including a Claude usage watch, set a heartbeat hold
before unloading the monitor. Leave the heartbeat loaded. Choose the hold
duration for the approved maintenance window, from 1 to 240 minutes. If the
watch dies or the hold expires before the monitor returns, the heartbeat can
alert on a stale monitor. When maintenance ends, follow
[Install or resume on the Mac](#install-or-resume-on-the-mac) with the
installed monitor plist.
The maintenance command waits up to 30 seconds for the relay lock. If it
still fails because the relay is running, retry the pause block after that
run ends. The failed block leaves the monitor loaded.

```bash
bash <<'BASH'
set -euo pipefail
domain="gui/$(id -u)"
hold_minutes=120
heartbeat="$HOME/cliproxy-live/ops/fleet_heartbeat.py"
if [ -f "$heartbeat" ] || launchctl print "$domain/com.rever.cliproxy-fleet-heartbeat" >/dev/null 2>&1; then
  /usr/bin/python3 -I -B "$heartbeat" maintenance --minutes "$hold_minutes"
fi
job="$domain/com.rever.cliproxy-fleet-monitor"
if launchctl print "$job" >/dev/null 2>&1; then
  launchctl bootout "$job"
else
  status=$?
  if [ "$status" -ne 113 ]; then
    printf 'LaunchAgent lookup failed for %s with exit %s\n' "$job" "$status" >&2
    exit "$status"
  fi
  printf '%s was already unloaded\n' "$job"
fi
BASH
```

The monitor unload applies to the current GUI session. After a reboot or
login, check both jobs before continuing maintenance.

### Install the independent heartbeat watcher

A separate M5 LaunchAgent checks the timestamp in the monitor's
`health.json` every five minutes. Staleness requires 20 minutes of age and
20 minutes since the Mac last woke or booted. The relay sends the timestamp
to Mint over the existing tailnet SSH connection to record what Mint saw.
Mint serves this check on demand; it has no scheduled check of `synced_at`
or configured alert delivery independent of the M5. A missing Mint monitor
timestamp cannot confirm that the M5 snapshot is fresh.

When Mint cannot confirm a snapshot, the M5 judges its age locally using
the same 20-minute threshold. A stale snapshot triggers a text with its age
and the Mint failure. A missing or invalid snapshot uses the last readable
timestamp, or the first check time if none exists. The M5 must also have
been awake for more than 20 minutes. The relay holds alerts while it cannot
read the current wake time.

The snapshot timestamp identifies an alert episode. The relay persists each
attempt before sending and stops after an acknowledgment or two attempts
that could have sent a text. A failed connection or a confirmed pre-send
refusal leaves the send budget available. A pending text can still retry
after a fresh snapshot because it describes the earlier detection. If a new
outage supersedes a pending text, the relay reports that via Notification
Center. A malformed receipt exhausts a stale snapshot's budget and is cleared
for a fresh snapshot. Both sends use the same text and idempotency key.
Text Me currently ignores that key, so a lost acknowledgment can still
produce one duplicate. Sending requires an awake M5 and a reachable Text
Me service.

The M5 relay logs failed checks and delivery attempts to
`~/Library/Logs/cliproxy-fleet-heartbeat.log`. It also asks macOS Notification
Center to report a sustained Mint failure or a failed Text Me attempt.
It also warns once after 20 awake minutes of unsuccessful or unconfirmed
monitor notification delivery, even while monitor snapshots remain fresh.
A confirmed successful monitor delivery rearms that warning. This watches
the monitor's recorded delivery outcomes; it does not test an idle Text Me
service before a notification is attempted. These monitor delivery warnings
do not fail the relay's exit status. Relay state, wake-time, Mint sync and
the relay's own pending text still determine that status.
Its observations and current delivery receipt are in
`ops/runtime/fleet/heartbeat-watch.json` and
`ops/runtime/fleet/heartbeat-alert.json` under the instance root.

The watcher shares the M5, its GUI login session and Text Me service with
the monitor. A powered-off, hung, logged-out or sleeping M5 cannot run this
watcher or show its desktop warnings. Nothing independently checks whether
the relay itself is loaded and syncing. Mint's `synced_at` could support a
separately approved remote watchdog with an independent notification path;
Backlog TASK-224 tracks the Mint watchdog. Andrew owns the choice of an
independent delivery channel and approval for its live activation.

After live approval, run this block from the source checkout on the M5
at the merged commit. The preflight checks the committed plist and Text Me
before shipping. It verifies the Mint helper and shipped plist before
replacing a loaded LaunchAgent. Immediately before bootstrap it requires a
loaded monitor and a snapshot at most ten minutes old. Clear any maintenance
hold after confirming a fresh snapshot, or wait for it to expire before install.
Before shipping, the block saves the installed watcher inputs and previous
bundle manifest in a private recovery directory under the instance runtime.
If ship fails with those watcher inputs unchanged, the previously loaded
watcher stays enabled and loaded. Changed or unverified inputs, or a failure
after LaunchAgent replacement begins, disable and unload the unqualified
relay. Keep the printed recovery directory for diagnosis and rollback.

```bash
bash <<'BASH'
set -euo pipefail
commit=${HEARTBEAT_COMMIT:-$(git rev-parse HEAD)}
mint=olerever@mint
ssh_opts=(-o BatchMode=yes -o ConnectTimeout=5 -o HostKeyAlias=mint.local -o StrictHostKeyChecking=yes)
label=com.rever.cliproxy-fleet-heartbeat
agent="$HOME/Library/LaunchAgents/$label.plist"
domain="gui/$(id -u)"
job="$domain/$label"
bundle="$HOME/cliproxy-live/ops"
runtime="$HOME/cliproxy/ops/runtime/fleet"
umask 077
mkdir -p "$runtime"
recovery=$(mktemp -d "$runtime/heartbeat-install.XXXXXXXX")
printf 'Heartbeat recovery directory: %s\n' "$recovery"
stage="$recovery/stage"
mkdir "$stage"
qualification_pending=0
ship_pending=0
previous_loaded=0

cleanup() {
  status=$?
  if [ "$ship_pending" -eq 1 ] && [ "$qualification_pending" -eq 0 ]; then
    if [ "$previous_loaded" -eq 1 ] &&
       cmp -s "$recovery/fleet_heartbeat.py" "$bundle/fleet_heartbeat.py" &&
       cmp -s "$recovery/$label.plist" "$bundle/$label.plist" &&
       cmp -s "$recovery/installed.plist" "$agent"; then
      printf 'Ship stopped with watcher inputs unchanged. Preserving the previous loaded watcher.\n' >&2
    else
      qualification_pending=1
    fi
  fi
  if [ "$qualification_pending" -eq 1 ]; then
    printf 'Heartbeat qualification failed. Disabling and unloading the relay.\n' >&2
    launchctl disable "$job" || printf 'Could not disable %s\n' "$job" >&2
    if launchctl print "$job" >/dev/null 2>&1; then
      launchctl bootout "$job" || printf 'Could not unload %s\n' "$job" >&2
    else
      lookup_status=$?
      if [ "$lookup_status" -ne 113 ]; then
        printf 'Could not verify that %s is unloaded (exit %s)\n' "$job" "$lookup_status" >&2
      fi
    fi
  fi
  rm -rf "$stage" || printf 'Could not remove staging directory %s\n' "$stage" >&2
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

git show "${commit}:ops/$label.plist" > "$stage/$label.plist"
plutil -lint "$stage/$label.plist"
curl --noproxy '*' --fail --silent --show-error --max-time 5 \
  --output /dev/null http://127.0.0.1:8787/health
python3 ops/fleetctl.py ship --host m5 --commit "$commit" --dry-run

for name in fleet_heartbeat.py "$label.plist" bundle-manifest.json; do
  if [ -f "$bundle/$name" ]; then
    cp -p "$bundle/$name" "$recovery/$name"
  fi
done
if launchctl print "$job" > "$recovery/previous-job.txt" 2>&1; then
  previous_loaded=1
  # A loaded watcher must have readable recovery inputs before any ship.
  cp -p "$agent" "$recovery/installed.plist"
  test -f "$recovery/fleet_heartbeat.py"
  test -f "$recovery/$label.plist"
  test -f "$recovery/bundle-manifest.json"
else
  status=$?
  [ "$status" -eq 113 ] || exit "$status"
fi

git show "${commit}:ops/fleet_heartbeat.py" > "$stage/fleet_heartbeat.py"
helper_digest=$(shasum -a 256 < "$stage/fleet_heartbeat.py")
helper_digest=${helper_digest%% *}
ssh "${ssh_opts[@]}" "$mint" "set -- $helper_digest;" '
set -eu
umask 077
target="$HOME/.local/lib/cliproxy-fleet-heartbeat"
install -d -m 700 "$target"
staged=$(mktemp "$target/fleet_heartbeat.py.XXXXXXXX")
trap '\''rm -f "$staged"'\'' EXIT
cat > "$staged"
printf "%s  %s\n" "$1" "$staged" | sha256sum -c -
mv -f "$staged" "$target/fleet_heartbeat.py"
' < "$stage/fleet_heartbeat.py"
mint_watch='/usr/bin/python3 -I -B ~/.local/lib/cliproxy-fleet-heartbeat/fleet_heartbeat.py watch'
ssh -n "${ssh_opts[@]}" "$mint" "$mint_watch" >/dev/null

ship_pending=1
python3 ops/fleetctl.py ship --host m5 --commit "$commit" --apply
plutil -lint "$bundle/$label.plist"
qualification_pending=1
if launchctl print "$job" >/dev/null 2>&1; then
  launchctl bootout "$job"
else
  status=$?
  if [ "$status" -ne 113 ]; then
    printf 'LaunchAgent lookup failed with exit %s\n' "$status" >&2
    exit "$status"
  fi
fi
install -m 644 "$bundle/$label.plist" "$agent"
before_sync=$(ssh -n "${ssh_opts[@]}" "$mint" "$mint_watch" | /usr/bin/python3 -c 'import json, sys; print(json.load(sys.stdin)["synced_at"] or 0)')
# Mint records seconds. Give the first relay run its own sync timestamp.
sleep 1
launchctl enable "$job"
started=$(date +%s)
launchctl print "$domain/com.rever.cliproxy-fleet-monitor" >/dev/null
before_snapshot=$(/usr/bin/python3 -I -B - "$bundle/fleet_heartbeat.py" "$runtime" <<'PY'
from pathlib import Path
import runpy
import sys
import time

snapshot_epoch = runpy.run_path(sys.argv[1])["snapshot_epoch"]
snapshot = snapshot_epoch(Path(sys.argv[2]))
if snapshot is None or not 0 <= int(time.time()) - snapshot <= 600:
    sys.exit("Monitor snapshot missing, invalid, or older than ten minutes.")
print(snapshot)
PY
)
launchctl bootstrap "$domain" "$agent"

exit_code=
for attempt in {1..30}; do
  job_status=$(launchctl print "$job")
  if awk '$1 == "runs" && $3 == 1 {ran = 1}
          $1 == "state" && !state++ {stopped = ($3 == "not" && $4 == "running")}
          END {exit !(ran && stopped)}' <<< "$job_status"; then
    exit_code=$(awk '$1 == "last" && $2 == "exit" && $3 == "code" {print $5}' <<< "$job_status")
    break
  fi
  sleep 2
done
if [ "$exit_code" != 0 ]; then
  printf 'Expected first relay run to exit 0. Observed %s.\n' "${exit_code:-no completed run}" >&2
  exit 1
fi

ssh -n "${ssh_opts[@]}" "$mint" "$mint_watch" | /usr/bin/python3 -c '
import json
import sys
import time

record = json.load(sys.stdin)
started, before_sync, before_snapshot = map(int, sys.argv[1:])
now = int(time.time())
synced_at = record["synced_at"]
snapshot = record["checked_at"]
if (record["status"] != "fresh" or type(synced_at) is not int
        or synced_at <= before_sync or not started - 60 <= synced_at <= now + 60
        or type(snapshot) is not int or snapshot < before_snapshot
        or not 0 <= now - snapshot <= 1200):
    sys.exit("Mint has no fresh snapshot from the first relay run.")
print("First relay exit 0. Mint sync and snapshot verified.", synced_at, snapshot)
' "$started" "$before_sync" "$before_snapshot"
qualification_pending=0
ship_pending=0
BASH
```

The verification allows up to 60 seconds of clock skew and requires a new
Mint sync after the previous relay was unloaded. If qualification fails, the
block disables and unloads the new relay. Keep the recovery directory and M5
and Mint receipts private for diagnosis. Resolve any cleanup error before
re-enabling the job. The block preserves the watch state, alert receipt,
maintenance hold and Mint mirror; do not remove them to force qualification.

After fixing the failure, rerun the full installation block from the same
clean, reviewed checkout to resume the candidate and repeat all qualification
checks. Do not just enable the failed job. To restore the previous bundle
instead, obtain rollback approval for that bundle and read its exact commit
from the saved manifest. Use the printed recovery directory, not a guessed
path:

```bash
recovery='/paste/the/printed/heartbeat-install.directory'
HEARTBEAT_COMMIT=$(/usr/bin/python3 -I -B - "$recovery/bundle-manifest.json" <<'PY'
import json
from pathlib import Path
import re
import sys

commit = json.loads(Path(sys.argv[1]).read_text())["commit"]
if not isinstance(commit, str) or not re.fullmatch(r"[0-9a-f]{40,64}", commit):
    sys.exit("Recovery manifest has no valid previous commit. Keep the relay disabled.")
print(commit)
PY
) && export HEARTBEAT_COMMIT
```

Confirm that command succeeded, then rerun the full installation block above
in that shell. It ships `HEARTBEAT_COMMIT`, restores the matching Mint helper
and plist, and requires first-run exit 0 plus a new fresh Mint sync. Run
`unset HEARTBEAT_COMMIT` afterward. This restores the whole ops bundle, so
include any intervening ops changes in the rollback approval. If there is no
saved manifest, stop and select a previously reviewed bundle through the
normal approval process. A failed rollback also leaves the relay disabled
until the normal qualification succeeds.

For a separately approved one-text drill, start with no maintenance hold,
unload only the monitor, and leave the heartbeat loaded. Verify the received
text and acknowledged receipt. When the drill ends, use
[Install or resume on the Mac](#install-or-resume-on-the-mac) to restore the
monitor and verify a new snapshot.

If Mint's `watch` fails, first confirm the file
`~/.local/state/cliproxy-fleet-heartbeat/heartbeat.json` on Mint is malformed.
With separate approval, pause the relay and atomically rename that file to
an unused dated name in the same private directory. Keep the damaged file
as a receipt and preserve both M5 receipts. Confirm the monitor snapshot is
fresh before resuming the relay. Its next sync reconstructs Mint's mirror.

To roll back before shipping an older bundle, disable the relay
persistently and unload it if loaded. Remove the installed plist so P0
can verify the older manifest, and keep the private receipt for diagnosis.

```bash
bash <<'BASH'
set -euo pipefail
label=com.rever.cliproxy-fleet-heartbeat
job="gui/$(id -u)/$label"
launchctl disable "$job"
if launchctl print "$job" >/dev/null 2>&1; then
  launchctl bootout "$job"
else
  status=$?
  [ "$status" -eq 113 ] || exit "$status"
fi
rm -f "$HOME/Library/LaunchAgents/$label.plist"
BASH
```

### Read the reports or chart the history

```sh
runtime="$HOME/cliproxy/ops/runtime/fleet"
python3 -m json.tool "$runtime/health.json"
python3 -m json.tool "$runtime/latest.json"
tail -n 20 "$runtime/quota-history-$(date -u +%Y-%m).jsonl"
python3 "$HOME/cliproxy-live/ops/fleet_quota_chart.py" --days 14
```

`health.json` has the last tick's reachability and per-destination egress
results. `latest.json` has the last hourly parity comparison and that tick's
health. The JSONL history has one row per known account per tick, with all
observed quota windows nested under `windows`. Each window records percent
used, reset and cap state. Each row identifies the source host and any proxy
cooldowns by host. A row with unavailable quota has an empty window list.
History rotates at the start of each UTC month into
`quota-history-YYYY-MM.jsonl`. Monthly files are retained until you remove
them. The chart defaults to seven days, opens only the monthly files that
overlap the requested range, and writes `quota-chart.html` beside the history.
Use `--history` with an explicit filename to chart an older flat JSONL file.
Use `--account` to select a label or provider, `--window` to select a
window, and `--output` to choose a file.

## Operations on November 18, 2026

These changes are live but are not part of a release. Of the changes below, only the parity cleanup touched the release manifest, to update its config fingerprint pins.

- **Claude date timezone.** Both hosts set `claude-header-defaults.timezone: America/Los_Angeles` (Mac `upstream.claude.header-defaults.timezone`). The containers run in Asia/Shanghai, so the cloaked date was a day ahead from 08:00 to 24:00 Pacific. Config only; `fleetctl parity` compares it on both hosts.
- **Client key rotation.** Two new CLIProxy client keys were added at the top of both hosts' key lists, and every client moved to them: the five Mac T3 Claude profiles, Will's T3 profile and `client.key`, the Codex token helper, and M1's Codex and OpenCode key files. The two old keys were removed on 2026-11-19 at the end of the 24-hour overlap (see [November 19](#operations-on-november-19-2026)). Review agents had printed them in their own transcripts. The as-run rotation scripts are in [evidence/key-rotation-20261118](evidence/key-rotation-20261118/README.md).
- **Provider keys.** A new Z.ai Coding Plan key ("CLIProxy fleet 2026-11-18") replaced the old one on both hosts and in CodexBar, and the old key was deleted in the Z.ai dashboard. OpenCode's `zai-coding-plan` credential (used by T3's `opencode` provider) also held the old key and was missed; GLM calls through it failed with "身份验证失败" (authentication failed) until it was replaced that evening with `opencode auth import` and `opencode auth switch`, the stale credential removed with `opencode auth logout`. A later Z.ai rotation must update it too. The NVIDIA key (then Mac only) was rotated the same day: "CLIProxy M5 2026-11-18" replaced "nvidia work" in the Mac config and `~/.config/nvidia/api.env`, a test request returned 200, and the old key was deleted. The new key expires on 2027-11-18 (NVIDIA's 12-month default).
- **Log archive.** The Mac archive moved from TheCloud, which was full, to Innie; see [the archive section](README.md).
- **Fleet design prechecks 0(b) and 0(c)** for the [design proposal](FLEET_DESIGN.md):
  - A refused connection or an unresolvable name fails in milliseconds. A silently dropped SYN on the Claude dial path waits about 133 to 135 seconds per dial (Mac 132.7 s, Will 135.1 s), because that dial has no connect bound. Both kernels accept the container sysctl `net.ipv4.tcp_syn_retries`: at 2 a dial fails in about 7 seconds, at 3 in about 20. With three credentials and `request-retry: 3` the worst case at 2 is still about 86 seconds, above the design's 30-second target. Both Compose files now set `sysctls: net.ipv4.tcp_syn_retries: 2`. A container picks it up only when it is recreated. Both were recreated later on November 18 (see the parity cleanup below), so the setting is live on both hosts. Will's verifier (`ops/instances/will/verify_live.py`) reports `compose_sysctls_drift` if Will's Compose copy lacks the setting and `container_sysctls_drift` if the running container does. The Mac verifier has no sysctl check; read `/proc/sys/net/ipv4/tcp_syn_retries` inside the container.
  - Traffic never stayed quiet for two consecutive windows: across 80 windows of 15 seconds per host, a 1 KiB per window floor on the two-window gate would have blocked all 79 deploy checks on each host. The design's pre-deploy activity gate needs a different approach before it is used.
- **Claude pool failover** ([design](FLEET_DESIGN.md) unit 3), approved by Andrew ("Ship it now"):
  - PR #13 (`2994de5f`, `net.ipv4.tcp_syn_retries: 2` in both Compose files) and PR #14 (`55f33d16`, launcher failover) were squash-merged after four review rounds by Claude Fable 5.2 and Claude Opus 5.5 and a passing local-ci gate.
  - About 12:53 Pacific the Mac checkout moved to `55f33d16`. The changed files that exist in Will's copied tree (launcher, `configure_claude_pool.mjs`, `FLEET.md`, Will's policy, verifier and both Compose copies) were replaced on Will, with backups in `~/cliproxy/ops/runtime/ship-20261118/prev/`. The launcher's sha256 starts with `dd3947a1` on both hosts, matching `55f33d16`. No container was restarted.
  - `claude_cliproxy` then got the tailnet-name primary and the Mac fallback through `server.updateSettings`. Its API key, its `config` block and every other profile were unchanged; private before and after settings are under `ops/runtime/fleet-design-20261117/ship-20261118/t3/` on the Mac.
  - Checks: the strict preconditions held (the first new client key from the rotation above accepted on both hosts, `fleetctl parity` reporting `equal` with no exception on Claude rows). A throwaway launcher with the Mac as fallback answered `count_tokens` from the fallback for a closed port, an unresolvable name, a rejected TEST-NET address (all in under 0.5 s) and two blackholed addresses (3.4 s, the health-probe bound), and from the primary for Will by name. The installed launcher answered as before, without an `X-CLIProxy-Host` header, for the Mac pool, the named `t3-gmail` route and Will's profile on Will. A new T3 session on `claude_cliproxy` answered the check prompt, and a second new session's launcher carried the new variables and held its upstream connection to Will while it ran.
  - Will's verifier reported `container_sysctls_drift` until Will's container was recreated at 23:19:06Z the same day (parity cleanup below). It now reports ok.
  - Roll back on Andrew's instruction, since both hosts passed. Run `node ops/set_pool_fallback.mjs --base-dir ~/.t3 --profile-id claude_cliproxy --primary <origin> --no-fallback --backup-dir <new-private-dir>` with the client key this profile already uses on stdin ([README](README.md#host-failover-for-the-shared-pool)). Before it opens a T3 session, the tool checks that key with `GET /v1/models` against the primary and, when `--fallback` is given, the fallback, and stops unless each returns HTTP 200 (`--no-key-check` skips the check). New sessions then use Will only, and running sessions keep failover until they end. To undo the name change too, pass the previous `CLIPROXY_BASE_URL` from the private before settings as `--primary`. To repeat the drill, run `node ops/claude_failover_drill.mjs --primary http://127.0.0.1:1 --primary <primary-origin>`; it needs at least one `--primary` and exits 2 without one. Exit 0 means every run returned 200; check each line's `host` for the side that answered. To restore the previous launcher, run `git -C ~/cliproxy checkout 0dca75ba -- ops/claude_account_launcher.mjs` on the Mac (its sha256 then starts with `49bfed87`) and copy the launcher backup from `~/cliproxy/ops/runtime/ship-20261118/prev/` over `~/cliproxy/ops/claude_account_launcher.mjs` on Will. To drop the sysctl, which is now live, restore Will's Compose copies, policy and verifier from `prev/` together, run `git -C ~/cliproxy checkout 0dca75ba -- docker-compose.yml` on the Mac, and recreate each container. A recreate drops every open stream on that host.
- **Fleet design prechecks 0(a) and 0(f)**, all read-only ([evidence](evidence/fleet-design-prechecks-20261118/README.md)):
  - The Z.ai Coding Plan model list serves `glm-5.2` (with 4.5 to 5.3 and the 5.3 flash variants), so design question Q12 resolves to a direct alias on both hosts. Later that day the alias turned out to be answered by GLM-5.3, so it now maps to `glm-5.3` (parity cleanup below).
  - Will's extra `kimi-ai` credential belongs to the same Kimi user as the `kimi` credential on both hosts (equal hashed user ID) but signs in through `kimi.ai` instead of `kimi.com`. Whether the two endpoints share quota is not known. Later that day their usage counters matched, so they share one quota and the `kimi-ai` login was removed from Will (parity cleanup below).
  - T3 marks a provider ineligible only for static reasons: the instance is disabled, no adapter is registered, the driver failed to start, or the CLI failed to run. Will's health does not enter, so with Will down `claude_cliproxy` stays selectable and only the launcher can fail over.
  - With MagicDNS on, the Mac resolves `will.<tailnet>.ts.net` to Will's tailnet address and public resolvers answer NXDOMAIN for it. With Tailscale stopped, a launcher pointed at that name should fail the lookup at once and fail over. Tailscale was not stopped for this check, so that is not tested.
  - All six CLIProxy Claude profiles (five on the Mac, one on Will) run the launcher through `config.binaryPath`. `configure_claude_pool.mjs` edits only pool profiles and rewrites their whole environment; the three named profiles are edited with a `server.updateSettings` patch.
- **Parity cleanup** ([design](FLEET_DESIGN.md) unit 4 except `camoff-astra`), from about 15:00 Pacific, approved by Andrew and checked by Claude Opus 5.5 in T3. CLIProxy config edits were made in place on each host:
  - **Codex by name.** The Mac's `codex_cliproxy` ("CLIProxy pool · W") now sets `model_providers.cliproxy.base_url` to `http://will.<tailnet>.ts.net:8317/v1` in its launch args, in place of `http://100.98.74.67:8317/v1`. No other field changed. The reason is the one for `claude_cliproxy` ([Running fleet](#running-fleet)). Check: a new session's `codex app-server` carried the name, and Will logged its `/v1/responses` requests. M1 and CLIProxyBar's Will entry still use the raw address.
  - **NVIDIA on Will.** The NVIDIA provider (static key) and its three aliases (`nvidia-nemotron-3-ultra`, `nvidia-nemotron-3.5-lightning`, `nvidia-minimax-m3.1-flash`) were added to Will's legacy-layout config (`openai-compatibility`, `api-key-entries`). Check: one test request per alias on Will returned 200 from the expected upstream model; the responses' `model` fields were `nvidia/nemotron-3-ultra-550b-a55b`, `nvidia/nemotron-3.5-lightning-30b-a3b` and `minimaxai/minimax-m3.1-flash`.
  - **`glm-5.2` maps to `glm-5.3`.** Z.ai's model list for the GLM Coding Plan still names `glm-5.2`, but Z.ai redirects `glm-5.2` and `glm-5.1` requests to GLM-5.3 on its side ([Z.ai](https://docs.z.ai/devpack/latest-model)). A direct `glm-5.2` alias answered correctly, but every reply named `glm-5.3`, and the Cursor plugin's `glm-5.2` entry on Will returned 503 `auth_not_found` (`providers=cursor`). At Andrew's request both hosts now map client ID `glm-5.2` to upstream `glm-5.3` on `zai-coding-plan`, so the request CLIProxy sends names the model that answers. Check: `/v1/models` lists `glm-5.2` owned by `zai-coding-plan` on both hosts. On the Mac, the request log of one `glm-5.2` request showed `glm-5.2` in `=== REQUEST BODY ===` and `glm-5.3` in `=== API REQUEST ===`. Will's stale Cursor registration (parity `P9/glm-5.2`) cleared after the container recreate. See [the GLM routing guide](GLM_ROUTING.md#glm-52-maps-to-glm-53).
  - **Quota plugin removed from Will.** `cliproxybar-quota` was written by Andrew's sessions on 2026-10-13 in his local CLIProxyBar branch (`~/cliproxybar`, upstream `darfink/cliproxybar`). It reads quota only for Grok browser and xAI accounts, which neither host has. It was disabled with `PATCH /v0/management/plugins/cliproxybar-quota/enabled` and `{"enabled":false}`, its config lines were removed, and its library was moved to a private backup on Will under `ops/runtime/parity-20261118/plugin-backup`. The [fleet monitor](#health-and-quota-monitor) supplies alerts, quota history, a daily summary and charts. CLIProxyBar stays for live glances.
  - **`kimi-ai` login removed from Will.** The management `api-call` `GET /coding/v1/usages` returned identical counters for the `kimi` login (`api.kimi.com`) and the `kimi-ai` login (`api.kimi.ai`): the same 5-hour reset time to the microsecond and the same monthly use (97.36% on November 18, resetting November 22). They share one Kimi quota, so `kimi-ai` added no capacity. Its auth file was moved to a private backup on Will under `ops/runtime/parity-20261118/auth-backup`. Check: Kimi on Will answered with the single `kimi` login afterwards (a `kimi-k3-256k` request returned 200 with the exact reply), and `fleetctl parity` no longer reports `P6/kimi-ai`. See [the Kimi routing recipe](KIMI_ROUTING.md).
  - **Containers recreated** on unchanged images: the Mac at 23:18:46Z and Will at 23:19:06Z (15:18 to 15:19 Pacific). Check: `net.ipv4.tcp_syn_retries` reads back as 2 inside each container, and Will's `verify_live.py` reports ok with no `container_sysctls_drift`.
  - **Parity.** [exceptions.json](fleet/exceptions.json) then held three entries: `P2/debug`, `P6/camoff-astra` and `P8/camoff-astra` (the `camoff-astra` two were removed in the evening, see below). The six for NVIDIA (`P2`, `P5`, `P8`), the quota plugin (`P2`, `P10`) and `kimi-ai` (`P6`) were removed because they matched nothing. The `config_fingerprint` pins in [fleet-release.json](fleet-release.json) now hold shared digest `9213320e...` and Mac observed digest `fcd1d0b4...`. Check: `fleetctl parity` reports `equal` with no drift. The fleetctl tests now load a frozen copy of the nine exceptions seeded on November 18 ([test_fleetctl_exceptions.json](test_fleetctl_exceptions.json)), which matches their synthetic fleet, instead of the live file.
  - **Still open then:** `camoff-astra` on Will, live activation of the unit 2b Mac bundle, the unit 5 monitor and the unit 10 Codex automatic fallback, and the raw-address entries on M1 and in CLIProxyBar. The evening activation below closed all but the monitor and the raw-address entries, and the monitor resumed later that evening.
- **Live activation** (evening), approved by Andrew with `promote fleet mac-bundle`, `promote fleet monitor` and `promote fleet codex-failover`; run by Claude Opus 5.5 in T3. Commands and redacted results are in [the activation record](evidence/live-activation-20261118/README.md).
  - **Mac bundle cutover** at about 17:53 Pacific: `fleetctl ship` published `9273f727` (24 files) to `~/cliproxy-live/ops`, the Compose activation receipt was recorded, both LaunchAgents and the token helper were reinstalled from the bundle, and the five Mac Claude profiles were repointed. Check: P0 `ok` with no issues, two watchdog cycles and one archiver run from the bundle passed, new sessions on `claude_cliproxy_mac` and `claude_gmail_mac` answered, and a checkout edit left the deployed hash unchanged.
  - **Codex failover** on `codex_cliproxy` at about 18:01: `binaryPath` is the bundled wrapper, with `CLIPROXY_FALLBACK_URL` and `CODEX_REAL_BINARY`. The closed-port drill ran the shipped wrapper from the command line with the profile's exact launch arguments (`selected: fallback`, `fallback_healthy`) instead of a temporary T3 profile copy. Check: a new T3 session logged `app-server`, `primary`, `primary_healthy`.
  - **`camoff-astra` on Will.** Will already had its own login for the account behind the Mac's `camoff-astra` credential, so no sign-in or file copy was needed. `PATCH /v8/management/credentials/fields` set its `prefix`. Check: Will lists the same 20 `camoff-astra/` models out of 187 as the Mac, a `camoff-astra/gpt-5.6-luna` request through Will returned 200, and `fleetctl parity` reports `equal` with both `camoff-astra` exceptions unused, so they were removed from [exceptions.json](fleet/exceptions.json).
  - **`camoff-astra` prefix removed from both hosts** (about 18:45), approved by Andrew. A new `codex_cliproxy` session with no model chosen had started on `camoff-astra/gpt-6.2-sol`, which only the one prefixed credential serves. Unit 0's "5,985 of 8,765 rows" counted that credential (its ID is `camoff-astra`) serving ordinary unprefixed requests; 0 of those 8,765 requests, and none of the 181 request logs the Mac kept locally since, named a `camoff-astra/` model; only tonight's own checks on Will had used one. By the design's own rule (Q9: unused, remove the prefix) the prefix went. `PATCH /v8/management/credentials/fields` with `"prefix": ""` ran on the Mac, then Will. Check: that credential serves the same 20 unprefixed models on each host, both catalogs list 167 models with no `camoff-astra/` entry, a `gpt-5.6-luna` pool request returned 200 on each, `fleetctl parity` reports `equal` with no unused exception, and a new `codex_cliproxy` session defaulted to `gpt-6.2-sol` again.
  - **Monitor paused.** The LaunchAgent was installed and its first run passed for the Mac, but SSH from launchd jobs to Will times out (both `will.local` and the Tailscale address, exit 255) while the same SSH from a shell works. Little Snitch is active on the Mac. The job was booted out before a second sample could raise a false Will alert. The plan then was to resume it with the [install block](#install-or-resume-on-the-mac) once SSH from launchd jobs worked; it resumed later that evening (next bullet). Z.ai quota also read `quota-unavailable` and needs a follow-up.
  - **Monitor resumed** at about 19:26 Pacific, approved with `promote fleet monitor-python`. PR #24 (`663471d0`) moved the job to Apple's `/usr/bin/python3`, because macOS Local Network privacy blocks SSH to Will from Homebrew's Python under launchd. The stale Will alert counter was reset before the reinstall, and the first run reached Will with P0 `ok` and parity `equal`. The Z.ai follow-up is [PR #27](#operations-on-november-19-2026): the Coding Plan reply had moved to `CREDIT_LIMIT` windows.
  - **Primary checkout pulled.** At 17:52:45 Pacific, before the cutover, a `git pull --ff-only` outside this session moved the primary checkout to `9273f727`, so the checkout jobs briefly ran the merged code. The next watchdog cycle passed.

## Operations on November 19, 2026

Times are UTC (06:45 UTC is 22:45 Pacific on November 18).

- **Real failovers.** From 06:45 to 06:55 UTC, Will was overloaded: its 15-minute load average reached 68 on 28 cores, with an ollama server, ClickHouse, and a WebKit web process under Andrew's login that had run for 28 hours at about 3.5 cores. The launchers' startup health probe failed, so 11 Claude and 9 Codex session starts went to the Mac (`ops/runtime/fleet/failover.jsonl` and `codex-failover.jsonl`). Will's proxy stayed up. This is the first live proof, in T3, of the Codex fallback that the November 18 drill tested only from the command line. At Andrew's request the WebKit process was ended by PID at 09:24 UTC.
- **Monitor quota reads fixed.** [PR #27](https://github.com/andrewfree/CLIProxyAPI/pull/27) (`c13174ab`), reviewed by Fable 5.2 and Opus 5.5, reads the Z.ai Coding Plan's new `CREDIT_LIMIT` windows. It raises the quota read timeout from 8 s to 20 s, because Kimi's usage reply had slowed to about 10.5 s, and stops each host's reads at a 55 s deadline. The Will-down text now tells Andrew to restart open Codex sessions. It shipped to the Mac at 10:55 UTC with `promote fleet monitor-quota`: 2 files changed, 22 unchanged, P0 `ok`. The first runs after the ship read Z.ai (`credits-5h` 6.9%, `credits-1w` 7.0%) and Kimi (97.4% of its month), through Will, which polls the accounts the Mac did not. In those launchd-started runs the Mac's own check timed out, because the Mac was under heavy memory pressure (47 of 48 GB swap in use, load average about 68): one traced run spent 72 s importing Python modules. The same tick run by hand took 3.5 s with both hosts `ok` and parity `equal`. The Mac starvation is tracked in Andrew's Backlog.
- **Old client keys removed** at the end of the 24-hour overlap. On Will, the in-place edit at 10:30 UTC removed 2 keys and kept 2, and the proxy reloaded. On the Mac the same edit changed the host file; the container showed the new bytes but logged no reload, and a second write with a comment change never reached the container. The last host-side edit known to have loaded on the Mac was on November 18, before the 15:18 Pacific container recreate; when this started is not known. Following the FLEET_DESIGN unit 1 rule, the original bytes were written back and Andrew was asked; he chose the v8 management API. The post-removal bytes were then written to the host so that the host file matched the container's copy (the `GET` `ETag` equalled the host SHA-256), and the `PUT` carried that `ETag` as `If-Match`. `PUT /v8/management/config/access/api-keys` at 10:39 UTC applied the change in memory and saved the file from inside the container. Check: on both hosts the new key returned 200 and both old keys 401, host and container config were identical, the instance verifiers reported no failures, and `fleetctl parity` reported `equal`. The Mac reload problem is tracked in Andrew's Backlog.
- **CLIProxyBar** reads the Z.ai credit windows after a local parser fix in `~/cliproxybar` (commits `9295448` and `2bceca8`), which was not published to `darfink/cliproxybar`.
- **OpenCode Go provider added** at Andrew's request: `opencode-go` with aliases `opencode-go-glm-5.3` and `opencode-go-glm-5.3-flash`, and the headers Go requires (`x-opencode-session: $CPA-SESSION-ID` and a client user agent). On the Mac at 15:42:47 UTC it went through `PUT /v8/management/config/api-keys/openai-compatibility` with the matching ETag as `If-Match`, because host-side edits do not load there. On Will at 15:44:07 UTC the legacy block was appended in place, keeping the inode. Check: both hosts list the two IDs owned by `opencode-go`, chat requests answered with `usage.opencode.billing_source` `go` and cost 0, Responses requests completed (their usage carries no billing fields), the instance verifiers reported no failures, and after the `config_fingerprint` pins in `fleet-release.json` were updated for the intended change, `fleetctl parity` reported `equal` from the PR #29 worktree. The shipped Mac bundle keeps the old pins until the merged commit is shipped with Andrew's promote phrase, so until then the hourly monitor reports `P2/shared-pin` and `P2/host-pin` drift. See [the OpenCode Go routing guide](OPENCODE_GO_ROUTING.md).
- **Housekeeping.** PR #2 was closed as superseded, and three superseded worktrees from November 2 to 6 were removed, keeping their branches.

## Operations on November 21, 2026

- **Mac fallback only.** Andrew said Will is primary and the Mac proxy must
  be only a fallback. He wants to be able to quit all of Docker Desktop on
  the Mac without affecting his work.
- **T3 routes on the Mac.** The changes were applied from
  [PR #30](https://github.com/andrewfree/CLIProxyAPI/pull/30) in three runs of
  `node ops/set_t3_profile_routes.mjs apply --base-dir ~/.t3 --will-origin <Will origin> --backup-dir ops/runtime/mac-fallback-only-20261121/t3-backups`,
  with `--steps default,review-guide`, then
  `--steps named-accounts,kimi-fallback --no-key-check`, then `--steps names`.
  Open sessions kept their processes through all three. The redacted backups
  and rollback records in that directory are ignored by Git. The default for
  new threads and T3's review-guide selection both moved from
  `codex_cliproxy_mac` to `codex_cliproxy`, which picks Will first and can fall
  back to the Mac at session start.
  - `claude_cliproxy` is **Claude pool · W**. `codex_cliproxy` is
    **CLIProxy pool · W**. `codex_cliproxy_mac` is
    **Advanced · CLIProxy pool · M (Mac only)**. The `mac-pool-name` step was
    not applied on November 21, because three threads still ran on
    `claude_cliproxy_mac`. Run it with `--steps mac-pool-name` after that
    profile's last threads move. It renames the profile to
    **Advanced · Claude pool · M (Mac only)**.
  - `claude_lockdown_mac` (`t3-pro`), `claude_gmail_mac` (`t3-gmail`) and
    `claude_icloud_mac` (`t3-icloud`) now reach Will's proxy. Their labels end
    in **· W**. They have no Mac fallback by design. A named account never
    switches accounts.
  - `codex_kimi_mac` is **Kimi via CLIProxy · W (lean)**. It uses
    `ops/codex_fallback_launcher.mjs` with Will first and the same session-start
    fallback as `codex_cliproxy`. The profile IDs keep their `_mac` suffixes.
  - A new iCloud session replied through Will. Gmail and Pro returned Claude
    rate-limit errors because their weekly caps were used up. A Kimi lean
    session replied, and its launcher and Codex app-server carried Will's
    `base_url`.
- **Docker Desktop pause.** [PR #31](https://github.com/andrewfree/CLIProxyAPI/pull/31)
  added `fleetctl.py mac pause`, `resume` and `status`. It shipped to the Mac
  bundle at `18e4f8e1`. The P0 check printed `status: ok` with no issues. The
  next watchdog cycle and monitor tick ran clean on the new code. See
  [Quitting Docker on the Mac](#quitting-docker-on-the-mac).
