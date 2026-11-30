# Fleet.7 build and activation, November 28, 2026

`v8.0.66-fleet.7` is built from `bd51fdf09027bf9019f57a68e821698a122e9084`, the `m5-ops` merge of [PR #49](https://github.com/andrewfree/CLIProxyAPI/pull/49). It replaces `v8.0.66-fleet.6` ([PR #48](https://github.com/andrewfree/CLIProxyAPI/pull/48)), which Andrew approved but which was never activated: no quiet traffic window came in 31 checks on the evening of November 25 Pacific. Fleet.7 carries fleet.6's runtime changes (the guarded Claude pool recovery after subscription upgrades, #46, and its metadata lock, #47) and adds the Codex client catalog fix from #49. The pins are [PR #50](https://github.com/andrewfree/CLIProxyAPI/pull/50), merged as `c3e7533f`.

The catalog fix: the fork built each non-OpenAI Codex catalog entry from the `gpt-5.5` template. Upstream's hosted catalog now marks `gpt-5.5` `supported_in_api: false`, and Codex hides such models from API-key logins. So the proxy's catalog marked only 11 of 169 models `supported_in_api` for T3's Codex-driver profiles, and `delegate_task` refused proxy-only models such as `kimi-k3.1-pro` (CodeOne papercut #4429). #49 backports upstream `c39b20d45`, which forces `supported_in_api` and default visibility on fallback entries, plus the `models.go` parts of `5f7c05536` (fallback `minimal_client_version` and input modalities) and `5fec95cf4` (named-template modality filtering).

| Arch | Image | Binary sha256 | Parent (fleet.5, kept for rollback) |
| --- | --- | --- | --- |
| amd64 (Will) | `sha256:65113a32b31e47e651ff3baed2098179f205ad979368c84a28e67d00f5203088` | `61d3153a8b6da6b5d6dfc9ca325be0dbff1967179786e1568520c621fee60b15` | `sha256:c403377e4da97875909ba37506bb2a69c3a55fd1731d204cce4f331c105fedec` |
| arm64 (Mac) | `sha256:c08a3aac87d305de21eb95d29ad43cdc5e1878a1c99a7f25711d3b38d4216c43` | `efadad131073d0090a2b95286c3c16375c5bdca15ed90dfd0368c8175675fa45` | `sha256:dd6522aa27e21d3aab83e98cae2899b23125b873040765bcac08fa35af052876` |

## Build

Both binaries were compiled on Will in `cliproxy-cross-builder:20261102` (Go 1.26.10) with `--network none` and `GOPROXY=off`. The input was a `git archive` of the source, sha256 `9bd537e8478e8d316baf0a199422ade891e580c8c5394c9a786cbc229a386125`, and the build date is `2026-11-28T06:25:08Z`. The build folder is `/srv/share/drives/disk12/cliproxy-v8.0.66-fleet.7-20261128.wvIKNYFK` on Will. go.mod is unchanged since fleet.6.

In the same builder:

- `go test ./internal/client/codex/models/` passed (515 test cases).
- The focused `./sdk/cliproxy/auth/ ./internal/api/handlers/management/ ./internal/runtime/executor/` suite passed.
- The catalog's importers: `./sdk/api/handlers/openai/` and `./sdk/cliproxy/` passed. In `./internal/api/`, only `TestServerResponsesWebsocketReauthorizesEachTurn` failed, on `TempDir RemoveAll cleanup ... directory not empty`. That is the websocket temp-dir cleanup failure recorded on untouched upstream v8.0.66 ([upstream-baseline.log](../upgrade-v8.0.66-20261110/upstream-baseline.log)). Manual follow-up runs reproduced it in 4 of 5 runs on the fleet.6 source and 3 of 5 on fleet.7, and the rest of `./internal/api/` passed on fleet.7.

Both images use the live fleet.5 images as parents, as fleet.6 did, not the unactivated fleet.6 images. Will assembled the amd64 image. The arm64 binary was copied to the Mac and its hash checked, and the Mac assembled the arm64 image.

## Staging

`qualify_staging.py` is the fleet.6 qualifier with only its container name and synthetic probe token renamed. Each image passed it on its own host, 11 of 11 checks, with no production credentials and no upstream requests. The Mac step ran at 29 GiB free, under the 30 GiB floor, on Andrew's answer "Proceed at 29 GiB (Recommended)".

## Activation

Andrew selected `promote fleet codex-catalog with activity` and "Activate at current level" (Mac disk) at 21:24:57 UTC in a T3 dialog that offered the prepared phrases verbatim. The Mac had 16 GiB free at 21:26:13 UTC, with swap 40.4 of 42.0 GiB in use.

| Host | Activated (UTC, Nov 28) | Image | Previous image kept for rollback |
| --- | --- | --- | --- |
| Mac (arm64) | 21:27:53 | `sha256:c08a3aac…` | `sha256:dd6522aa…` |
| Will (amd64) | 21:30:50 | `sha256:65113a32…` | `sha256:c403377e…` |

Traffic was present at both recreates (`activity_sample.py`, two 15 s windows): at 21:27:17 the Mac moved 114,604 and 1,437 bytes and Will 12.7 MB and 11.7 MB; at 21:30:25 Will moved 10.4 MB and 10.2 MB with one connection active in the last 30 s.

Steps:

1. On the Mac, `fleetctl ship --host m5 --commit c3e7533f --apply` changed only `ops/fleet-release.json` in the bundle. The previous bundle (`f79e8c23`) is under `~/cliproxy-live/prev/20261128T212718928524Z-kqft1kw0`.
2. The Mac watchdog was paused with `ops/runtime/watchdog.pause` while no watchdog run was active. That pause was redundant, because the stale Mac pause marker (see below) already stops the watchdog. Private 0600 backups of `.env`, both Compose files, the manifest, the workload contract, the Compose activation receipt and the container list went to `ops/runtime/fleet/codex-catalog/backup-20261128T212732Z`. The primary checkout was fast-forwarded from `f79e8c23` to `c3e7533f`, `CLI_PROXY_IMAGE` was changed in place, and `docker compose up -d --no-deps --pull never --no-build cli-proxy-api` recreated the proxy. After the checks the bundled watchdog recorded the Compose activation receipt and the pause file was removed.
3. On Will, the deployed Compose file, manifest and workload contract still matched the fleet.5 tracked copies. They were backed up with `.env` and the container list to `ops/runtime/fleet/codex-catalog/backup-20261128T213035Z`, replaced from `c3e7533f` with modes kept (600, 644, 664), and the proxy was recreated with the same command.
4. Each container answered `/healthz` within about a second.

| Check | Mac | Will |
| --- | --- | --- |
| `verify_fleet_instance.py` | no failures | no failures |
| Will owner verifier `verify_live.py --json` | not applicable | `status: ok` |
| P0 against `c3e7533f` | `ok`, no issues | not applicable |
| Codex catalog, `/v1/models?client_version=0.172.0` | 167 of 169 `supported_in_api` (was 11); `kimi-k3.1-pro` true, `list` | same |
| `kimi_exact.py` (`kimi-k3.1-pro`, non-streaming) | exact reply, HTTP 200 | exact reply, HTTP 200 |
| Inference gate (fleet.4 `inference_gate.py`) | pool and subagent turns passed; named turn failed on account state, see below | same |

The two entries still marked `supported_in_api: false` are upstream's own hosted entries (`gpt-5.5`, `gpt-6-chat-thinking`); the fix changes only fallback entries.

In each host's gate the streaming pool turn, the non-streaming second turn (which read the 37,545 cached tokens the first wrote) and the subagent turn returned the exact reply with `end_turn`, and every logged request carried one injected date.

After both hosts, T3's provider list showed `kimi-k3.1-pro` under `codex_kimi_mac`, `codex_cliproxy` and `codex_cliproxy_mac`. A `delegate_task` on `codex_kimi_mac` with `kimi-k3.1-pro` (reasoning effort high) was accepted and replied `CATALOG_OK`. The Codex launcher logged `selected: primary`, `primary_healthy` at 21:32:16 UTC, and Will's request log shows the `kimi-k3.1-pro` requests with upstream status 200.

Both gates report `passed: false` only because of the named turn below. Will went ahead after the Mac because the control request to Will on fleet.5 returned the same 429, which showed the failure was account state.

`fleetctl parity` after both hosts reports only `P2/host-pin` and `P2/shared-pin`, which were present before the activation; `P1/version` cleared.

### Exceptions found during activation

- **Named Claude route.** The gate's `t3-gmail/claude-haiku-5-5` turn returned HTTP 429 `rate_limit_error` on both hosts. Both Gmail-domain Claude accounts were at 100% of their weekly limit (resets 2026-11-29 01:00 UTC and 2026-12-02 02:00 UTC). The same request to Will while it still ran fleet.5 returned the same 429 ("All credentials for model t3-gmail/claude-haiku-5-5 are cooling down"), so this is account state, not the release. The injected-date check therefore saw 3 logged requests instead of 4.
- **PiSec inventory.** PiSec's `inventory/workloads.yaml` still pins the fleet.1 images (`8169e6e3…` on Will, `7d6204c4…` on the Mac); no release since fleet.1 updated it. It was not changed in this activation. That repository's checkout had another session's uncommitted edits on a feature branch.
- **Mac pause marker.** `ops/runtime/fleet/mac-paused.json` has been set since 2026-11-22 while Docker runs. The fleet monitor skips the Mac, and the Mac watchdog skips all checks and recovery (`skip_if_mac_paused` in `ops/cliproxy_watchdog.py`), so the Mac fallback has no automatic recovery. It was left as is.

## Rollback

Roll back only the affected host:

1. On the Mac, first confirm no watchdog run is active and create `ops/runtime/watchdog.pause`. Then restore `.env` from that host's private backup above. On Will, also restore the Compose file, manifest and workload contract. On the Mac, also put `docker-compose.yml`, `ops/fleet-release.json` and `ops/workload-contract.json` back to their `f79e8c23` versions. The Mac backup holds the same copies. `verify_fleet_instance.py` checks the running image against `ops/fleet-release.json`, so a rollback that keeps the fleet.7 manifest fails step 4.
2. Run the same `docker compose up` command.
3. On the Mac, record the Compose receipt again, remove the pause file, and run P0 with `--bundle-commit` set to the active bundle commit.
4. Run both verifiers.

Config and OAuth files are not part of the rollback. To return the Mac bundle as well, disable and unload the log-archive job first, as `ops/FLEET.md` requires before any bundle rollback, then run `python3 ops/fleetctl.py ship --host m5 --commit f79e8c2327519062a2d13f27c70be1592d1428ed --apply` from a worktree at that commit. Since 2026-11-30T00:19Z the active Mac bundle is `4efbbd6e9`, which carries [PR #52](https://github.com/andrewfree/CLIProxyAPI/pull/52)'s `--prune` archive job. A bundle rollback to `f79e8c23` also returns that job to `--archive-only`, which keeps every Mac copy.

After a rollback of one host, the hosts and the pins on `m5-ops` differ: `fleetctl parity` reports `P1/version`, and after a Mac rollback the primary checkout shows the three restored files as modified. Record a skew exception as `ops/FLEET_DESIGN.md` describes, with the hosts swapped for a Mac rollback. Andrew chooses how it closes: activating the host again, or a revert-pins PR plus a rollback of the other host.

## Files

- `build_fleet7.py` and `qualify_staging.py` are byte-identical to the copies run on Will under the build folder's `artifacts/`. `qualify_staging.py` is also identical to the copy run on the Mac.
- `stage_images.py` is the copy that ran the arm64 staging, including its Mac disk assertion lowered to 28 GiB for the approved 29 GiB run. The amd64 staging ran before that assertion was lowered.
- `kimi_exact.py` and `activity_sample.py` are the as-run checks.
