package main

import (
	"fmt"
	"net/http"
	"strings"
)

func (h *proxyHandler) serveClaudeSetupScript(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	token := strings.TrimPrefix(r.URL.Path, "/setup/claude/")
	if !validSetupToken(token) {
		http.Error(w, "invalid token", http.StatusBadRequest)
		return
	}
	publicURL, err := h.getEffectivePublicURL(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate token and get user
	if h.passport == nil {
		http.Error(w, "passport not configured", http.StatusServiceUnavailable)
		return
	}
	// The Claude script embeds the credentials itself, so this is the single
	// redemption of the nonce.
	user := passportClientAsPoolUser(h, h.passport.redeemConfigDownloadNonce(token))
	if user == nil {
		http.Error(w, "invalid token", http.StatusNotFound)
		return
	}

	// Generate Claude API key (JWT)
	secret := h.passportConfig.jwtSecret
	if secret == "" {
		http.Error(w, "JWT secret not configured", http.StatusServiceUnavailable)
		return
	}
	claudeAuth, err := generateClaudeAuth(secret, user)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if wantsPowerShell(r) {
		script := fmt.Sprintf(`#requires -Version 5.1
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$BaseUrl = '%s'
$OAuthToken = '%s'

# PS 5.1 writes UTF-8 with BOM which breaks JSON parsers. Write without BOM.
function Set-Utf8NoBom {
  param([string]$Path, [string]$Value)
  $utf8 = New-Object System.Text.UTF8Encoding($false)
  [System.IO.File]::WriteAllText($Path, $Value, $utf8)
}

function Read-JsonObject {
  param([string]$Path)
  if (-not (Test-Path $Path)) { return (New-Object PSObject) }
  try {
    $raw = Get-Content -Path $Path -Raw
    if ([string]::IsNullOrWhiteSpace($raw)) { return (New-Object PSObject) }
    $obj = $raw | ConvertFrom-Json
    if ($null -eq $obj) { return (New-Object PSObject) }
    return $obj
  } catch {
    $backup = $Path + '.bak'
    Copy-Item -Path $Path -Destination $backup -Force -ErrorAction SilentlyContinue
    Write-Host ("Warning: could not parse " + $Path + "; backed it up to " + $backup + " and recreated it.")
    return (New-Object PSObject)
  }
}

function Has-Property {
  param($Obj, [string]$Name)
  if ($null -eq $Obj) { return $false }
  if ($Obj -is [System.Collections.IDictionary]) { return $Obj.Contains($Name) }
  $prop = $null
  try { $prop = $Obj.PSObject.Properties[$Name] } catch { return $false }
  return ($null -ne $prop)
}

function Get-Property {
  param($Obj, [string]$Name)
  if (-not (Has-Property $Obj $Name)) { return $null }
  if ($Obj -is [System.Collections.IDictionary]) { return $Obj[$Name] }
  return $Obj.PSObject.Properties[$Name].Value
}

function Remove-ObjectProperty {
  param([object]$Object, [string]$Name)
  if ($null -eq $Object) { return }
  if ($Object -is [System.Collections.IDictionary]) {
    if ($Object.Contains($Name)) { $Object.Remove($Name) | Out-Null }
    return
  }
  try {
    if ($Object.PSObject.Properties[$Name]) {
      $Object.PSObject.Properties.Remove($Name)
    }
  } catch {}
}

Write-Host 'Configuring Claude Code for pool access...'
Write-Host ''

$conflictingEnvVars = @(
  'ANTHROPIC_AUTH_TOKEN',
  'ANTHROPIC_API_KEY',
  'CLAUDE_CODE_USE_BEDROCK',
  'CLAUDE_CODE_USE_VERTEX',
  'CLAUDE_CODE_USE_FOUNDRY',
  'CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST',
  'ANTHROPIC_UNIX_SOCKET',
  'CLAUDE_CODE_SIMPLE'
)

# Claude Code disables Claude.ai OAuth mode when these auth/provider vars are present.
foreach ($name in $conflictingEnvVars) {
  Remove-Item -Path ("Env:" + $name) -ErrorAction SilentlyContinue
  [Environment]::SetEnvironmentVariable($name, $null, 'User')
}

# Set env vars for this process and the user's default Windows environment.
$env:ANTHROPIC_BASE_URL = $BaseUrl
$env:CLAUDE_CODE_OAUTH_TOKEN = $OAuthToken
[Environment]::SetEnvironmentVariable('ANTHROPIC_BASE_URL', $BaseUrl, 'User')
[Environment]::SetEnvironmentVariable('CLAUDE_CODE_OAUTH_TOKEN', $OAuthToken, 'User')

# Persist env vars for future PowerShell sessions.
$profilePath = $PROFILE.CurrentUserAllHosts
New-Item -ItemType Directory -Force -Path (Split-Path $profilePath) | Out-Null
if (-not (Test-Path $profilePath)) { New-Item -ItemType File -Force -Path $profilePath | Out-Null }

$start = '# >>> Claude Code Pool Configuration >>>'
$end = '# <<< Claude Code Pool Configuration <<<'
$nl = [Environment]::NewLine
$blockLines = @(
  $start,
  'Remove-Item Env:\ANTHROPIC_AUTH_TOKEN -ErrorAction SilentlyContinue',
  'Remove-Item Env:\ANTHROPIC_API_KEY -ErrorAction SilentlyContinue',
  'Remove-Item Env:\CLAUDE_CODE_USE_BEDROCK -ErrorAction SilentlyContinue',
  'Remove-Item Env:\CLAUDE_CODE_USE_VERTEX -ErrorAction SilentlyContinue',
  'Remove-Item Env:\CLAUDE_CODE_USE_FOUNDRY -ErrorAction SilentlyContinue',
  'Remove-Item Env:\CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST -ErrorAction SilentlyContinue',
  'Remove-Item Env:\ANTHROPIC_UNIX_SOCKET -ErrorAction SilentlyContinue',
  'Remove-Item Env:\CLAUDE_CODE_SIMPLE -ErrorAction SilentlyContinue',
  ('$env:ANTHROPIC_BASE_URL = "' + $BaseUrl + '"'),
  ('$env:CLAUDE_CODE_OAUTH_TOKEN = "' + $OAuthToken + '"'),
  $end
)
$block = $blockLines -join $nl

$existing = ''
try { $existing = Get-Content -Path $profilePath -Raw } catch {}
if ($null -eq $existing) { $existing = '' }

$pattern = [regex]::Escape($start) + '.*?' + [regex]::Escape($end)
if ([regex]::IsMatch($existing, $pattern, [Text.RegularExpressions.RegexOptions]::Singleline)) {
  $updated = [regex]::Replace($existing, $pattern, $block, [Text.RegularExpressions.RegexOptions]::Singleline)
} else {
  $sep = ''; if ($existing -and -not ($existing.EndsWith($nl))) { $sep = $nl }
  $updated = $existing + $sep + $nl + $block + $nl
}

Set-Utf8NoBom -Path $profilePath -Value $updated
Write-Host ("Added Claude Code pool config to " + $profilePath)

# Claude Code reads user settings from CLAUDE_CONFIG_DIR when set, otherwise ~/.claude.
$claudeDir = $env:CLAUDE_CONFIG_DIR
if ([string]::IsNullOrWhiteSpace($claudeDir)) { $claudeDir = Join-Path $HOME '.claude' }
New-Item -ItemType Directory -Force -Path $claudeDir | Out-Null

# Update settings.json with pool env and remove auth/provider settings that override OAuth.
$settingsFile = Join-Path $claudeDir 'settings.json'
$settings = Read-JsonObject -Path $settingsFile
Remove-ObjectProperty -Object $settings -Name 'apiKeyHelper'
$envObj = Get-Property $settings 'env'
if ($null -eq $envObj) { $envObj = New-Object PSObject }
foreach ($name in $conflictingEnvVars) { Remove-ObjectProperty -Object $envObj -Name $name }
$envObj | Add-Member -MemberType NoteProperty -Name ANTHROPIC_BASE_URL -Value $BaseUrl -Force
$envObj | Add-Member -MemberType NoteProperty -Name CLAUDE_CODE_OAUTH_TOKEN -Value $OAuthToken -Force
$settings | Add-Member -MemberType NoteProperty -Name env -Value $envObj -Force
Set-Utf8NoBom -Path $settingsFile -Value ($settings | ConvertTo-Json -Depth 10)
Write-Host ("Updated " + $settingsFile)

# Update ~/.claude.json (skip onboarding)
$claudeJsonFile = Join-Path $HOME '.claude.json'
$claudeJson = Read-JsonObject -Path $claudeJsonFile
$claudeJson | Add-Member -MemberType NoteProperty -Name hasCompletedOnboarding -Value $true -Force
Set-Utf8NoBom -Path $claudeJsonFile -Value ($claudeJson | ConvertTo-Json -Depth 10)
Write-Host ("Updated " + $claudeJsonFile)

Write-Host ''
Write-Host 'Setup complete!'
Write-Host ''
Write-Host ("Claude Code will now use the pool proxy at: " + $BaseUrl)
Write-Host ''
Write-Host 'Start a new terminal, or run: . $PROFILE'
`, publicURL, claudeAuth.AccessToken)

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(script))
		return
	}

	script := fmt.Sprintf(`#!/bin/bash
IS_SOURCED=0
if [ -n "$ZSH_VERSION" ]; then
    case $ZSH_EVAL_CONTEXT in *:file) IS_SOURCED=1 ;; esac
elif [ -n "$BASH_VERSION" ]; then
    if [ "${BASH_SOURCE[0]}" != "$0" ]; then IS_SOURCED=1; fi
fi
ERREXIT_WAS_SET=0
case $- in *e*) ERREXIT_WAS_SET=1 ;; esac
set -e
BASE_URL="%s"
OAUTH_TOKEN="%s"

echo "Configuring Claude Code for pool access..."
echo ""

CONFLICTING_ENV_VARS=(
    ANTHROPIC_AUTH_TOKEN
    ANTHROPIC_API_KEY
    CLAUDE_CODE_USE_BEDROCK
    CLAUDE_CODE_USE_VERTEX
    CLAUDE_CODE_USE_FOUNDRY
    CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST
    ANTHROPIC_UNIX_SOCKET
    CLAUDE_CODE_SIMPLE
)

# Claude Code disables Claude.ai OAuth mode when these auth/provider vars are present.
for name in "${CONFLICTING_ENV_VARS[@]}"; do
    unset "$name"
done

# Set env vars in the current shell if this script is sourced
export ANTHROPIC_BASE_URL="$BASE_URL"
export CLAUDE_CODE_OAUTH_TOKEN="$OAUTH_TOKEN"

# Add env vars to shell profile (Claude Code reads tokens from process.env)
add_to_profile() {
    for profile in "$HOME/.zshrc" "$HOME/.bashrc" "$HOME/.bash_profile" "$HOME/.profile"; do
        if [ -f "$profile" ]; then
            tmp="$profile.tmp"
            cp "$profile" "$tmp"
            for name in ANTHROPIC_BASE_URL CLAUDE_CODE_OAUTH_TOKEN "${CONFLICTING_ENV_VARS[@]}"; do
                grep -v -E "^[[:space:]]*(export[[:space:]]+)?${name}=" "$tmp" > "$tmp.next" || true
                mv "$tmp.next" "$tmp"
            done
            mv "$tmp" "$profile"

            # Add pool configuration
            cat >> "$profile" << 'ENVEOF'

# Claude Code Pool Configuration
unset ANTHROPIC_AUTH_TOKEN
unset ANTHROPIC_API_KEY
unset CLAUDE_CODE_USE_BEDROCK
unset CLAUDE_CODE_USE_VERTEX
unset CLAUDE_CODE_USE_FOUNDRY
unset CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST
unset ANTHROPIC_UNIX_SOCKET
unset CLAUDE_CODE_SIMPLE
export ANTHROPIC_BASE_URL="%s"
export CLAUDE_CODE_OAUTH_TOKEN="%s"
ENVEOF
            echo "✓ Added Claude Code pool config to $(basename $profile)"
            return
        fi
    done

    # Fallback: create .zshrc
    cat >> "$HOME/.zshrc" << 'ENVEOF'

# Claude Code Pool Configuration
unset ANTHROPIC_AUTH_TOKEN
unset ANTHROPIC_API_KEY
unset CLAUDE_CODE_USE_BEDROCK
unset CLAUDE_CODE_USE_VERTEX
unset CLAUDE_CODE_USE_FOUNDRY
unset CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST
unset ANTHROPIC_UNIX_SOCKET
unset CLAUDE_CODE_SIMPLE
export ANTHROPIC_BASE_URL="%s"
export CLAUDE_CODE_OAUTH_TOKEN="%s"
ENVEOF
    echo "✓ Created ~/.zshrc with Claude Code pool config"
}

CLAUDE_DIR="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
mkdir -p "$CLAUDE_DIR"
SETTINGS_FILE="$CLAUDE_DIR/settings.json"
CLAUDE_JSON="$HOME/.claude.json"

# Update settings.json with env vars
update_settings() {
    if command -v node &> /dev/null; then
        node << 'NODE_SCRIPT'
const fs = require('fs');
const path = require('path');
const dir = process.env.CLAUDE_CONFIG_DIR || path.join(process.env.HOME, '.claude');
const file = path.join(dir, 'settings.json');
const conflictingEnvVars = [
  'ANTHROPIC_AUTH_TOKEN',
  'ANTHROPIC_API_KEY',
  'CLAUDE_CODE_USE_BEDROCK',
  'CLAUDE_CODE_USE_VERTEX',
  'CLAUDE_CODE_USE_FOUNDRY',
  'CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST',
  'ANTHROPIC_UNIX_SOCKET',
  'CLAUDE_CODE_SIMPLE',
];
let settings = {};
try { settings = JSON.parse(fs.readFileSync(file, 'utf8')); } catch {}
delete settings.apiKeyHelper;
settings.env = settings.env || {};
for (const name of conflictingEnvVars) delete settings.env[name];
settings.env.ANTHROPIC_BASE_URL = '%s';
settings.env.CLAUDE_CODE_OAUTH_TOKEN = '%s';
fs.writeFileSync(file, JSON.stringify(settings, null, 2) + '\n');
console.log('✓ Updated settings.json (node)');
NODE_SCRIPT
    elif command -v python3 &> /dev/null; then
        python3 << 'PYTHON_SCRIPT'
import json, os
dir = os.environ.get('CLAUDE_CONFIG_DIR') or os.path.expanduser('~/.claude')
file = os.path.join(dir, 'settings.json')
conflicting_env_vars = [
    'ANTHROPIC_AUTH_TOKEN',
    'ANTHROPIC_API_KEY',
    'CLAUDE_CODE_USE_BEDROCK',
    'CLAUDE_CODE_USE_VERTEX',
    'CLAUDE_CODE_USE_FOUNDRY',
    'CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST',
    'ANTHROPIC_UNIX_SOCKET',
    'CLAUDE_CODE_SIMPLE',
]
try:
    with open(file) as f: settings = json.load(f)
except: settings = {}
settings.pop('apiKeyHelper', None)
settings.setdefault('env', {})
for name in conflicting_env_vars:
    settings['env'].pop(name, None)
settings['env']['ANTHROPIC_BASE_URL'] = '%s'
settings['env']['CLAUDE_CODE_OAUTH_TOKEN'] = '%s'
with open(file, 'w') as f: json.dump(settings, f, indent=2); f.write('\n')
print("✓ Updated settings.json (python)")
PYTHON_SCRIPT
    else
        [ -f "$SETTINGS_FILE" ] && cp "$SETTINGS_FILE" "$SETTINGS_FILE.bak"
        cat > "$SETTINGS_FILE" << 'EOF'
{
  "env": {
    "ANTHROPIC_BASE_URL": "%s",
    "CLAUDE_CODE_OAUTH_TOKEN": "%s"
  }
}
EOF
        echo "✓ Created settings.json (bash fallback)"
    fi
}

# Update ~/.claude.json with hasCompletedOnboarding
update_claude_json() {
    if command -v node &> /dev/null; then
        node << 'NODE_SCRIPT'
const fs = require('fs');
const path = require('path');
const file = path.join(process.env.HOME, '.claude.json');
let config = {};
try { config = JSON.parse(fs.readFileSync(file, 'utf8')); } catch {}
config.hasCompletedOnboarding = true;
fs.writeFileSync(file, JSON.stringify(config, null, 2) + '\n');
console.log('✓ Updated .claude.json (node)');
NODE_SCRIPT
    elif command -v python3 &> /dev/null; then
        python3 << 'PYTHON_SCRIPT'
import json, os
file = os.path.expanduser("~/.claude.json")
try:
    with open(file) as f: config = json.load(f)
except: config = {}
config['hasCompletedOnboarding'] = True
with open(file, 'w') as f: json.dump(config, f, indent=2); f.write('\n')
print("✓ Updated .claude.json (python)")
PYTHON_SCRIPT
    else
        [ -f "$CLAUDE_JSON" ] && cp "$CLAUDE_JSON" "$CLAUDE_JSON.bak"
        if [ -f "$CLAUDE_JSON" ]; then
            # Try to preserve existing content (basic append)
            tmp=$(mktemp)
            cat "$CLAUDE_JSON" | sed 's/}$/,"hasCompletedOnboarding":true}/' > "$tmp"
            mv "$tmp" "$CLAUDE_JSON"
        else
            echo '{"hasCompletedOnboarding":true}' > "$CLAUDE_JSON"
        fi
        echo "✓ Updated .claude.json (bash fallback)"
    fi
}

update_settings
update_claude_json
add_to_profile

echo ""
echo "Setup complete!"
echo ""
echo "Claude Code will now use the pool proxy at: $BASE_URL"
echo ""
echo "Run 'source ~/.zshrc' (or ~/.bashrc) or start a new terminal, then run 'claude'."
if [ "$IS_SOURCED" -eq 1 ] && [ "$ERREXIT_WAS_SET" -eq 0 ]; then
    set +e
fi
`, publicURL, claudeAuth.AccessToken,
		publicURL, claudeAuth.AccessToken,
		publicURL, claudeAuth.AccessToken,
		publicURL, claudeAuth.AccessToken, // node
		publicURL, claudeAuth.AccessToken, // python
		publicURL, claudeAuth.AccessToken) // bash fallback

	w.Header().Set("Content-Type", "text/x-shellscript")
	w.Write([]byte(script))
}
