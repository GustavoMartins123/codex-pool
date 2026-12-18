package main

import (
	"fmt"
	"net/http"
	"strings"
)

// antigravityGatewaySettings is merged into the CLI settings by the setups.
// An earlier pool setup selected the Gemini API key provider, and with it set
// and no GEMINI_API_KEY the CLI refuses to start even in gateway mode.
var antigravityGatewaySettings = map[string]any{"modelProvider": nil}

// serveAntigravitySetupScript configures the Antigravity CLI (agy) to use the
// pool. The CLI's gateway mode is selected by AGY_LLM_GATEWAY_URL and
// AGY_LLM_GATEWAY_API_KEY: requests then go to <url>/v1beta/... with the key
// as a Bearer token, which the pool authenticates through its gemini_api_key
// credential parsing, and the CLI lists the models the pool returns instead
// of its built-in ones. AGY_LLM_GATEWAY_HEADERS marks every request so the
// pool answers with its Antigravity catalog.
func (h *proxyHandler) serveAntigravitySetupScript(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/setup/antigravity/")
	if !validSetupToken(token) {
		http.Error(w, "invalid token", http.StatusBadRequest)
		return
	}
	// mode=command installs a separate agy-pool command instead of pointing
	// agy itself at the pool. On Windows the Setup page offers that as a
	// one-liner over the JSON config, so the script exists for bash only;
	// refuse before the one-time link is spent.
	separateCommand := r.URL.Query().Get("mode") == "command"
	if separateCommand && wantsPowerShell(r) {
		http.Error(w, "the separate agy-pool command is installed on Windows with the PowerShell command on the Setup page", http.StatusBadRequest)
		return
	}
	publicURL, err := h.getEffectivePublicURL(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if h.passport == nil {
		http.Error(w, "passport not configured", http.StatusServiceUnavailable)
		return
	}
	// The script embeds the pool API key, so this is the single redemption of
	// the nonce.
	user := passportClientAsPoolUser(h, h.passport.redeemConfigDownloadNonce(token))
	if user == nil {
		http.Error(w, "invalid token", http.StatusNotFound)
		return
	}

	secret := h.passportConfig.jwtSecret
	if secret == "" {
		http.Error(w, "JWT secret not configured", http.StatusServiceUnavailable)
		return
	}
	apiKey := generateGeminiAPIKey(secret, user)

	noStore(w)

	if separateCommand {
		w.Header().Set("Content-Type", "text/x-shellscript")
		w.Write([]byte(antigravityCommandSetupScript(publicURL, apiKey)))
		return
	}

	if wantsPowerShell(r) {
		script := fmt.Sprintf(`#requires -Version 5.1
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$BaseUrl = '%s'
$ApiKey = '%s'
$GatewayHeaders = '%s: antigravity'

# PS 5.1 writes UTF-8 with BOM which breaks parsers. Write without BOM.
function Set-Utf8NoBom {
  param([string]$Path, [string]$Value)
  $utf8 = New-Object System.Text.UTF8Encoding($false)
  [System.IO.File]::WriteAllText($Path, $Value, $utf8)
}

# Atomic variant for existing files: full write + flush to a temp sibling,
# then swap into place so a mid-write failure cannot truncate the original.
function Set-Utf8NoBomAtomic {
  param([string]$Path, [string]$Value)
  $utf8 = New-Object System.Text.UTF8Encoding($false)
  $tmp = Join-Path (Split-Path -Parent $Path) ('.' + (Split-Path -Leaf $Path) + '.tmp')
  $stream = New-Object System.IO.FileStream($tmp, [System.IO.FileMode]::Create, [System.IO.FileAccess]::Write, [System.IO.FileShare]::None)
  try {
    $bytes = $utf8.GetBytes($Value)
    $stream.Write($bytes, 0, $bytes.Length)
    $stream.Flush($true)
  } finally {
    $stream.Close()
  }
  try { (Get-Acl -LiteralPath $Path) | Set-Acl -LiteralPath $tmp } catch {}
  try {
    [System.IO.File]::Replace($tmp, $Path, $null)
  } catch {
    Copy-Item -LiteralPath $tmp -Destination $Path -Force
    Remove-Item -LiteralPath $tmp -Force
  }
}

Write-Host 'Configuring Antigravity CLI for pool access...'
Write-Host ''

# An earlier pool setup selected the Gemini API key provider in
# ~/.gemini/antigravity-cli/settings.json; with it set and no GEMINI_API_KEY
# the CLI refuses to start. Clear it.
$settingsPath = Join-Path $HOME '.gemini\antigravity-cli\settings.json'
if (Test-Path $settingsPath) {
  $settings = $null
  try {
    $settings = Get-Content $settingsPath -Raw | ConvertFrom-Json
  } catch {
    Write-Host ($settingsPath + ' is not valid JSON.')
    Write-Host 'Remove "modelProvider" from it manually, then re-run this setup.'
    exit 1
  }
  if ($null -eq $settings) {
    Write-Host ($settingsPath + ' is empty or unreadable.')
    Write-Host 'Remove "modelProvider" from it manually, then re-run this setup.'
    exit 1
  }
  if ($null -ne $settings.PSObject.Properties['modelProvider'] -and $null -ne $settings.modelProvider) {
    $backup = $settingsPath + '.bak.' + (Get-Date -Format 'yyyyMMddHHmmss')
    Copy-Item $settingsPath $backup
    $settings.modelProvider = $null
    $json = $settings | ConvertTo-Json -Depth 10
    Set-Utf8NoBomAtomic -Path $settingsPath -Value $json
    Write-Host ('Cleared modelProvider in ' + $settingsPath + ' (backup: ' + $backup + ')')
  }
}

# Point the CLI at the pool in gateway mode, which lists the pool's own
# Antigravity catalog instead of the CLI's built-in models
$env:AGY_LLM_GATEWAY_URL = $BaseUrl
$env:AGY_LLM_GATEWAY_API_KEY = $ApiKey
$env:AGY_LLM_GATEWAY_HEADERS = $GatewayHeaders

# Persist for future PowerShell, CMD, Windows Terminal, and IDE processes
[Environment]::SetEnvironmentVariable('AGY_LLM_GATEWAY_URL', $BaseUrl, 'User')
[Environment]::SetEnvironmentVariable('AGY_LLM_GATEWAY_API_KEY', $ApiKey, 'User')
[Environment]::SetEnvironmentVariable('AGY_LLM_GATEWAY_HEADERS', $GatewayHeaders, 'User')
Write-Host 'Saved AGY_LLM_GATEWAY_URL, AGY_LLM_GATEWAY_API_KEY and AGY_LLM_GATEWAY_HEADERS to the user environment.'

# Remove pool blocks written by earlier setup versions from the PowerShell profile
$profilePath = $PROFILE.CurrentUserAllHosts
if (Test-Path $profilePath) {
  $start = '# >>> Antigravity Pool Configuration >>>'
  $end = '# <<< Antigravity Pool Configuration <<<'
  $existing = ''
  try { $existing = Get-Content -Path $profilePath -Raw } catch {}
  if ($null -ne $existing -and $existing) {
    $pattern = [regex]::Escape($start) + '.*?' + [regex]::Escape($end)
    if ([regex]::IsMatch($existing, $pattern, [Text.RegularExpressions.RegexOptions]::Singleline)) {
      $updated = [regex]::Replace($existing, $pattern, '', [Text.RegularExpressions.RegexOptions]::Singleline)
      Set-Utf8NoBom -Path $profilePath -Value $updated
      Write-Host ('Removed stale pool block from ' + $profilePath)
    }
  }
}

Write-Host ''
Write-Host 'Setup complete!'
Write-Host ''
Write-Host ('Antigravity CLI will use the pool proxy at: ' + $BaseUrl)
Write-Host 'No Google login required - the pool key authenticates requests.'
Write-Host ''
if (-not (Get-Command agy -ErrorAction SilentlyContinue)) {
  Write-Host 'Antigravity CLI is not installed.'
  Write-Host 'Install it with:'
  Write-Host '  irm https://antigravity.google/cli/install.ps1 | iex'
} else {
  Write-Host 'Start a new terminal, then run agy.'
}
`, publicURL, apiKey, antigravityGatewayHeader)

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(script))
		return
	}

	script := fmt.Sprintf(`#!/bin/bash
set -e
BASE_URL="%s"
API_KEY="%s"
GATEWAY_HEADER="%s"

echo "Configuring Antigravity CLI for pool access..."
echo ""

# Point the CLI at the pool in gateway mode, which lists the pool's own
# Antigravity catalog instead of the CLI's built-in models
export AGY_LLM_GATEWAY_URL="$BASE_URL"
export AGY_LLM_GATEWAY_API_KEY="$API_KEY"
export AGY_LLM_GATEWAY_HEADERS="$GATEWAY_HEADER: antigravity"

# An earlier pool setup selected modelProvider=gemini in
# ~/.gemini/antigravity-cli/settings.json; with it set and no GEMINI_API_KEY
# the CLI refuses to start. Clear it through a real JSON parser, so values
# like modelProvider=null or keys nested in other objects cannot fool a
# text match.
SETTINGS_FILE="$HOME/.gemini/antigravity-cli/settings.json"

clear_provider() {
    if command -v python3 >/dev/null 2>&1; then
        python3 - "$SETTINGS_FILE" <<'PY'
import json
import os
import sys
import tempfile

path = sys.argv[1]
with open(path, encoding="utf-8") as handle:
    data = json.load(handle)
if not isinstance(data, dict) or data.get("modelProvider") is None:
    raise SystemExit(0)
data["modelProvider"] = None
directory = os.path.dirname(path) or "."
tmp_fd, tmp = tempfile.mkstemp(prefix=".settings.", suffix=".tmp", dir=directory)
try:
    with os.fdopen(tmp_fd, "w", encoding="utf-8") as handle:
        json.dump(data, handle, indent=2, ensure_ascii=False)
        handle.write("\n")
        handle.flush()
        os.fsync(handle.fileno())
    os.chmod(tmp, os.stat(path).st_mode & 0o777)
    os.replace(tmp, path)
except BaseException:
    try:
        os.unlink(tmp)
    except OSError:
        pass
    raise
PY
    elif command -v node >/dev/null 2>&1; then
        node -e 'const fs=require("fs"),path=require("path");const p=process.argv[1];const data=JSON.parse(fs.readFileSync(p,"utf8"));if(data===null||typeof data!=="object"||Array.isArray(data)||data.modelProvider==null){process.exit(0);}data.modelProvider=null;const tmp=path.join(path.dirname(p),".settings."+process.pid+".tmp");try{const fd=fs.openSync(tmp,"w",0o600);try{fs.writeFileSync(fd,JSON.stringify(data,null,2)+"\n","utf8");fs.fsyncSync(fd);}finally{fs.closeSync(fd);}try{fs.chmodSync(tmp,fs.statSync(p).mode&0o777);}catch(e){}fs.renameSync(tmp,p);}catch(err){try{fs.unlinkSync(tmp);}catch(e){}throw err;}' "$SETTINGS_FILE"
    else
        return 2
    fi
}

# Only a string value needs clearing; a missing or null one already means
# the default backend, so a re-run leaves the file and its backups alone.
if [ -f "$SETTINGS_FILE" ] && grep -Eq '"modelProvider"[[:space:]]*:[[:space:]]*"' "$SETTINGS_FILE"; then
    STAMP="$(date +%%Y%%m%%d%%H%%M%%S)"
    rm -f "$SETTINGS_FILE".bak.* "$(dirname "$SETTINGS_FILE")"/.settings.*.tmp 2>/dev/null || true
    cp "$SETTINGS_FILE" "$SETTINGS_FILE.bak.$STAMP"
    if clear_provider; then
        echo "✓ $SETTINGS_FILE no longer selects the Gemini API key provider"
    else
        echo "✗ Remove \"modelProvider\" from $SETTINGS_FILE manually (python3 or node is required to edit it safely)."
        echo "  A copy was saved as $SETTINGS_FILE.bak.$STAMP."
    fi
fi

# Persist env vars in every existing shell profile between pool markers
add_to_profile() {
    updated=0
    for profile in "$HOME/.zshrc" "$HOME/.bashrc"; do
        if [ -f "$profile" ]; then
            # Remove a previous pool block so re-runs stay idempotent
            sed -i.bak '/# >>> Antigravity Pool Configuration >>>/,/# <<< Antigravity Pool Configuration <<</d' "$profile"
            rm -f "$profile.bak"
            cat >> "$profile" << ENVEOF

# >>> Antigravity Pool Configuration >>>
export AGY_LLM_GATEWAY_URL="$BASE_URL"
export AGY_LLM_GATEWAY_API_KEY="$API_KEY"
export AGY_LLM_GATEWAY_HEADERS="$GATEWAY_HEADER: antigravity"
# <<< Antigravity Pool Configuration <<<
ENVEOF
            echo "✓ Added Antigravity pool config to $(basename "$profile")"
            updated=1
        fi
    done

    if [ "$updated" -eq 0 ]; then
        case "${SHELL:-}" in
            *bash*) profile="$HOME/.bashrc" ;;
            *) profile="$HOME/.zshrc" ;;
        esac
        cat >> "$profile" << ENVEOF

# >>> Antigravity Pool Configuration >>>
export AGY_LLM_GATEWAY_URL="$BASE_URL"
export AGY_LLM_GATEWAY_API_KEY="$API_KEY"
export AGY_LLM_GATEWAY_HEADERS="$GATEWAY_HEADER: antigravity"
# <<< Antigravity Pool Configuration <<<
ENVEOF
        echo "✓ Created $(basename "$profile") with Antigravity pool config"
    fi
}

add_to_profile

echo ""
echo "Setup complete!"
echo ""
echo "Antigravity CLI will use the pool proxy at: $BASE_URL"
echo "No Google login required - the pool key authenticates requests."
echo ""
if ! command -v agy >/dev/null 2>&1; then
    echo "Antigravity CLI is not installed."
    echo "Install it with:"
    echo "  curl -fsSL https://antigravity.google/cli/install.sh | bash"
else
    echo "Start a new terminal (or 'source ~/.zshrc' / 'source ~/.bashrc'), then run 'agy'."
fi
`, publicURL, apiKey, antigravityGatewayHeader)

	w.Header().Set("Content-Type", "text/x-shellscript")
	w.Write([]byte(script))
}

// antigravityCommandSetupScript installs agy-pool, a command that runs agy
// through the pool while plain agy keeps its own settings and Google sign-in.
// The pool key lives in ~/.config/codex-pool/agy.env, readable only by the
// user, and gateway mode is passed to each agy-pool session through the
// environment and --settings, so neither settings.json nor the shell
// profiles change.
func antigravityCommandSetupScript(publicURL, apiKey string) string {
	return fmt.Sprintf(`#!/bin/bash
set -euo pipefail
BASE_URL="%s"
API_KEY="%s"
GATEWAY_HEADER="%s"

echo "Installing agy-pool: the Antigravity CLI through the pool, with plain agy left as it is..."
echo ""

CONFIG_DIR="$HOME/.config/codex-pool"
ENV_FILE="$CONFIG_DIR/agy.env"
SETTINGS_FILE="$CONFIG_DIR/agy-settings.json"
BIN_DIR="$HOME/.local/bin"
WRAPPER="$BIN_DIR/agy-pool"

mkdir -p "$CONFIG_DIR" "$BIN_DIR"
chmod 700 "$CONFIG_DIR"

# Each file is written next to its destination and moved into place, so a
# failure never leaves a half-written key or command behind.
tmp="$(mktemp "$CONFIG_DIR/.agy.env.XXXXXX")"
chmod 600 "$tmp"
printf '# Antigravity CLI credentials for codex-pool, read only by agy-pool\nAGY_LLM_GATEWAY_URL="%%s"\nAGY_LLM_GATEWAY_API_KEY="%%s"\nAGY_LLM_GATEWAY_HEADERS="%%s: antigravity"\n' "$BASE_URL" "$API_KEY" "$GATEWAY_HEADER" > "$tmp"
mv -f "$tmp" "$ENV_FILE"
echo "✓ Saved the pool key to $ENV_FILE"

tmp="$(mktemp "$CONFIG_DIR/.agy-settings.json.XXXXXX")"
# --settings merges over the user's own settings.json, so null undoes a
# modelProvider an earlier pool setup left there.
printf '{\n  "modelProvider": null\n}\n' > "$tmp"
mv -f "$tmp" "$SETTINGS_FILE"

tmp="$(mktemp "$BIN_DIR/.agy-pool.XXXXXX")"
cat > "$tmp" <<'WRAPPER'
#!/usr/bin/env bash
# agy-pool runs the Antigravity CLI through codex-pool. Plain agy keeps its
# own settings and sign-in: the pool key and gateway mode apply to agy-pool
# sessions only.
set -euo pipefail
config="$HOME/.config/codex-pool"
if [[ ! -r "$config/agy.env" ]]; then
  printf 'agy-pool: %%s is missing; run the pool setup again\n' "$config/agy.env" >&2
  exit 1
fi
set -a
. "$config/agy.env"
set +a
exec agy --settings "$config/agy-settings.json" "$@"
WRAPPER
chmod 755 "$tmp"
mv -f "$tmp" "$WRAPPER"
echo "✓ Installed $WRAPPER"

# An earlier setup may have pointed agy itself at the pool.
earlier=""
for profile in "$HOME/.zshrc" "$HOME/.bashrc"; do
    if [ -f "$profile" ] && grep -q '# >>> Antigravity Pool Configuration >>>' "$profile"; then
        earlier="$earlier $profile"
    fi
done
AGY_SETTINGS="$HOME/.gemini/antigravity-cli/settings.json"
if [ -f "$AGY_SETTINGS" ] && grep -Eq '"modelProvider"[[:space:]]*:[[:space:]]*"gemini"' "$AGY_SETTINGS"; then
    earlier="$earlier $AGY_SETTINGS"
fi

echo ""
echo "Setup complete! Run 'agy-pool' to use the pool; 'agy' keeps its own sign-in."
case ":$PATH:" in
    *":$BIN_DIR:"*) ;;
    *) echo "Add $BIN_DIR to your PATH to run agy-pool from any directory." ;;
esac
if [ -n "$earlier" ]; then
    echo ""
    echo "Plain agy still uses the pool: an earlier setup configured it in$earlier."
    echo "To give agy back its Google sign-in, remove the 'Antigravity Pool Configuration'"
    echo "block from those shell profiles and modelProvider from settings.json."
fi
if ! command -v agy >/dev/null 2>&1; then
    echo ""
    echo "Antigravity CLI is not installed. Install it with:"
    echo "  curl -fsSL https://antigravity.google/cli/install.sh | bash"
fi
`, publicURL, apiKey, antigravityGatewayHeader)
}
