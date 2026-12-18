<p align="center">
  <img src="logo.png" alt="codex-pool" width="400">
</p>

<h1 align="center">codex-pool</h1>

<p align="center">
  <strong>Pool provider accounts. Give members their own access. Never swap credentials again.</strong>
</p>

---

> [!NOTE]
> **Fork Notice & Attribution**:
> This repository is a **fork** maintained by [Gustavo Martins](https://github.com/GustavoMartins123) with custom modifications and enhancements based on the original project created by **[Darvell](https://github.com/darvell)** ([darvell/codex-pool](https://github.com/darvell/codex-pool)).
>
> **Key additions and modifications implemented in this fork:**
> - **Native Windows / MSYS2 UCRT64 Support**: Automated build and install scripts (`scripts/windows/build.ps1`, `install.ps1`, `dev_proxy.ps1`, `deploy.ps1`) with automatic local toolchain detection and a complete C runtime shim (`duckdb_windows_shim.go`) resolving emutls and `std::call_once` linkage for DuckDB on modern GCC (GCC 15 and GCC 16+).
> - **Complete Z.ai Account Integration**: Support for `glm-5.3`, `glm-5.3-flash`, and `glm-5.3-flashx`, browser-based OAuth authentication with automated session polling (`/api/pool/accounts/zai/login/init`), 1-click credential import from ZCode Desktop (`~/.zcode/cli/config.json`), and secure multi-attribute account persistence.
> - **Advanced Google Antigravity Management**: Dedicated OAuth login, token re-validation and relogin workflows, quota pacing and reset window tracking, and automatic context compaction.
> - **Expanded Provider Ecosystem**: Integration and quota monitoring for OpenCode Go (`opencode_go`), Grok, Xiaomi (MiMo), Kimi, MiniMax, and Adversarial (CyberKimi).
> - **Heterogeneous Context Handoff & Transitions**: Portable conversations using canonical intermediate representation (IR) across disparate providers (Codex, Claude, Antigravity, Z.ai).

---

A reverse proxy that distributes coding-agent sessions across pooled provider accounts. Got three Codex accounts? Five Claude logins? The proxy spreads your usage across all of them automatically - no manual switching, no juggling auth files. Google subscription accounts use the Antigravity sign-in flow; Gemini remains the API-key provider.

The setup dashboard configures **Codex CLI**, **Claude Code**, **Gemini CLI**, **Antigravity CLI**, **Grok Build**, **Pi**, and **Cute Code**. Grok Build runs through the proxy without its own login and can select the other pool models; Pi merges pool providers into its existing `models.json`.

For browser, mobile, or CLI speech-to-speech agents, see [Realtime voice agents through codex-pool](docs/realtime-voice-agent.md). It uses a pooled ephemeral secret followed by a direct WebRTC session.

<p align="center">
  <img src="screenshots/analytics-dashboard.png" alt="Pool Analytics" width="700">
</p>

---

## Why

You hit rate limits. You have multiple accounts. Swapping credentials is annoying.

An operator manages provider accounts and grants members access to the pooled capacity. Members can issue guest passes for their own guests.

**codex-pool** handles it:
- Distributes sessions across all your accounts for each service
- Routes to whichever account has capacity
- Pins conversations to the same account (ensures standard cached token performance)
- Auto-refreshes tokens before they expire
- Proxies WebSocket upgrades (including Codex Responses WS and realtime `/ws` flows)
- Tracks usage so you can see who's burning through quota

---

## Screenshots

### Setup Dashboard

<p align="center">
  <img src="screenshots/local-mode.png" alt="Local Mode" width="700">
</p>

### Shared Mode
Share your pool with others using guest passes and member invites.

<p align="center">
  <img src="screenshots/friends-mode-login.png" alt="Shared Mode" width="500">
</p>

---

## Quick Start

### 1. Deploy

One command generates the secrets, prepares the storage directories, builds
the image, and starts the pool. It requires Docker with Compose, plus Bash 4.4+
and OpenSSL on Linux/macOS or PowerShell on Windows.

```bash
bash setup.sh --deploy
```

```powershell
.\setup.ps1 -Deploy
```

The script:

- Creates `.env` from `.env.example` and generates `ADMIN_TOKEN`,
  `POOL_AUTH_ENCRYPTION_KEY`, `POOL_JWT_SECRET`, and `POOL_CREDENTIAL_KEY` with
  cryptographically secure randomness. Reruns fill only missing or empty
  secrets; existing values, rotation keys, provider credentials, and other
  settings stay unchanged. Duplicate or invalid secret assignments cause an
  error before writing. Secrets are never printed, and the file is restricted
  to the current user.
- Creates `pool/` and `data/` owned by your user, so the unprivileged container
  can write to them.
- Builds and starts the stack with `scripts/deploy.sh` (Windows:
  `scripts\windows\deploy.ps1`) and waits until the container reports healthy.

Add `--monitoring` (Windows: `-Monitoring`) to also start Prometheus and
Grafana. If the deploy fails, `.env` is kept: fix Docker and rerun the same
command. Inspect failures with `docker compose logs codex-pool`.

`--deploy` always uses the repo-root `.env` because Docker Compose reads only
that file; it cannot be combined with a custom environment path. To manage
another file, run `bash setup.sh /path/to/.env` or
`.\setup.ps1 -EnvPath C:\path\to\.env` without the deploy flag. Keep this file
private and retain its keys across restarts. Key rotation remains an explicit
operation.

Without `--deploy`, the scripts only generate the environment file. The server
requires the vault key and encrypts existing plaintext credentials on first
start. Development scripts use the same `.env` as native binaries.

### 2. Create the operator

Open http://127.0.0.1:8989/. On first start the dashboard shows
**"Set up this pool"**: create the operator account with a password of at
least 12 characters. The form asks for the admin token generated in step 1:

```bash
grep "^ADMIN_TOKEN=" .env
```

```powershell
Select-String "^ADMIN_TOKEN=" .env
```

`ADMIN_TOKEN` remains a break-glass administrative credential after the
operator exists.

### 3. Add provider accounts

In the dashboard, use **"Add pool account"**:

- **Browser OAuth**: Codex, Claude, Antigravity, Z.ai, and Qwen.
- **Paste an auth JSON**: Grok.
- **Paste an API key**: Kimi, MiniMax, Xiaomi (MiMo), OpenCode Go, and
  AI Studio (Gemini).

No credential files need to be copied by hand for these flows.

#### Advanced: add accounts by file

Gemini OAuth is the only flow that requires a file drop: place the credentials
in `pool/gemini/` and the pool picks them up without a restart.

```bash
mkdir -p pool/gemini
cp ~/.gemini/oauth_creds.json pool/gemini/main.json
chmod 600 pool/gemini/*.json
```

Other providers also accept credential files under `pool/<provider>/` (for
example `pool/codex/work.json` from `~/.codex/auth.json` or
`pool/claude/main.json` from `~/.claude/credentials.json`); see
[Credential Formats](#credential-formats). The watcher hot-reloads added or
changed files, plaintext credentials are encrypted into the vault at startup,
and files must be readable only by their owner (`chmod 600`).

### 4. Point your CLI

**Codex** - `~/.codex/config.toml`:
```toml
model_provider = "codex-pool"
chatgpt_base_url = "http://127.0.0.1:8989/backend-api"

[model_providers.codex-pool]
name = "OpenAI via codex-pool proxy"
base_url = "http://127.0.0.1:8989/v1"
wire_api = "responses"
requires_openai_auth = true
```

**Claude Code**:
```bash
export ANTHROPIC_BASE_URL="http://127.0.0.1:8989"
export ANTHROPIC_API_KEY="pool"
```

**Gemini CLI**:
```bash
export CODE_ASSIST_ENDPOINT="http://127.0.0.1:8989"
```

**Antigravity CLI** (`agy`): install with `curl -fsSL https://antigravity.google/cli/install.sh | bash` (Windows: `irm https://antigravity.google/cli/install.ps1 | iex`). The setup script puts the CLI in gateway mode, which is what makes it list the pool's Antigravity models, and exports:
```bash
export AGY_LLM_GATEWAY_URL="http://127.0.0.1:8989"
export AGY_LLM_GATEWAY_API_KEY="AIzaSy-pool-..."
export AGY_LLM_GATEWAY_HEADERS="X-Pool-Client: antigravity"
```
Requests then hit `/v1beta/` with the pool key as a Bearer token. Do not set `modelProvider` in `~/.gemini/antigravity-cli/settings.json`. Its Gemini API key mode (`modelProvider: "gemini"` with `GEMINI_API_KEY` and `GOOGLE_GEMINI_BASE_URL`) makes the CLI list its own built-in models instead of asking the pool, and the CLI refuses to start while `modelProvider` is set and `GEMINI_API_KEY` is not. An earlier version of this setup selected that mode; the current one clears it.

Smoke-test the full chain with the real CLI:
```bash
agy models
agy -p "Reply with exactly: pool-ok" --model gemini-3.8-flash-high --output-format json
```

To disconnect a client and restore the default Google sign-in, delete the `Antigravity Pool Configuration` block from `~/.zshrc`/`~/.bashrc` (Windows: clear the user-scope variables with `[Environment]::SetEnvironmentVariable('AGY_LLM_GATEWAY_URL', $null, 'User')` and the same for `AGY_LLM_GATEWAY_API_KEY` and `AGY_LLM_GATEWAY_HEADERS`).

To keep `agy` on its default Google sign-in and reach the pool through a separate command, open "Keep agy on its Google sign-in" on the Setup page instead of running the main setup command. It installs `agy-pool` (`~/.local/bin/agy-pool` on macOS and Linux, `agy-pool.cmd` next to `agy` on Windows):
```bash
curl -sL "https://pool.example.com/setup/antigravity/<one-time link>?mode=command" | bash
```
The pool key goes to `~/.config/codex-pool/agy.env` (mode 600 on Unix). `agy-pool` loads those variables and runs `agy --settings ~/.config/codex-pool/agy-settings.json`, whose `modelProvider: null` undoes the API key mode an earlier setup may have left in `settings.json`. Both apply to that session only, so `settings.json`, the shell profiles and plain `agy` stay as they are. To rotate the key, run the command again with a new link. If an earlier setup already pointed `agy` at the pool, the installer says so; remove that configuration as described above to give `agy` its Google sign-in back.

**Google Antigravity account**: open the dashboard, choose "Contribute an account", then press "Google Antigravity". The popup completes the callback automatically. Pasting the callback URL remains available when popups are blocked.

Antigravity accounts show the plan Google reports for them, such as "Google AI Ultra". A Google One family member receives the family's plan, and Google does not say who pays for it, so an operator can tick "Family plan" in the account details to mark it; the accounts list and details then label it Family. The plan is checked again when an account starts a session and when you verify it, so a plan that changed while the account sat idle shows after either.

The sign-in flow uses Antigravity's shipped Google OAuth client and its fixed `http://localhost:51121/oauth-callback` redirect, matching CLIProxyAPI and VibeProxy. When the pool runs on the same machine as the browser, the popup completes on its own. For a remote pool, paste the failed localhost callback URL into the contribution dialog; the state and PKCE verifier are still checked before exchange.

`ANTIGRAVITY_OAUTH_CLIENT_ID`, `ANTIGRAVITY_OAUTH_CLIENT_SECRET`, and `ANTIGRAVITY_OAUTH_REDIRECT_URI` remain available for tests or a separately registered Google OAuth client. `ANTIGRAVITY_CLIENT_VERSION` and `ANTIGRAVITY_CLIENT_CL` override the pinned Antigravity CLI version and changelist used in upstream requests; set them together. `UPSTREAM_ANTIGRAVITY_BASE`, `UPSTREAM_ANTIGRAVITY_DAILY_BASE`, and `UPSTREAM_ANTIGRAVITY_ONBOARD_BASE` override the production, generation, and onboarding Cloud Code Assist hosts.

Upstream traffic mirrors the official CLI: its User-Agent, HTTP/1.1 connections per account, its trajectory request IDs and labels, `writeTrajectoryAcls`, and the calls it makes at start-up. [Antigravity client parity](docs/antigravity-client-parity.md) covers what is mirrored, what is not, and how to move to a new CLI version. `ANTIGRAVITY_SESSION_BOOT=false` turns off the start-up calls, and `ANTIGRAVITY_VERSION_CHECK=false` stops the check that warns operators about a newer CLI release. `UPSTREAM_ANTIGRAVITY_AICODE_BASE` and `UPSTREAM_GOOGLE_USERINFO_URL` override the `aicode` and Google `userinfo` hosts those calls use.

**Z.ai Individual Coding Plan account**: choose "Z.ai" in "Contribute an account" to sign in via the browser ZCode OAuth flow (with automated session polling), import your existing configuration with a single click from ZCode Desktop (`~/.zcode/cli/config.json`), or enter an API key manually. The pool issues a short-lived Project Access Token for the account's `codex-pool` key, checks the active Coding Plan (quota, then subscription list) and a model request with it, and saves the account in `pool/zai/` without any key or token other than the Z.ai sign-in token. Signing in again with the same Z.ai account updates it; when Z.ai refuses the sign-in, the account shows "relogin" and stops serving. Manual keys are accepted only when the Coding Plan quota recognises them (pay-as-you-go keys are refused). On Linux, files are created with mode `0600`.

### Run without Docker

Native binaries load `.env` from the working directory before configuration.
Change `POOL_DIR`, `PROXY_DB_PATH`, and `DUCKDB_PATH` to local paths before
starting natively. Use `-env-file /path/to/.env` to select another file, or
`-env-file=` to explicitly use only the process environment. Docker uses this
process-only mode with the variables injected by Compose.

Existing process variables take priority, including empty values. Missing,
unreadable, invalid, or duplicate assignments stop startup before storage opens.
The file supports UTF-8, CRLF, `export`, quoted values, and inline comments;
variable interpolation, shell commands, and multiline values are rejected.
For Windows paths, use unquoted or single-quoted values. In double quotes,
only `\\`, `\"`, `\n`, `\r`, and `\t` escapes are supported.

Builds include the dashboard. Run the binary from a directory where you want
`pool/`, `data/`, and optional `config.toml` to live.

**Linux (Docker with Buildx):**

```bash
./scripts/build.sh amd64
./dist/linux-amd64/codex-pool
```

Use `arm64` for a Linux ARM64 host. To build and install for the current Linux
architecture, run `./scripts/install.sh` (default: `~/.local/bin`); pass a
directory to change the install location.

**Windows 10+ (PowerShell, Go 1.26.11+, Node.js 24+, and MSYS2 UCRT64 GCC):**

```powershell
.\scripts\windows\build.ps1
.\dist\windows-amd64\codex-pool.exe
```

Run `.\scripts\windows\install.ps1` to build and install into
`$env:LOCALAPPDATA\Programs\codex-pool`, or pass `-InstallDir` to choose a
directory. The build script uses `C:\msys64\ucrt64\bin`; pass `-CompilerBin`
to select a custom compiler directory.

MSYS2 UCRT64 GCC 15.2.0 is required by the pinned DuckDB bindings. CI installs
the compiler and runtime packages at version `15.2.0-14`; GCC 16 cannot link
these bindings because its C++ runtime no longer provides the required emulated
TLS symbols.
Windows builds target `amd64`; DuckDB's pinned bindings do not
include a Windows ARM64 target. Installation copies only the executable and
does not change `PATH` or create a service.
Atomic credential replacement requires Windows POSIX rename support and a
filesystem that supports it. Unsupported platforms or filesystems return an
explicit error; no alternative replacement mechanism is used.

For development, use `scripts/dev_proxy.sh` on Linux or
`scripts/windows/dev_proxy.ps1` on Windows after building the dashboard. For
Docker deployment, use `scripts/deploy.sh` or
`scripts/windows/deploy.ps1`, respectively.

For a VPS behind Traefik, see [Traefik deployment and migration](docs/deploy-traefik.md).

### Runner

To run agents on another machine, see the [runner guide](docs/runner.md).
The `runner-v*` releases publish `runnerd` binaries for Windows, Linux, and macOS
with `SHA256SUMS`. Pairing and execution use a single `runner.launch.json` file.

---

## Pool Passport

Members sign in with a username or email and may add a passkey. They can manage their own profile, client credentials, usage, and revocable guest passes. Guests can manage their own profile and clients and inspect their own usage. Operators additionally manage global pool analytics, principals, provider accounts, route diagnostics, audit events, and operational administration from the Signal Room. `ADMIN_TOKEN` remains a break-glass administrative credential.

Guest passes issued by members expire within 90 days, and a member may hold at most ten usable passes at once; operators are exempt. A guest's requests also count against the budget of the principal who issued the pass. Suspending or expiring a member suspends their guest passes and the account grants they issued until the member is active again.

The retired pool-user system is gone as an authority: setup downloads use single-use nonces minted on demand, and a one-shot retirement at boot imports any remaining `data/pool_users.json` identities as guest principals (metadata only — their old tokens never authenticate) and revokes every `legacy-*` client credential. Re-adding the file later has no effect.

---

## Configuration

```toml
listen_addr = "127.0.0.1:8989"
pool_dir = "pool"
db_path = "./data/proxy.db"
public_url = "https://pool.example.com"

[pool_users]
# Final metadata-only import of the retired pool-user store; ignored after
# the one-shot retirement has completed.
storage_path = "./data/pool_users.json"
```

Run `setup.sh` or `setup.ps1` to generate the stable Passport, signing, administrative, and vault secrets in `.env` (see Quick Start). `ADMIN_TOKEN` remains the break-glass operator credential.

Environment variable `PROXY_MAX_INMEM_BODY_BYTES` controls how large a request body can be before the proxy streams it directly (no retries). Default is 16777216 (16 MiB).

Conversation pins, each account's last use, and the Antigravity `writeTrajectoryAcls` cache are kept in `<PROXY_DB_PATH>.session-state.json` (`./data/proxy.db.session-state.json` by default), so a restart keeps conversations on their accounts. The file holds no credentials, is rewritten when that state changes. Delete it while the pool is stopped to start fresh.

Each principal holds at most 128 conversation pins. When a new conversation needs a pin past that limit, the principal's least recently used pin is dropped instead of refusing the request; the next turn of that older conversation is routed again.

### Canary experiments

```toml
[experiments.canary."gpt-5.6-sol"]
candidate = "gpt-6-astra"
percent = 10
shadow = true
```

Canary rules with `shadow = true` record a routing-only observation — no
second upstream call. Sending the candidate model as **real duplicate
traffic** is a separate opt-in feature:

```toml
[experiments.traffic]
enabled = true
experiments = ["gpt-5.6-sol->gpt-6-astra"]  # canary rule names allowed to send traffic
accounts = ["codex-a"]                      # only these accounts may serve shadow legs
principals = ["user-c-<id>"]                # only these principals generate them
max_inflight = 1
daily_request_budget = 100
timeout_seconds = 120
detach_from_client = false                  # true keeps the leg after the client leaves
```

Traffic legs carry a `-traffic-shadow` request id and are recorded under the
`traffic-shadow` variant; missing allowlists, budget, concurrency or deadline reject the configuration.
The budget reservation must persist successfully before any traffic is sent.

Configuration uses the same resolved path at startup and during reload. An
explicit missing `CONFIG_PATH`, unknown TOML keys and malformed settings are
errors. Only an absent implicit `config.toml` selects env-only configuration.
A rejected reload retains the previous settings.

### Security hardening

The pool ships fail-closed controls for network, credential and log hygiene.
Everything below is documented in `config.toml.example` and `.env.example`.

**Client IP attribution.** `CF-Connecting-IP`, `X-Forwarded-For` and
`X-Real-IP` are only honored when the peer address matches `trusted_proxies`
(env `PROXY_TRUSTED_PROXIES`, accepts CIDR). When unset, only loopback peers
are trusted, so a direct client cannot spoof its origin. Forwarding chains are
read from right to left through trusted hops; malformed forwarding headers
from a trusted peer reject the request.

**Sign-in protection.** Failed admin-token, metrics-token and password
attempts ban the client network (IPv6 grouped by /64) for 30 minutes after
five failures; a banned network cannot keep guessing even with the right
secret. Password sign-in is also limited to 20 attempts per network every five
minutes before any Argon2 work, and an account refuses password sign-in for 15
minutes after ten failures from any network (unknown logins are locked the
same way, and passkey sign-in is unaffected). When every verification slot is
busy, sign-in answers 503 without counting a failure. Bans and account locks
survive restarts; they are stored as salted HMACs, never as raw addresses or
logins.

**Access policy.** `ip_access_allow` / `ip_access_deny` (env `PROXY_IP_ALLOW` /
`PROXY_IP_DENY`) gate requests by IP or CIDR. Deny always wins over allow, and
only local GET/HEAD probes to `/healthz`, `/livez` and `/readyz` bypass
the policy so container health checks keep working. An empty
allow list leaves the pool unrestricted.

**IP privacy.** Enabled by default. Raw client IPs are not persisted (values
stored by earlier versions are wiped at startup) and route traces carry a
salted hash instead, so per-origin analytics keep working without the PII.
`origin_hash_window_hours` rotates the salt per window; `origin_retention_days`
prunes old origin metadata. Opt out with `PROXY_IP_PRIVACY=false` or
`ip_privacy = false`.

**Response headers.** Every response carries `X-Content-Type-Options`,
`Referrer-Policy`, `Permissions-Policy` and a CSP. Responses without their own
policy get `default-src 'none'; frame-ancestors 'none'; base-uri 'none';
form-action 'none'`; the dashboard, the status page and the cute-code landing
replace it with the narrowest policy that renders them (the landing allows its
inline script by SHA-256 hash only). `Strict-Transport-Security` is sent when
the request arrives over HTTPS, through a proxy reporting
`X-Forwarded-Proto: https`, or when `public_url` is HTTPS.
Authenticated, credential-bearing and probe surfaces (`/api/`, `/admin/`,
`/setup/`, `/config/`, `/metrics`, `/oauth/token`) additionally get
`Cache-Control: no-store`.

**Secret redaction.** Log samples, route traces and error strings built from
upstream bodies funnel through a central redactor that masks bearer/basic
headers, `sk-` keys, JWTs, Google keys (`AIza…`, `ya29.`, `1//`), pool refresh
tokens, session cookies, `secret: value` pairs and credentials embedded in URLs.
Two independent layers apply it:

- call sites redact at the source — the OAuth token exchange, refresh, profile
  and bootstrap errors from every provider, and the upstream failure paths in
  the proxy retry loop, redact the body before building an error, so neither the
  log nor the client-visible error carries it;
- the process log stream itself is wrapped (`redactWriter`), because the pool
  has hundreds of log call sites and the standard logger offers no per-call
  hook. It also escapes newlines embedded by callers, so client-controlled
  values cannot forge log lines.

Response headers are summarized through an allowlist rather than dumped:
`debugHeaderSummary` redacts anything whose name announces a credential
(`authorization`, `cookie`, or any name containing token/secret/session/
password/api-key) and truncates the rest. This is deliberately stricter than
pattern matching, because an opaque token in a provider-specific header does
not look like any known credential shape.

**File permissions.** On POSIX hosts the pool refuses to start when a
credential file under `pool/` is group- or world-accessible; a permissive pool
directory is tightened to `0700` automatically.

**Credential vault.** `POOL_CREDENTIAL_KEY` (64 hex characters, or a
passphrase of at least 32 characters) is **required**: the server refuses to
start without it, and every upstream credential file in `pool/` is encrypted
at rest with AES-256-GCM, using a fresh nonce per record and a versioned
envelope (`{"cpvault":1,"kv":N,...}`).

- Startup encrypts valid plaintext account JSON and authenticates every existing
  envelope, including those with the current key version. Invalid envelopes or
  wrong keys abort startup without rewriting the rejected file. Runtime reads
  reject plaintext; importing plaintext requires the explicit startup migration.
- **Verify** offline that every file decodes with the current key:
  `codex-pool -check-credentials`.
- **Rotate** by moving the current key to `POOL_CREDENTIAL_KEY_PREVIOUS`
  (optionally `POOL_CREDENTIAL_KEY_PREVIOUS_VERSION`) and setting the new
  `POOL_CREDENTIAL_KEY` with an incremented `POOL_CREDENTIAL_KEY_VERSION`.
  The previous key stays valid for reads; the next startup re-encrypts
  everything to the current version.
- **Roll back** to plaintext with the `-decrypt-credentials` startup flag
  (requires the key).
- Every credential write path goes through the vault, including Codex
  re-login and Z.ai OAuth; `pool/` files therefore never hold readable
  upstream tokens once a key is configured.
- Not covered: `data/pool_users.json` (pool-user download tokens) is
  protected by Passport sealing and OS file permissions, not by this vault.

**Keys and tokens.** [docs/crypto.md](docs/crypto.md) lists every secret and
the format it must have, the versioned client token formats and their legacy
window, the `-crypto-status` inventory, and the rotation and recovery steps
for each key.

See [verification instructions](docs/verification.md) for dependency gates,
platform race tests, and a disposable Docker/vault acceptance run.

### Smart routing

The default `balanced` policy scores quota headroom, reset timing, health,
TTFT, throughput, conversation affinity, inflight load, and recent failures.
Select another built-in profile per request with
`X-Pool-Routing: fast` or use a model alias such as
`pool/throughput/gpt-5.6`. Available profiles are `balanced`, `fast`,
`throughput`, `quota-saver`, `drain`, `sticky`, and `legacy`.

Profiles and their weights are configurable under `[routing]` and
`[routing.profiles.<name>]`; see `config.toml.example`. Route traces expose
the selected profile, normalized signals, weights, alternatives, and score.

When a conversation changes provider, the pool keeps provider-local IDs
separate, removes incompatible response/session/cache identifiers, rebuilds
portable message and tool history, and compacts normalized context above
100,000 estimated tokens. The response headers `X-Pool-Context-Handoff`,
`X-Pool-Context-Compacted`, and `X-Pool-Context-Warning` describe those
actions when applicable.

### Model capability discovery

Authenticated clients can query `GET /api/pool/models` for the pool's model catalog, current account availability, and provider capabilities. The response includes a `schema_version`; clients should ignore fields they do not understand and treat an unknown schema version as unsupported.

Models with provider-hosted web search advertise both `capabilities.web_search` and a declarative `native_tools.web_search` route:

```json
{
  "id": "grok-4.5",
  "provider": "grok",
  "capabilities": { "web_search": true },
  "native_tools": {
    "web_search": {
      "protocol": "openai-responses",
      "endpoint": "/v1/responses",
      "tool_type": "web_search"
    }
  },
  "available_now": true
}
```

Native-tool endpoints are same-origin relative paths. The `native_tools` map key is also the wire tool name for protocols that require one; `tool_type` is the provider-specific type value. Capability means the model and protocol support the tool, while `available_now` separately reports whether an account can currently be routed. The catalog never includes account credentials.

---

## Credential Formats

**Codex** - `pool/codex/*.json`
```json
{"tokens": {"access_token": "...", "refresh_token": "...", "account_id": "acct_..."}}
```

**Claude** - `pool/claude/*.json`
```json
{"claudeAiOauth": {"accessToken": "...", "refreshToken": "...", "expiresAt": 1234567890000}}
```

**Gemini** - `pool/gemini/*.json`
```json
{"access_token": "ya29...", "refresh_token": "1//...", "expiry_date": 1234567890000}
```

**Antigravity** - `pool/antigravity/*.json`
```json
{"type":"antigravity","access_token":"ya29...","refresh_token":"1//...","email":"person@example.com","project_id":"project-id","expiry_date":1234567890000}
```

**Z.ai** - `pool/zai/*.json`
```json
{"auth_type": "oauth_pat", "user_id": "...", "zai_access_token": "...", "organization_id": "...", "project_id": "...", "api_key_id": "...", "plan_type": "coding_plan", "plan_level": "pro", "label": "my-account"}
```
*(Accounts linked by browser sign-in. Traffic uses short-lived Project Access Tokens issued from `zai_access_token`; they are kept in memory only. Manual keys are `{"api_key": "...", "plan_type": "coding_plan"}`. Older sign-ins with `"auth_type": "oauth"` and a copied `api_key` keep working; a relogin converts them.)*

**OpenCode Go** - `pool/opencode_go/*.json`
```json
{"api_key": "sk-..."}
```

**Grok** - `pool/grok/*.json`
```json
{"access_token": "...", "refresh_token": "...", "plan_type": "grok"}
```

**Xiaomi (MiMo)** - `pool/xiaomi/*.json`
```json
{"api_key": "tp-..."}
```

**Kimi** - `pool/kimi/*.json`
```json
{"api_key": "sk-..."}
```

**MiniMax** - `pool/minimax/*.json`
```json
{"api_key": "..."}
```

OpenCode Go models are namespaced as `opencode-go/<model-id>` (e.g. `opencode-go/longcat-2.0`), matching OpenCode's own config convention. Bare IDs also route to Go unless another provider already claims them (`kimi-k3` is Go-only; bare `mimo-v2.5-pro` stays on Xiaomi, bare `grok-4.6` stays on Grok). Go quota (rolling/weekly/monthly from `GET /zen/go/v1/usage`) is polled every 15 minutes; the weekly window drives routing score. Configure a different endpoint with `UPSTREAM_OPENCODE_GO_BASE`.

Antigravity model names come from Google's live `fetchAvailableModels` response. Use `antigravity/<model-id>` to force this provider. `/api/pool/models`, `/v1/models`, `/v1beta/models`, Pi, Cute Code, and the Codex catalog consume the same registry. Temporary quota exhaustion changes `available_now` without removing a supported model from the catalog. An Antigravity CLI in gateway mode sends `X-Pool-Client: antigravity`; for those requests `/v1beta/models` answers with this catalog alone and every model in it routes to the Antigravity accounts.

---

## Credits & Upstream Reference

This project is a fork of the original [codex-pool](https://github.com/darvell/codex-pool) created by **[Darvell](https://github.com/darvell)**. Special thanks and full credit to Darvell for the foundational architecture, reverse proxy design, session multiplexing, and dashboard implementation.

---

## Disclaimer

This pools credentials you own. Using multiple accounts or sharing access may violate terms of service. If something goes sideways, that's on you.

---

## License

MIT
