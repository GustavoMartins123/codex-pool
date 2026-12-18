# Antigravity client parity

The pool talks to Google's Cloud Code Assist API on behalf of the Google
accounts it holds. To that API, every request should look like it came from the
official Antigravity CLI (`agy`). This document covers what the pool mirrors,
what it leaves out on purpose, and how to move it to a new CLI version.

## What the pool mirrors

### Client identity

Every Cloud Code Assist request carries the CLI's User-Agent:

```
antigravity/cli/<version> (aidev_client; os_type=linux; arch=amd64; cl=<changelist>; auth_method=consumer)
```

`<version>` and `<changelist>` are a pinned pair
(`internal/antigravityversion/version.go`). The CLI's update manifest publishes
the version but not the changelist, so the pool never bumps the version on its
own: a new version with an old changelist would be a User-Agent that no real
client sends. `ANTIGRAVITY_CLIENT_VERSION` and `ANTIGRAVITY_CLIENT_CL` override
both values; set them together.

### Connection

- Each Google account gets its own connection pool, so two accounts never share
  a TLS connection. That covers every Antigravity call: generation, sync, plan
  checks, token refresh, verify, and a new account's sign-in, which gets a
  pool of its own because the account has no id until Google names its email.
- Connections negotiate **HTTP/1.1**. The CLI offers only `http/1.1` in its TLS
  ALPN to `cloudcode-pa`, `aicode` and `www.googleapis.com`; it offers `h2` only
  to its telemetry host.
- The TLS ClientHello comes from Go's standard library, like the CLI's. With the
  Go version in the `Dockerfile`, the pool offers the same cipher suites,
  extensions, groups, signature algorithms and versions as the CLI. Older Go
  releases lack the ML-DSA signature algorithms the CLI offers, so keep the
  build toolchain current.

### Generate requests

The envelope matches the CLI's:

```json
{"model": "...", "project": "...", "requestId": "agent/<cascade>/<ms>/<trajectory>/<step>",
 "userAgent": "antigravity", "requestType": "agent", "request": {...}}
```

The cascade and trajectory IDs are derived from the conversation, so they stay
the same for every turn of a conversation. The request also carries the CLI's
labels: `cascade_id`, `root_cascade_id`, `trajectory_id`,
`trajectory_source=CORTEX_TRAJECTORY_SOURCE_CLI`, `last_step_index`,
`request_id`, `model_enum` and the `used_*` model flags.

The step values follow the CLI's trajectory:

| Value | Rule |
|---|---|
| steps | one per content, except that a tool-result content counts one per `functionResponse` |
| `requestId` step | `steps` |
| `last_step_index` | `steps - 1` |
| `request_id` label | `<trajectory>-<earlier generations>`, counting model contents that are not tool results |
| retry of the same turn | one more step and a new timestamp; the generation count does not change |

The request carries only the CLI's fields: `contents`, `generationConfig`,
`labels`, `sessionId`, `systemInstruction` (with `role: "user"`) and `tools`.
`generationConfig` holds exactly the model's catalog `maxOutputTokens` and a
`thinkingConfig` of `includeThoughts: true` plus the catalog thinking level, so
a client's temperature, sampling, stop sequences, response schema or safety
settings do not reach Google. No `toolConfig` is sent either, so a client's
forced tool choice does not travel: the CLI never forces a function call and
function calling stays in Gemini's default AUTO mode. `sessionId` is a signed
64-bit integer, negative about half of the time, as the CLI's random ones.

Conversation titles go out as the CLI sends them: `requestType: "checkpoint"`,
`requestId: "checkpoint/<random uuid>"`, model `gemini-3.5-flash-lite`, and a
request of only `contents`, `sessionId`, `systemInstruction` and a LOW
thinking level, with no labels, tools or output limit.

The body sent upstream also carries tool results as `role: "model"` contents,
as the CLI sends them. The pool keeps the client's own history for its
signature replay cache, so this rewrite applies only to the copy that goes on
the wire.

### Calls around generation

- **`writeTrajectoryAcls`** runs once per account and trajectory, before the
  first generate of that trajectory.
- **Session start-up.** When an account starts a session, the pool sends the
  calls the CLI makes when it starts, in the same order and grouping. A session
  starts on the account's first use since the pool started, after 30 minutes
  without use, and every 6 hours on an account in constant use. The calls are:
  1. `userinfo` (followed by a download of the profile picture it names),
     `loadCodeAssist`
  2. `retrieveUserQuotaSummary`, `fetchUserInfo`, `fetchAvailableModels`,
     `fetchAdminControls`
  3. `listExperiments`, `loadCodeAssist`
  4. `fetchConfig` (twice), `userinfo` (and the picture again), `fetchUserInfo`
  5. `loadCodeAssist`

  Calls in the same group run concurrently. Responses are discarded. The whole
  burst is bounded to 5 seconds, and a failure never blocks the generate that
  follows. Set `ANTIGRAVITY_SESSION_BOOT=false` to turn it off.

### State across restarts

Conversation pins (which account serves a conversation), each account's last
use and the `writeTrajectoryAcls` cache are saved to
`<PROXY_DB_PATH>.session-state.json`. They are written every 30 seconds when
something changed, and once more on shutdown. A restart therefore keeps a
conversation on its account and does not repeat calls the CLI would not
repeat. The file holds no credentials. Expired entries, and entries for
accounts that are gone or disabled, are dropped when it is loaded.

## What the pool does not mirror

- **Telemetry.** The CLI sends usage events to `play.googleapis.com/log`
  (Clearcut), authenticated with the account's own OAuth token. They carry
  trajectory and cascade IDs, an installation ID and the CLI's internal
  configuration, in internal protobuf schemas. Reproducing them faithfully would
  mean rebuilding those schemas for every CLI version. Inconsistent fake
  telemetry is worse than none, so the pool sends none.
- **Content.** The system prompt and tool declarations are whatever the
  calling client sends. When that client is not `agy`, they differ from the
  CLI's.
- **Behaviour.** Many accounts behind one IP, or several people sharing one
  account, look different from a single person using the CLI, whatever the
  wire looks like.

## The CLI through the pool

The CLI has two ways to reach the pool, and only one of them shows the pool's
models. Every pool setup uses the first.

- **Gateway mode.** `AGY_LLM_GATEWAY_URL` and `AGY_LLM_GATEWAY_API_KEY` select
  it. The CLI sends the key as a Bearer token, which the pool accepts as a
  Gemini API key credential, and on start-up it fetches
  `<url>/v1beta/models?pageSize=1000` and lists what came back, taking the
  first model of that list as its default.
- **API key mode.** `modelProvider: "gemini"` in `settings.json`, with
  `GEMINI_API_KEY` and `GOOGLE_GEMINI_BASE_URL`, sends the key as
  `x-goog-api-key`. The CLI then lists its own built-in models and never asks
  the pool which ones exist, so it offers models the pool's accounts do not
  have and never learns of new ones. The pool still serves these requests.

`AGY_LLM_GATEWAY_HEADERS` adds `X-Pool-Client: antigravity` to every request of
a gateway-mode setup. For a marked request the pool answers `/v1beta/models`
with its Antigravity catalog alone, recommended models first and then the
Gemini models ahead of the Claude ones, and routes every model of that catalog
to the Antigravity accounts. Without the mark a catalog model named
`claude-*` would take the Claude provider's route. Unmarked requests get the
same answer as before, with the Gemini provider's models first.

Two rules of the CLI shaped the setups. With `modelProvider` set in
`settings.json` and no `GEMINI_API_KEY`, the CLI refuses to start even in
gateway mode. And `--settings` merges over `settings.json` instead of
replacing it. The setups therefore write `modelProvider: null` into
`settings.json`, and `agy-pool` passes the same value through `--settings`.

Checked against `agy` 1.6.0 (changelist `1046865824`).

## Moving to a new CLI version

The pool reads the CLI updater manifest at start-up and every 3 hours to learn
about new releases; `ANTIGRAVITY_VERSION_CHECK=false` turns that off. When the
manifest publishes a version newer than the pinned one, the pool logs it once,
the pool-wide stats report it under `antigravity_client`, and operators see a
warning on the home screen. The pinned pair still changes only when you move
it.

`scripts/antigravity-cli-identity.sh` does steps 1, 2 and 4 from the manifest
without installing anything: it downloads the release archive, checks it
against the manifest's SHA-512, and prints the version and the changelist
stamped in the binary, which it never executes. `--apply` writes the pair into
the repository, and `--commit` does that on a new
`chore/antigravity-cli-<version>` branch and commits it. Step 3 is still
yours.

To do it by hand:

1. Install or update `agy` and read its version: `agy --version`.
2. Read the changelist stamped into the binary:

   ```bash
   strings -n 6 "$(command -v agy)" | grep -oE "changelist [0-9]+ with baseline [0-9]+" | sort -u
   ```

   The first number is the `cl=` value. The updater keeps the previous binary
   next to the new one (`agy.<n>.old`), which is a quick way to check that the
   rule still gives the pair the pool already pins.
3. Capture a few sessions of the official CLI and compare them with what the
   pool sends. Run the CLI signed in with Google, not through the pool: unset
   `AGY_LLM_GATEWAY_URL`, `GEMINI_API_KEY` and `GOOGLE_GEMINI_BASE_URL` and pass
   `--settings '{"modelProvider":""}'`. Useful scenarios: start-up plus one
   turn, several turns with `-c`, a turn with sequential tool calls, and a turn
   with parallel tool calls.
   - Headers and bodies: run the CLI behind an intercepting proxy such as
     mitmproxy (`HTTPS_PROXY=http://127.0.0.1:<port>` and `SSL_CERT_FILE`
     pointing at the proxy's CA certificate).
   - TLS ClientHello and ALPN: a proxy changes neither, but you can check that
     without one. The ClientHello is sent in clear, so tracing the CLI's socket
     writes (for example with `strace -f -e trace=write,sendto -xx`) shows it
     as the client builds it.
4. Update `FallbackClientVersion` and `FallbackClientCL` together, and adjust
   anything the capture shows has changed.
