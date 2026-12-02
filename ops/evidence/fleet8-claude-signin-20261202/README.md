# Fleet.8 build and activation, December 1, 2026

`v8.0.66-fleet.8` is built from `c36f6b9a99e01a11ef3cf39991e36151ba9a4746` on `m5-ops`. That commit contains the merges of [PR #54](https://github.com/andrewfree/CLIProxyAPI/pull/54) and [PR #55](https://github.com/andrewfree/CLIProxyAPI/pull/55). The pins are [PR #56](https://github.com/andrewfree/CLIProxyAPI/pull/56), merged as `dfa0a040`.

**The fix.** Anthropic rejects an expired Claude refresh grant with `{"error": "invalid_grant", "error_description": "Refresh token expired"}`. The terminal refresh classifier matched only the underscore form `refresh_token_expired`, so the credential retried silently and left the pool when its access token expired. PR #54 adds the spaced phrase. Now the first refused renewal sets `requires_sign_in`, about four hours before the access token expires. The credential keeps serving until then.

Will's Lockdown login failed this way on December 1. The first refusal was at 10:50:55 Pacific, and nothing alerted. The Mac keeps that timeline in `ops/runtime/will-lockdown-expiry-20261201/receipt.json`. PR #55 adds a fleet monitor text for any login that can no longer renew. It shipped to the Mac bundle at 17:29:37 Pacific, separately from this image.

The only runtime change since fleet.7 (`bd51fdf09`) is `sdk/cliproxy/auth/conductor_cooldown.go`. `go.mod`, `go.sum` and `config.example.yaml` are unchanged.

| Arch | Image | Binary sha256 | Parent (fleet.7, kept for rollback) |
| --- | --- | --- | --- |
| amd64 (Will) | `sha256:47b143d131c0b3cd8906f15f23cd99b0e52de11467fedfde3395d5b35824f81f` | `3c130bd57282edae8310858453ad570e8edf6cd62065d9981b36c2b34ce09e25` | `sha256:65113a32b31e47e651ff3baed2098179f205ad979368c84a28e67d00f5203088` |
| arm64 (Mac) | `sha256:60a869754fc54f446100aac71df87a5201c37781adb2a7a9614f9833cde20bf8` | `2dd9730c68424773c882c5f5826e9d09a1bea4453f9ff0244cde6b25d8434dff` | `sha256:c08a3aac87d305de21eb95d29ad43cdc5e1878a1c99a7f25711d3b38d4216c43` |

## Build

Both binaries were compiled on Will in `cliproxy-cross-builder:20261102` (Go 1.26.10), with `--network none` and `GOPROXY=off`. The input was a `git archive` of the source, sha256 `91ecdac901e5d84cc2f96c73bb059171b2d9a4154fcbb6028bf73afabd967461`. The build date is `2026-12-02T01:37:28Z`, and the build folder is `/srv/share/drives/disk12/cliproxy-v8.0.66-fleet.8-20261202.KOWiQVuW` on Will.

The builder ran the focused `./sdk/cliproxy/auth/ ./internal/api/handlers/management/ ./internal/runtime/executor/` suite, and it passed. The scripts are the fleet.7 ones with the version, parents and names changed, and with the Mac free-disk check in `stage_images.py` raised from 28 to 30 GiB. Fleet.8 drops fleet.7's Codex catalog tests, because no catalog code changed.

[build_fleet8.py](build_fleet8.py) is the copy that ran on Will. After it ran, the docstring of [stage_images.py](stage_images.py) was corrected; its code is as run.

## Staging

Each image passed [qualify_staging.py](qualify_staging.py) on its own host, 11 of 11 checks, with no production credentials and no upstream requests. The qualifier is the fleet.7 one with only its container name and probe token renamed.

## Activation

Andrew approved with `promote fleet claude-signin with activity`, accepting dropped streams during each recreate. No traffic sample was taken.

| Host | Activated (UTC, Dec 2) | Pacific (Dec 1) | Image | Previous image kept for rollback |
| --- | --- | --- | --- | --- |
| Mac (arm64) | 02:15:30 | 18:15:30 | `sha256:60a86975…` | `sha256:c08a3aac…` |
| Will (amd64) | 02:16:39 | 18:16:39 | `sha256:47b143d1…` | `sha256:65113a32…` |

Steps:

1. On the Mac, `fleetctl ship --host m5 --commit 846551baa --apply` changed only `ops/fleet-release.json` in the bundle. The previous bundle (`c36f6b9a9`) is under `~/cliproxy-live/prev/20261202T021449064962Z-gbb6fynm`.
2. On the Mac, [activate_mac.sh](activate_mac.sh) did the following:
   - Checked that no pause marker was set, no watchdog run was active, and fleet.7 was running. Then it created `ops/runtime/watchdog.pause`.
   - Backed up `.env`, both Compose files, the manifest, the workload contract, the Compose activation receipt and the container list to `ops/runtime/fleet/claude-signin/backup-20261202T021524Z`.
   - Moved the primary checkout from `78b3d9ee9` to `846551baa`. `78b3d9ee9` holds the GLM activation docs that PR #57 delivered. It stays reachable as the local branch `backup/m5-ops-before-fleet8`.
   - Changed `CLI_PROXY_IMAGE` in `.env` in place, keeping mode 0600, and ran `docker compose up -d --no-deps --pull never --no-build cli-proxy-api`.
   - After the checks below, the bundled watchdog recorded the Compose activation receipt, and the pause file was removed.
3. On Will, [activate_will.sh](activate_will.sh) did the following:
   - Checked the staged files against their checksums, and the deployed copies against the fleet.7 tracked versions.
   - Backed them up with `.env` and the container list to `ops/runtime/fleet/claude-signin/backup-20261202T021636Z`.
   - Replaced the Compose file, the manifest and the workload contract, keeping modes 600, 644 and 664. Then it changed `CLI_PROXY_IMAGE` and recreated the proxy with the same command.
4. Each container answered `/healthz` within 1 s.

| Check | Mac | Will |
| --- | --- | --- |
| `verify_fleet_instance.py` | no failures; `v8.0.66-fleet.8`, source `c36f6b9a9`, healthy | same |
| Will owner verifier `verify_live.py --json` | not applicable | `status: ok` |
| P0 against `846551baa` | `ok`, no issues | not applicable |
| Inference gate (fleet.4 `inference_gate.py`) | passed | passed |

The gate passed every turn on both hosts:
- The streaming pool turn.
- The non-streaming second turn, which read the 37,545 cached tokens the first turn wrote.
- The named `t3-gmail` turn. It failed during fleet.7 because both Gmail accounts were capped.
- The subagent turn.

`fleetctl parity` after both hosts reports `P2/host-pin` and `P2/shared-pin`, which also appeared after fleet.7. It also reports `P2/debug`, because that exception's `review_by` date, 2026-12-02, was reached (UTC). The exception covers M5 running debug logging while Will does not. Its renewal or the logging change is Andrew's decision.

### Exceptions found during activation

- **Will gate address.** The first Will gate run used `http://will.local:8317` and timed out before sending any request. Will binds the proxy to `127.0.0.1` and publishes it over Tailscale at `will.<tailnet>.ts.net:8317`, which is the address the T3 profiles use. A rerun through that address passed.
- **Lockdown capacity.** Will's Lockdown login was signed in again on December 1 at 17:02 Pacific. `claude_usage_resets.py status` then showed the account at 99% of its weekly limit; the sign-in receipt is `ops/runtime/will-lockdown-expiry-20261201/oauth-login-status.json` on the Mac.

## Rollback

Roll back only the affected host.

1. On the Mac, confirm no watchdog run is active and create `ops/runtime/watchdog.pause`.
2. Restore the host's files from its backup above:
   - On the Mac: `.env` from the backup, and `docker-compose.yml`, `ops/fleet-release.json` and `ops/workload-contract.json` with `git checkout c36f6b9a99e01a11ef3cf39991e36151ba9a4746 -- <files>`, because that commit pins fleet.7. The backup holds the same files with `/` replaced by `_` in their names.
   - On Will: `.env`, `docker-compose.yml`, `fleet-release.json` and `workload-contract.json` from the backup, copied to `.env`, `docker-compose.yml`, `ops/fleet-release.json` and `ops/instances/will/workload-contract.json`.

   `verify_fleet_instance.py` checks the running image against `ops/fleet-release.json`, so a rollback that keeps the fleet.8 manifest fails its verifier.
3. Run the same `docker compose up` command.
4. On the Mac, record the Compose receipt again, remove the pause file, and run P0 with `--bundle-commit` set to the active bundle commit.
5. Run both verifiers.

Config and OAuth files are not part of the rollback.

To return the Mac bundle as well:
1. Disable and unload the log-archive job first, as `ops/FLEET.md` requires before any bundle rollback.
2. From a worktree at `c36f6b9a99e01a11ef3cf39991e36151ba9a4746`, run `python3 ops/fleetctl.py ship --host m5 --commit c36f6b9a99e01a11ef3cf39991e36151ba9a4746 --apply`. That commit carries the fleet.7 manifest and the sign-in alert.

After a rollback of one host, the hosts and the pins on `m5-ops` differ: `fleetctl parity` reports `P1/version`, and after a Mac rollback the primary checkout shows the three restored files as modified. Record a skew exception as `ops/FLEET_DESIGN.md` describes, with the hosts swapped for a Mac rollback. Andrew chooses how it closes: activating the host again, or a revert-pins PR plus a rollback of the other host.

## Files

- `build_fleet8.py` and `qualify_staging.py` are byte-identical to the copies run on Will under the build folder's `artifacts/`.
- `stage_images.py` ran both stagings. Only its docstring changed afterwards.
- `activate_mac.sh` and `activate_will.sh` are the scripts that ran the two recreates.
