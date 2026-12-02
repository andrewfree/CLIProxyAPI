# Run OpenCode Go models through CLIProxy

Since November 19, 2026, both proxies, Will (primary) and the M5 Mac (`http://127.0.0.1:8317`), serve GLM-5.3 and GLM-5.3-Flash from Andrew's [OpenCode Go](https://opencode.ai/v2/docs/console/go) subscription as an OpenAI-compatible upstream. Go is a $10/month plan for the Console workspace `Default`. Go's [usage limits](https://opencode.ai/docs/console/go/#usage-limits) page explains the limits but, as of December 2, 2026, gives no dollar figure per model; the Go page in OpenCode Console shows each model's current monthly limit.

The provider is separate from `zai-coding-plan` ([GLM_ROUTING.md](GLM_ROUTING.md)). Both serve GLM-5.3, so Go uses its own aliases and never answers the existing Z.ai client IDs (`glm-5.3`, `glm-5p3`, `glm-5.3-flash`, `glm-5p3-flash`, `glm-5.2` and, since December 1, `glm-5.4`). The upstream name `glm-5.3-flash` in the Go entry is not exposed as a client ID.

## Use it

| Proxy model ID | Go model | Checked on 2026-11-19 |
|---|---|---|
| `opencode-go-glm-5.3` | `glm-5.3` | Chat and Responses on the Mac, chat on Will |
| `opencode-go-glm-5.3-flash` | `glm-5.3-flash` | Chat on the Mac, Responses on Will |

In T3, select **CLIProxy pool · W** (`codex_cliproxy`, Will first with Mac fallback at session start) or **Advanced · CLIProxy pool · M (Mac only)** (`codex_cliproxy_mac`) and one of these model IDs. T3 caches the catalog until its next provider health refresh.

A Go chat completion carries `usage.opencode.billing_source` and `usage.cost`. A value of `go` with `usage.cost` 0 means the request drew from the Go allowance and not from the Console balance. A different `billing_source`, or a nonzero `usage.cost`, means Console credits are being spent. Responses replies normally omit both fields, because CLIProxy sends Responses traffic to Go's chat endpoint and rebuilds the Responses usage from token counts only (`internal/translator/openai/openai/responses/openai_openai-responses_response.go`). Check billing with a chat request, as in [Verify](#verify). The Go page in OpenCode Console shows the 5-hour, weekly and monthly usage. Go's docs set the 5-hour limit at 20% and the weekly limit at 50% of the monthly allowance. Both proxies and the OpenCode CLI share one key and one allowance, so T3 fan-out can reach the 5-hour limit quickly.

On November 19 the Go page's **Extra Usage** switch (**Use credit**) was off and the Console balance was $0.00, so at a Go limit requests fail instead of spending credits. Keep it off unless Andrew approves paid usage.

## Configuration

The provider lives in each host's ignored `config.yaml`, with the same key on both hosts. The key is a personal Console API key named `M5 OpenCode CLI + CLIProxy (Go) 2026-11-19`, scoped to model requests only, which expires 90 days after creation (around February 17, 2027). The source copy is the Mac's `~/.config/opencode-go-secret/key` (mode `0600`). The OpenCode CLI on the Mac uses the same key through its `opencode-go` integration. Never commit the key or print it. The Console shows a key once, at creation. To renew it, follow [Rotate the key](#rotate-the-key).

Mac (v8 layout, nested `api-keys:` provider map, key list `keys:`):

```yaml
api-keys:
  openai-compatibility:
    - name: "opencode-go"
      base-url: "https://opencode.ai/inference/go/v1"
      headers:
        x-opencode-session: "$CPA-SESSION-ID"
        User-Agent: "andrewfree-cliproxy/1.0"
      keys:
        - api-key: "<OPENCODE_GO_KEY>"
      models:
        - name: "glm-5.3"
          alias: "opencode-go-glm-5.3"
        - name: "glm-5.3-flash"
          alias: "opencode-go-glm-5.3-flash"
```

Will (legacy layout) uses the same entry under the top-level `openai-compatibility:` list, with the key list named `api-key-entries:`. The [NVIDIA guide](NVIDIA_ROUTING.md#configuration) describes the two layouts and the silent failure when the key list has the wrong name.

### Why the two headers

Go rejects a request without a session ID: HTTP 400 `MissingSessionID`, "Request is missing x-opencode-session and cannot be routed efficiently". Go's [client guidance](https://opencode.ai/v2/docs/console/go/#where-can-i-use-it) asks for a stable session ID per conversation and a client-specific user agent instead of a generic SDK name.

`$CPA-SESSION-ID` makes CLIProxy fill `x-opencode-session` with the canonical session ID it already computed for the request (`internal/util/header_helpers.go`, `extractCustomHeaders`; `internal/runtime/executor/helps/cpa_session.go`). When the client sends a session header, as Codex and Claude Code do, that ID is used, with a CLIProxy prefix such as `codex:`, so one conversation keeps one Go session. When the client sends none, CLIProxy derives an ID from the caller's client key, the instructions and the first user message (`sdk/cliproxy/session/identity.go`, `DeriveID`). That is why a plain `curl` with no session header succeeded on November 19. Two consequences follow. Header-less requests that start the same way share one Go session; every run of the smoke test below does. CLIProxy omits the header only when it has neither an explicit session identity nor recognized first-user input to derive one from; text, image URLs, inline data and file data all count (`appendCanonicalParts` in the same file). Go then answers 400.

The configured `User-Agent` replaces CLIProxy's default on every OpenAI-compatible request path, because custom headers are applied after the default user agent is set (`internal/runtime/executor/openai_compat_executor.go`).

## Deployment on November 19, 2026

- **Mac, 15:42:47 UTC.** Host-side edits do not load on the Mac at the moment ([FLEET.md](FLEET.md#operations-on-november-19-2026)). The host file, the container's copy and the `GET /v8/management/config` ETag had the same SHA-256 (`bdd3494e…`). The entry was added with `PUT /v8/management/config/api-keys/openai-compatibility`, which replaces the whole list, carrying that ETag as `If-Match`. The body was the fetched list with the new entry appended and the read-only `auth-index` fields removed. The proxy logged `config successfully reloaded` and `3 OpenAI-compat`. Afterwards the host and container copies were again identical (`a5d67e59…`).
- **Will, 15:44:07 UTC.** The legacy block was appended to `config.yaml` with `>>`, which keeps the bind-mounted inode (`32397311` before and after). The file parsed as YAML with the new entry, and the container's copy matched the host (`fc746fe2…`).
- **Pins.** `ops/fleet-release.json` pins the shared config projection and the Mac's full fingerprint, so this intended change made `fleetctl parity` report `P2/shared-pin` (both hosts) and `P2/host-pin` (Mac). The pins were updated to the new values: shared `e2c13e78…`, identical on both hosts, and Mac `20d6e0cf…`. The December 1 `glm-5.4` activation ([GLM_ROUTING.md](GLM_ROUTING.md#december-1-2026-activation)) changed `openai-compatibility` again on both hosts before this PR merged, so on December 2 the pins were refreshed to the loaded config that holds both changes: shared `b77f1047…`, identical on both hosts, and Mac `eb0e0c4f…`. Between the two parity runs only the `openai-compatibility` section hash changed on each host, and each catalog grew by one model. Parity then reported only the `P2/debug` exception in `ops/fleet/exceptions.json`, which had reached its `review_by` date; `fleetctl` fails a run once any exception does. [PR #59](https://github.com/andrewfree/CLIProxyAPI/pull/59) renewed it to December 16 the same day. Every `equal` below assumes no exception has reached its `review_by` date. The new pins take effect only where the updated `fleet-release.json` is. The Mac's hourly fleet monitor runs `fleetctl parity` from the shipped bundle in `~/cliproxy-live/ops`, which still holds the old pins and the old exception. Its first parity run after 15:44 UTC on November 19 recorded `P2/shared-pin` and `P2/host-pin` in `ops/runtime/fleet/latest.json` under the instance root. The "Fleet parity drift appeared" text followed the second consecutive drifting run, because the monitor opens and closes an alert only after two consecutive matching samples ([FLEET.md](FLEET.md#health-and-quota-monitor)). These are strict surfaces that no exception can cover. The drift ends once the merged commit is shipped to the Mac bundle with `fleetctl ship --host m5 --commit <sha> --apply`, a live change that needs Andrew's `promote fleet <id>` phrase ([FLEET.md](FLEET.md#fleet-contract)).

**Ship scope.** A ship installs every bundle file that changed on `m5-ops` since the last ship, not only these pins. On December 2 the installed bundle came from `846551ba`, so a ship of this merge also installs other merged work, including the PR #59 exception renewal, the Docker leases and lease-aware watchdog from PR #36, the fleet heartbeat from PR #39, and changes to the Claude and Codex launchers (two files added and ten changed in that day's dry run). Run `fleetctl ship --host m5 --commit <sha>` first without `--apply`: the default dry run lists the `added`, `changed` and `unchanged` files, and the promote request should name them. Rolling the Mac back past the lease-aware bundle later needs the maintenance window described under [Mac ops bundle cutover](FLEET.md#mac-ops-bundle-cutover).

**After the ship.** Shipping does not trigger a parity run, and the monitor rewrites `latest.json` only when its hourly run is due. Run `python3 ~/cliproxy-live/ops/fleetctl.py parity` and expect `equal`. That run compares the hashes directly and does not depend on the monitor's alert streak. The next hourly run then writes `equal` to `latest.json` with a `checked_at` after the ship, and the "Fleet parity is equal again" text follows the second consecutive equal run.

## Verify

```sh
cd ~/cliproxy
python3 ops/verify_fleet_instance.py          # expect "failures": []
tok=$(~/.local/bin/cliproxy-codex-token)
auth() { printf 'Authorization: Bearer %s\n' "$tok"; }
auth | curl -sS --header @- http://127.0.0.1:8317/v1/models |
  jq -c '[.data[] | select(.id|test("opencode-go")) | {id, owned_by}]'
auth | curl -sS --header @- http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"opencode-go-glm-5.3","messages":[{"role":"user","content":"Reply with exactly: GO-OK"}],"max_tokens":2000}' |
  jq -c '{model, content:.choices[0].message.content, billing:.usage.opencode.billing_source, cost:.usage.cost}'
```

Expect both IDs owned by `opencode-go`, then `content` `GO-OK`, `billing` `go` and `cost` 0. GLM-5.3 reasons before it answers, so keep `max_tokens` at 2000 or more in smoke tests.

The client key reaches `curl` on stdin (`--header @-`) and never appears in a process's arguments, because `printf` is a shell builtin. A key passed with `-H "Authorization: Bearer $tok"` stays visible in `ps` output for as long as the request runs, which for a reasoning model can be many seconds ([GLM_ROUTING.md](GLM_ROUTING.md) keeps credentials out of arguments for the same reason).

Will has no token helper. Check Will's catalog and chat from the Mac with the same `auth` pipe, replacing `http://127.0.0.1:8317` with `http://will.<tailnet>.ts.net:8317`. On Will, run only `python3 ops/verify_fleet_instance.py` from its instance root. From a checkout or worktree that has the current `ops/fleet-release.json`, `python3 ops/fleetctl.py parity` should report `equal`; with older pins it reports the pin drift described under [Deployment](#deployment-on-november-19-2026).

Results on November 19, 2026:

| Host | Check | Result |
|---|---|---|
| Mac | `/v1/models` | both IDs, `owned_by` `opencode-go` |
| Mac | chat `opencode-go-glm-5.3`, with a `session_id` header | `PROXY-GO-OK`, `billing_source` `go`, cost 0 |
| Mac | chat `opencode-go-glm-5.3`, no session header | `NOSESSION-OK` |
| Mac | Responses `opencode-go-glm-5.3` | `completed`, `RESP-GO-OK` |
| Mac | chat `opencode-go-glm-5.3-flash` | `FLASH-GO-OK`, `billing_source` `go` |
| Will | `/v1/models` | both IDs, `owned_by` `opencode-go` |
| Will | chat `opencode-go-glm-5.3` | `WILL-GO-OK`, `billing_source` `go`, cost 0 |
| Will | Responses `opencode-go-glm-5.3-flash` | `completed`, `WILL-RESP-OK` |
| Both | `verify_fleet_instance.py` | `"failures": []` |
| Both | `fleetctl check`, `health`, `parity` after the pin update | `ok`, `ok`, `equal` |

## Handle the management API bodies as secrets

`GET /v8/management/config/api-keys/openai-compatibility` returns every OpenAI-compatible provider's key unmasked: `nvidia`, `zai-coding-plan` and `opencode-go`. The `PUT` body built from it holds the same keys. Save both with `umask 077` in a mode `0700` directory under the ignored `ops/runtime/`, never in `/tmp`, and never print them. Delete them once the change is verified. The deployment's bodies were deleted that way on November 19.

The private backup `ops/runtime/opencode-go-20261119/config.yaml.before` on each host is a full copy of the pre-change config, so it contains provider keys too. Delete or replace it when any of those keys is rotated.

## Rotate the key

Andrew's Backlog task TASK-168, due February 10, 2027, tracks the renewal before the key expires around February 17, 2027. When it expires, both aliases fail on both hosts and in the OpenCode CLI at the same moment.

1. In OpenCode Console, **Account → Personal API keys → Add API key**, workspace `Default`, permissions **Custom** with models `Request` only. The Console shows the key once; write it straight to `~/.config/opencode-go-secret/key` (mode `0600`) without displaying it.
2. Mac: replace the `opencode-go` key through the v8 `PUT` with `If-Match`, as in the deployment, after confirming the host and container copies match.
3. Will: replace the key in `config.yaml` in place, keeping the inode, and confirm the container's copy matches the host.
4. OpenCode CLI: run `opencode auth login opencode-go`, choose the API key method and paste the new key at the prompt. This keeps the key out of the command line. The login adds the new key as a second, active account and keeps the old one, so find the old account's label with `opencode auth list` and remove it with `opencode auth logout opencode-go "<old label>"`. Confirm that `opencode auth list` shows only the new OpenCode Go account.
5. Run the checks in [Verify](#verify) on both hosts and one `opencode run -m opencode-go/glm-5.3` request.
6. Revoke the old key in the Console. Key values are redacted from the fingerprint (`fleetctl.py` hides any field named like `api-key`), so a key-only change does not move the pins. Parity does compare a private tag of the keys between the hosts, so expect a `P5/shared` provider-config difference between steps 2 and 3 that clears once both hosts hold the new key. It is not a strict surface. Run `fleetctl parity` at the end and expect `equal`.

## Roll back

Remove only the `opencode-go` entry, prove that nothing else changed, and only then re-pin. Re-pinning accepts whatever both hosts serve, so a rollback edit that also dropped another provider or alias, such as the Z.ai `glm-5.4` alias, would pass the pin checks if you skipped step 4.

1. **Snapshot.** From a checkout with the current `ops/fleet-release.json`, run `python3 ops/fleetctl.py parity` and continue only on `equal`. In a mode `0700` directory under `ops/runtime/`, save that report, each host's `/v1/models` ID list (fetched as in [Verify](#verify)), the Mac's `GET /v8/management/config` body and Will's container copy of `config.yaml`. The two config copies hold provider keys, so treat them as secrets ([above](#handle-the-management-api-bodies-as-secrets)).
2. **Mac.** After confirming the host and container copies match, fetch `GET /v8/management/config/api-keys/openai-compatibility` with its ETag, remove only the `opencode-go` entry, and `PUT` the list back with that ETag as `If-Match`.
3. **Will.** Remove only the `opencode-go` entry from `openai-compatibility` in `config.yaml`, in place, keeping the inode, and confirm the container's copy matches the host.
4. **Check the change.** For each host, parse the saved config and the newly loaded one (the Mac's `GET /v8/management/config`, Will's container copy) and confirm that the only difference is the removed `opencode-go` entry. Confirm each host's `/v1/models` list equals the saved list minus `opencode-go-glm-5.3` and `opencode-go-glm-5.3-flash`, and that a `glm-5.4` chat request still answers on both hosts. `fleetctl parity` should report only `P2/shared-pin` (both hosts) and `P2/host-pin` (Mac), and each host's `section_sha256` should differ from the snapshot only in `openai-compatibility`. Fix any other difference before you pin.
5. **Re-pin.** Set `config_fingerprint` in `ops/fleet-release.json` to the values `fleetctl parity` and `fleetctl fingerprint --host m5` now report, and confirm parity reports `equal`. Do not restore the pins from before November 19, which also predate the December 1 `glm-5.4` alias.
6. **Ship.** Ship the merged commit to the Mac as described under [Ship scope](#deployment-on-november-19-2026), with a dry run first and its file list in the promote request, or the monitor reports pin drift.

The pre-change copies in `ops/runtime/opencode-go-20261119/config.yaml.before` on each host predate later edits such as `glm-5.4`, so never restore a whole file from them. To stop the spending as well, cancel Go from **Manage subscription** on the Go page in OpenCode Console and revoke the key under **Account → Personal API keys**.
