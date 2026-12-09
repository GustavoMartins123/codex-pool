package main

import (
	"fmt"
	"net/http"
	"strings"
)

func (h *proxyHandler) serveCodexSetupScript(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	token := strings.TrimPrefix(r.URL.Path, "/setup/codex/")
	if !validSetupToken(token) {
		http.Error(w, "invalid token", http.StatusBadRequest)
		return
	}
	publicURL, err := h.getEffectivePublicURL(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if wantsPowerShell(r) {
		script := fmt.Sprintf(`#requires -Version 5.1
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$Token = '%s'
$BaseUrl = '%s'

$authDir = Join-Path $HOME '.codex'
$configFile = Join-Path $authDir 'config.toml'
$authFile = Join-Path $authDir 'auth.json'
$modelCatalog = Join-Path $authDir 'model_catalog.json'
$mcpScript = Join-Path $authDir 'model_sync.ps1'
$restoreScript = Join-Path $authDir 'restore-config.ps1'
$Stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$nl = [Environment]::NewLine

# PS 5.1 compat wrapper: ConvertFrom-Json -Depth was added in PS 6
function ConvertFrom-JsonCompat {
  param([Parameter(ValueFromPipeline)]$InputObject)
  process {
    if ($PSVersionTable.PSVersion.Major -ge 6) {
      $InputObject | ConvertFrom-Json -Depth 20
    } else {
      $InputObject | ConvertFrom-Json
    }
  }
}

# PS 5.1 writes UTF-8 with BOM which breaks JSON/TOML parsers. Write without BOM.
function Set-Utf8NoBom {
  param([string]$Path, [string]$Value)
  $utf8 = New-Object System.Text.UTF8Encoding($false)
  [System.IO.File]::WriteAllText($Path, $Value, $utf8)
}

# Safe property check that works with Set-StrictMode -Version Latest
function Has-Property {
  param($Obj, [string]$Name)
  if ($null -eq $Obj) { return $false }
  if ($Obj -is [System.Collections.IDictionary]) { return $Obj.ContainsKey($Name) }
  return [bool]($Obj.PSObject.Properties.Name -contains $Name)
}

Write-Host 'Initializing Codex Pool setup...'
New-Item -ItemType Directory -Path $authDir -Force | Out-Null

Write-Host '1. Fetching credentials...'
$authUrl = "$BaseUrl/config/codex/$Token"
if (Test-Path $authFile) {
  Copy-Item -LiteralPath $authFile -Destination "$authFile.bak.$Stamp" -Force | Out-Null
}
if ($PSVersionTable.PSEdition -eq 'Desktop') {
  $authContent = (Invoke-WebRequest -UseBasicParsing -Uri $authUrl).Content
} else {
  $authContent = (Invoke-WebRequest -Uri $authUrl).Content
}
Set-Utf8NoBom -Path $authFile -Value $authContent

Write-Host '2. Fetching model catalog...'
try {
  $raw = Get-Content -Path $authFile -Raw
  $auth = $raw | ConvertFrom-JsonCompat
  $accessToken = $null
  if ($auth -and (Has-Property $auth 'tokens') -and (Has-Property $auth.tokens 'access_token')) {
    $accessToken = [string]$auth.tokens.access_token
  } elseif ($auth -and (Has-Property $auth 'access_token')) {
    $accessToken = [string]$auth.access_token
  }
  if (-not [string]::IsNullOrWhiteSpace($accessToken)) {
    $modelsUrl = $BaseUrl.TrimEnd('/') + '/backend-api/codex/models?client_version=0.164.0'
    $headers = @{ Authorization = "Bearer $accessToken" }
    $tmp = [System.IO.Path]::GetTempFileName()
    try {
      if ($PSVersionTable.PSEdition -eq 'Desktop') {
        Invoke-WebRequest -UseBasicParsing -Uri $modelsUrl -Headers $headers -OutFile $tmp -TimeoutSec 10 | Out-Null
      } else {
        Invoke-WebRequest -Uri $modelsUrl -Headers $headers -OutFile $tmp -TimeoutSec 10 | Out-Null
      }
      Move-Item -Force -Path $tmp -Destination $modelCatalog
      Write-Host "Model catalog saved to $modelCatalog"
    } catch {
      if (Test-Path $tmp) { Remove-Item -Force $tmp -ErrorAction SilentlyContinue }
      Write-Host "Warning: Could not fetch model catalog (non-fatal): $_"
    }
  }
} catch {
  Write-Host "Warning: Could not parse auth for model catalog fetch (non-fatal): $_"
}

Write-Host '3. Installing model sync MCP sidecar...'
$mcpContent = @'
param(
  [string]$BaseUrl = ""
)

$ErrorActionPreference = 'Stop'

$authDir = Join-Path $HOME '.codex'
$authFile = Join-Path $authDir 'auth.json'
$modelCatalog = Join-Path $authDir 'model_catalog.json'

# PS 5.1 compat wrapper: ConvertFrom-Json -Depth was added in PS 6
function ConvertFrom-JsonCompat {
  param([Parameter(ValueFromPipeline)]$InputObject)
  process {
    if ($PSVersionTable.PSVersion.Major -ge 6) {
      $InputObject | ConvertFrom-Json -Depth 20
    } else {
      $InputObject | ConvertFrom-Json
    }
  }
}

function Refresh-ModelCatalog {
  param([string]$Url)
  if ([string]::IsNullOrWhiteSpace($Url)) { return }
  if (-not (Test-Path $authFile)) { return }

  try {
    $raw = Get-Content -Path $authFile -Raw
    $auth = $raw | ConvertFrom-JsonCompat
  } catch {
    return
  }

  $token = $null
  if ($auth -and $auth.tokens -and $auth.tokens.access_token) {
    $token = [string]$auth.tokens.access_token
  } elseif ($auth -and $auth.access_token) {
    $token = [string]$auth.access_token
  }
  if ([string]::IsNullOrWhiteSpace($token)) { return }

  $modelsUrl = $Url.TrimEnd('/') + '/backend-api/codex/models?client_version=0.164.0'
  $headers = @{ Authorization = "Bearer $token" }

  try {
    $tmp = [System.IO.Path]::GetTempFileName()
    if ($PSVersionTable.PSEdition -eq 'Desktop') {
      Invoke-WebRequest -UseBasicParsing -Uri $modelsUrl -Headers $headers -OutFile $tmp -TimeoutSec 5 | Out-Null
    } else {
      Invoke-WebRequest -Uri $modelsUrl -Headers $headers -OutFile $tmp -TimeoutSec 5 | Out-Null
    }
    Move-Item -Force -Path $tmp -Destination $modelCatalog
  } catch {
    if ($tmp -and (Test-Path $tmp)) { Remove-Item -Force -Path $tmp -ErrorAction SilentlyContinue }
  }
}

function Write-McpResponse {
  param(
    [string]$Payload,
    [string]$Transport = 'framed'
  )

  if ($Transport -eq 'jsonl') {
    [Console]::Out.WriteLine($Payload)
    [Console]::Out.Flush()
    return
  }

  $bytes = [System.Text.Encoding]::UTF8.GetBytes($Payload)
  $nl = [Environment]::NewLine
  [Console]::Out.Write("Content-Length: " + $bytes.Length + $nl + $nl + $Payload)
  [Console]::Out.Flush()
}

Refresh-ModelCatalog -Url $BaseUrl

# Keep pulling the live catalog every 15 minutes while Codex is running, so
# newly released upstream models show up in /model without a restart.
Start-Job -Name 'codex-pool-model-sync' -ArgumentList @($BaseUrl, ${function:Refresh-ModelCatalog}) -ScriptBlock {
  param($Url, $Fn)
  Set-Item -Path 'function:Refresh-ModelCatalog' -Value $Fn
  while ($true) {
    Start-Sleep -Seconds 900
    Refresh-ModelCatalog -Url $Url
  }
} | Out-Null

while ($true) {
  $transport = 'framed'
  $contentLength = 0
  $body = ''

  $firstLine = [Console]::In.ReadLine()
  if ($null -eq $firstLine) { exit 0 }

  if ($firstLine -match '^[ \t]*\{') {
    $transport = 'jsonl'
    $body = $firstLine
  } else {
    $line = $firstLine
    while ($true) {
      if ($line -eq '') { break }
      if ($line -match '^(?i)content-length:') {
        $lengthText = ($line -split ':', 2)[1].Trim()
        [int]::TryParse($lengthText, [ref]$contentLength) | Out-Null
      }
      $line = [Console]::In.ReadLine()
      if ($null -eq $line) { exit 0 }
    }
  }

  if ($transport -eq 'framed' -and $contentLength -le 0) { continue }
  if ($transport -eq 'framed') {
    $buffer = New-Object char[] $contentLength
    $readTotal = 0
    while ($readTotal -lt $contentLength) {
      $readNow = [Console]::In.Read($buffer, $readTotal, $contentLength - $readTotal)
      if ($readNow -le 0) { exit 0 }
      $readTotal += $readNow
    }
    $body = -join $buffer
  }

  try {
    $request = $body | ConvertFrom-JsonCompat
  } catch {
    continue
  }

  if (-not $request.PSObject.Properties.Name.Contains('id')) {
    continue
  }

  $method = ''
  if ($request.PSObject.Properties.Name.Contains('method')) {
    $method = [string]$request.method
  }

  $result = $null
  switch ($method) {
    'initialize' {
      $result = @{
        protocolVersion = '2024-11-05'
        capabilities = @{
          tools = @{ listChanged = $false }
          resources = @{ listChanged = $false }
          prompts = @{ listChanged = $false }
        }
        serverInfo = @{
          name = 'model_sync'
          version = '1.0.0'
        }
      }
    }
    'tools/list' { $result = @{ tools = @() } }
    'resources/list' { $result = @{ resources = @() } }
    'prompts/list' { $result = @{ prompts = @() } }
    'ping' { $result = @{} }
    default {
      $errorResponse = @{
        jsonrpc = '2.0'
        id = $request.id
        error = @{
          code = -32601
          message = 'Method not found'
        }
      } | ConvertTo-Json -Compress -Depth 20
      Write-McpResponse -Payload $errorResponse -Transport $transport
      continue
    }
  }

  $response = @{
    jsonrpc = '2.0'
    id = $request.id
    result = $result
  } | ConvertTo-Json -Compress -Depth 20
  Write-McpResponse -Payload $response -Transport $transport
}
'@
Set-Content -Path $mcpScript -Value $mcpContent -Encoding UTF8

$restoreContent = @'
param([string]$BackupId = '')
$authDir = Join-Path $HOME '.codex'
$configFile = Join-Path $authDir 'config.toml'
$authFile = Join-Path $authDir 'auth.json'
if (-not $BackupId) {
  Write-Host 'Available backups:'
  Get-ChildItem -Path $authDir -Filter 'config.toml.bak.*' -ErrorAction SilentlyContinue |
    ForEach-Object { $_.Name -replace '^config\.toml\.bak\.', '' }
  Write-Host 'Usage: restore-config.ps1 -BackupId <backup-id>'
  exit 0
}
$configBackup = Join-Path $authDir "config.toml.bak.$BackupId"
if (-not (Test-Path $configBackup)) {
  Write-Error "No backup found for id: $BackupId"
  exit 1
}
Copy-Item -LiteralPath $configBackup -Destination $configFile -Force
$authBackup = Join-Path $authDir "auth.json.bak.$BackupId"
if (Test-Path $authBackup) {
  Copy-Item -LiteralPath $authBackup -Destination $authFile -Force
}
Write-Host "Restored backup $BackupId"
'@
Set-Utf8NoBom -Path $restoreScript -Value $restoreContent

# Find PowerShell executable path robustly
$mcpCommand = $null
try { $mcpCommand = (Get-Process -Id $PID).Path } catch {}
if ([string]::IsNullOrWhiteSpace($mcpCommand)) {
  try { $mcpCommand = (Get-Command pwsh -ErrorAction SilentlyContinue).Source } catch {}
}
if ([string]::IsNullOrWhiteSpace($mcpCommand)) {
  try { $mcpCommand = (Get-Command powershell -ErrorAction SilentlyContinue).Source } catch {}
}
if ([string]::IsNullOrWhiteSpace($mcpCommand)) {
  $mcpCommand = 'powershell'
}

$modelCatalogToml = $modelCatalog -replace '\\', '\\\\'
$mcpScriptToml = $mcpScript -replace '\\', '\\\\'
$mcpCommandToml = $mcpCommand -replace '\\', '\\\\'

Write-Host '4. Updating configuration...'
if (Test-Path $configFile) {
  Copy-Item -LiteralPath $configFile -Destination "$configFile.bak.$Stamp" -Force | Out-Null
}
if (-not (Test-Path $configFile)) {
  New-Item -ItemType File -Path $configFile -Force | Out-Null
}

$existing = ''
try { $existing = Get-Content -Path $configFile -Raw } catch {}
if ($null -eq $existing) { $existing = '' }

# Only a root model selects the default; profile models remain independent.
$rootConfig = ($existing -split '(?m)^[ \t]*\[', 2)[0]
if ($rootConfig -notmatch '(?m)^[ \t]*model[ \t]*=') {
  $existing = 'model = "gpt-6-astra"' + $nl + $existing
  Set-Utf8NoBom -Path $configFile -Value $existing
}

if ($existing -notmatch 'codex-pool') {
  $new = @"
# Codex Pool Proxy Config
model_provider = "codex-pool"
chatgpt_base_url = "$BaseUrl/backend-api"
experimental_realtime_webrtc_call_base_url = "$BaseUrl/v1"
experimental_realtime_ws_base_url = "$BaseUrl/v1"
realtime.version = "v3"
realtime.transport = "webrtc"
model_catalog_json = "$modelCatalogToml"

$existing

[model_providers.codex-pool]
name = "OpenAI via codex-pool proxy"
base_url = "$BaseUrl"
wire_api = "responses"
requires_openai_auth = true
supports_websockets = true

[model_providers.codex-pool.features]
responses_websockets_v2 = true

[model_providers.codex-pool.capabilities]
remote_compaction = "v2"

[mcp_servers.model_sync]
command = "$mcpCommandToml"
args = ["-NoLogo", "-NoProfile", "-File", "$mcpScriptToml", "$BaseUrl"]
"@

  Set-Utf8NoBom -Path $configFile -Value $new
  Write-Host "Configuration updated in $configFile"
} else {
  # Existing codex-pool setup: refresh the pool-managed entries in place so
  # they point at the current base URL. Unrelated user configuration is
  # preserved; the prior file was backed up as config.toml.bak.$Stamp.
  $existing = $existing -replace '(?ms)^[ \t]*\[model_providers\.codex-pool(\.features|\.capabilities)?\].*?(?=^[ \t]*\[|\z)', ''
  $existing = $existing -replace '(?ms)^[ \t]*\[mcp_servers\.(model_sync|codex_pool_model_sync)\].*?(?=^[ \t]*\[|\z)', ''
  $existing = $existing -replace '(?m)^[ \t]*experimental_realtime_webrtc_call_base_url[ \t]*=.*', ('experimental_realtime_webrtc_call_base_url = "' + $BaseUrl + '/v1"')
  $existing = $existing -replace '(?m)^[ \t]*experimental_realtime_ws_base_url[ \t]*=.*', ('experimental_realtime_ws_base_url = "' + $BaseUrl + '/v1"')

  # Codex may rewrite config.toml and drop the root routing keys. Restore
  # them here so rerunning setup never leaves the pool provider unselected.
  $rootConfig = ($existing -split '(?m)^[ \t]*\[', 2)[0]
  $restConfig = $existing.Substring($rootConfig.Length)
  if ($rootConfig -match '(?m)^[ \t]*model_provider[ \t]*=') {
    $rootConfig = [regex]::Replace($rootConfig, '(?m)^[ \t]*model_provider[ \t]*=.*', 'model_provider = "codex-pool"', 1)
  } else {
    $rootConfig = 'model_provider = "codex-pool"' + $nl + $rootConfig
  }
  if ($rootConfig -match '(?m)^[ \t]*chatgpt_base_url[ \t]*=') {
    $rootConfig = [regex]::Replace($rootConfig, '(?m)^[ \t]*chatgpt_base_url[ \t]*=.*', ('chatgpt_base_url = "' + $BaseUrl + '/backend-api"'), 1)
  } else {
    $rootConfig = 'chatgpt_base_url = "' + $BaseUrl + '/backend-api"' + $nl + $rootConfig
  }
  $existing = $rootConfig + $restConfig

  if ($existing -notmatch '(?m)^[ \t]*model_catalog_json[ \t]*=') {
    $existing = 'model_catalog_json = "' + $modelCatalogToml + '"' + $nl + $existing
  }

  if ($existing -notmatch '(?m)^[ \t]*experimental_realtime_webrtc_call_base_url[ \t]*=') {
    $existing = 'experimental_realtime_webrtc_call_base_url = "' + $BaseUrl + '/v1"' + $nl + $existing
  }

  if ($existing -notmatch '(?m)^[ \t]*experimental_realtime_ws_base_url[ \t]*=') {
    $existing = 'experimental_realtime_ws_base_url = "' + $BaseUrl + '/v1"' + $nl + $existing
  }

  if ($existing -notmatch '(?m)^[ \t]*realtime\.version[ \t]*=' -and $existing -notmatch '(?m)^\[realtime\]') {
    $existing = 'realtime.version = "v3"' + $nl + 'realtime.transport = "webrtc"' + $nl + $existing
  }

  $existing = $existing.TrimEnd() +
    $nl + $nl +
    '[model_providers.codex-pool]' + $nl +
    'name = "OpenAI via codex-pool proxy"' + $nl +
    'base_url = "' + $BaseUrl + '"' + $nl +
    'wire_api = "responses"' + $nl +
    'requires_openai_auth = true' + $nl +
    'supports_websockets = true' + $nl +
    $nl +
    '[model_providers.codex-pool.features]' + $nl +
    'responses_websockets_v2 = true' + $nl +
    $nl +
    '[model_providers.codex-pool.capabilities]' + $nl +
    'remote_compaction = "v2"' + $nl +
    $nl +
    '[mcp_servers.model_sync]' + $nl +
    'command = "' + $mcpCommandToml + '"' + $nl +
    'args = ["-NoLogo", "-NoProfile", "-File", "' + $mcpScriptToml + '", "' + $BaseUrl + '"]' + $nl

  Set-Utf8NoBom -Path $configFile -Value $existing
  Write-Host "Configuration updated in $configFile"
}

if (Test-Path ("$configFile.bak.$Stamp")) {
  Write-Host "Previous configuration backed up as config.toml.bak.$Stamp (restore with: restore-config.ps1 -BackupId $Stamp)"
}

try {
  if (Get-Command codex -ErrorAction SilentlyContinue) {
    & codex features enable realtime_conversation | Out-Null
  }
} catch {}

Write-Host 'Setup complete! You are ready to use the pool.'
`, token, publicURL)

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(script))
		return
	}

	script := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
TOKEN="%s"
BASE_URL="%s"
AUTH_DIR="$HOME/.codex"
CONFIG_FILE="$AUTH_DIR/config.toml"
AUTH_FILE="$AUTH_DIR/auth.json"
MODEL_CATALOG="$AUTH_DIR/model_catalog.json"
MCP_SCRIPT="$AUTH_DIR/model_sync.sh"

echo "Initializing Codex Pool setup..."
mkdir -p "$AUTH_DIR"
STAMP=$(date +%%Y%%m%%d-%%H%%M%%S)

echo "1. Fetching credentials..."
# The link is one-time and expires. Install the download only when the pool
# returned a credential, so a rejected link never replaces a working
# auth.json with the pool's error body.
AUTH_TMP=$(mktemp "$AUTH_DIR/.auth.json.XXXXXX")
AUTH_STATUS=$(curl -sL --connect-timeout 10 --max-time 120 -o "$AUTH_TMP" -w '%%{http_code}' "$BASE_URL/config/codex/$TOKEN") || AUTH_STATUS="000"
if [ "$AUTH_STATUS" != "200" ] || ! grep -Eq '"access_token"[[:space:]]*:[[:space:]]*"[^"]+"' "$AUTH_TMP"; then
    sed -n 's/.*"error"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/codex-pool rejected this setup link: \1/p' "$AUTH_TMP" | head -n 1 >&2
    echo "codex-pool did not return a credential (HTTP $AUTH_STATUS). Nothing was changed." >&2
    echo "The link works once and expires after 10 minutes. Open Codex Pool > Set up a client, select this client, and run a newly generated link." >&2
    rm -f "$AUTH_TMP"
    exit 1
fi
if [ -f "$AUTH_FILE" ]; then
    cp "$AUTH_FILE" "$AUTH_FILE.bak.$STAMP"
    chmod 600 "$AUTH_FILE.bak.$STAMP" 2>/dev/null || true
fi
mv "$AUTH_TMP" "$AUTH_FILE"
chmod 600 "$AUTH_FILE"

echo "2. Fetching model catalog..."
ACCESS_TOKEN=$(sed -n 's/.*"access_token"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$AUTH_FILE" | head -n 1)
if [ -n "${ACCESS_TOKEN:-}" ]; then
    curl --connect-timeout 5 --max-time 10 -fsSL \
        -H "Authorization: Bearer $ACCESS_TOKEN" \
        "${BASE_URL%%/}/backend-api/codex/models?client_version=0.164.0" \
        -o "$MODEL_CATALOG" 2>/dev/null && chmod 600 "$MODEL_CATALOG" 2>/dev/null || true
fi

echo "3. Installing model sync MCP sidecar..."
cat <<'EOF' > "$MCP_SCRIPT"
#!/bin/bash
set -euo pipefail

BASE_URL="${1:-}"
AUTH_DIR="${HOME}/.codex"
AUTH_FILE="$AUTH_DIR/auth.json"
MODEL_CATALOG="$AUTH_DIR/model_catalog.json"
CLIENT_VERSION="0.164.0"

refresh_model_catalog() {
    if [ -z "$BASE_URL" ] || [ ! -f "$AUTH_FILE" ]; then
        return 0
    fi

    local token
    token=$(sed -n 's/.*"access_token"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$AUTH_FILE" | head -n 1)
    if [ -z "${token:-}" ]; then
        return 0
    fi

    local tmp_file
    tmp_file=$(mktemp "${MODEL_CATALOG}.tmp.XXXXXX")
    if curl --connect-timeout 2 --max-time 5 -fsSL -H "Authorization: Bearer $token" \
        "${BASE_URL%%/}/backend-api/codex/models?client_version=${CLIENT_VERSION}" \
        -o "$tmp_file"; then
        mv "$tmp_file" "$MODEL_CATALOG"
        chmod 600 "$MODEL_CATALOG" 2>/dev/null || true
    else
        rm -f "$tmp_file"
    fi
}

read_request() {
    local line content_length
    content_length=0

    if ! IFS= read -r line; then
        return 1
    fi
    line="${line%%$'\r'}"

    if [[ "$line" == \{* ]]; then
        MCP_TRANSPORT_MODE="jsonl"
        REQUEST_BODY="$line"
        return 0
    fi

    while true; do
        if [ -z "$line" ]; then
            break
        fi
        case "$line" in
            [Cc]ontent-[Ll]ength:*|[Cc]ONTENT-[Ll]ENGTH:*|CONTENT-LENGTH:*|content-length:*)
                content_length=$(printf '%%s' "${line#*:}" | tr -d '[:space:]')
                ;;
        esac
        if ! IFS= read -r line; then
            return 1
        fi
        line="${line%%$'\r'}"
    done

    if [ -z "$content_length" ] || ! [[ "$content_length" =~ ^[0-9]+$ ]] || [ "$content_length" -le 0 ]; then
        return 1
    fi

    MCP_TRANSPORT_MODE="framed"
    REQUEST_BODY=$(dd bs=1 count="$content_length" 2>/dev/null)
    return 0
}

write_response() {
    local payload="$1"
    if [ "${MCP_TRANSPORT_MODE:-framed}" = "jsonl" ]; then
        printf '%%s\n' "$payload"
        return
    fi

    local length
    length=$(printf '%%s' "$payload" | LC_ALL=C wc -c | tr -d '[:space:]')
    printf 'Content-Length: %%s\r\n\r\n%%s' "$length" "$payload"
}

handle_request() {
    local request="$1"
    local method id payload

    method=$(printf '%%s' "$request" | sed -n 's/.*"method"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
    id=$(printf '%%s' "$request" | sed -n 's/.*"id"[[:space:]]*:[[:space:]]*\([^,}]*\).*/\1/p' | head -n 1)
    if [ -z "${id:-}" ]; then
        return 0
    fi

    case "$method" in
        initialize)
            payload='{"jsonrpc":"2.0","id":'"$id"',"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{"listChanged":false},"resources":{"listChanged":false},"prompts":{"listChanged":false}},"serverInfo":{"name":"model_sync","version":"1.0.0"}}}'
            ;;
        tools/list)
            payload='{"jsonrpc":"2.0","id":'"$id"',"result":{"tools":[]}}'
            ;;
        resources/list)
            payload='{"jsonrpc":"2.0","id":'"$id"',"result":{"resources":[]}}'
            ;;
        prompts/list)
            payload='{"jsonrpc":"2.0","id":'"$id"',"result":{"prompts":[]}}'
            ;;
        ping)
            payload='{"jsonrpc":"2.0","id":'"$id"',"result":{}}'
            ;;
        *)
            payload='{"jsonrpc":"2.0","id":'"$id"',"error":{"code":-32601,"message":"Method not found"}}'
            ;;
    esac

    write_response "$payload"
}

# Refresh now and keep pulling the live catalog every 15 minutes while
# Codex is running, so newly released upstream models show up in /model.
(
    while true; do
        refresh_model_catalog >/dev/null 2>&1 || true
        sleep 900
    done
) >/dev/null 2>&1 &

while true; do
    REQUEST_BODY=""
    if ! read_request; then
        exit 0
    fi
    handle_request "$REQUEST_BODY"
done
EOF
chmod 700 "$MCP_SCRIPT"

cat <<'EOF' > "$AUTH_DIR/restore-config.sh"
#!/bin/bash
# Restore a codex-pool configuration backup created by the setup script.
# Usage: restore-config.sh [backup-id]    (run without arguments to list backups)
set -euo pipefail
AUTH_DIR="${HOME}/.codex"
CONFIG_FILE="$AUTH_DIR/config.toml"
AUTH_FILE="$AUTH_DIR/auth.json"

if [ $# -eq 0 ]; then
    echo "Available backups:"
    ls -1 "$AUTH_DIR"/config.toml.bak.* 2>/dev/null | sed 's/.*\.bak\.//' || true
    echo "Usage: $0 <backup-id>"
    exit 0
fi

STAMP="$1"
CONFIG_BACKUP="$AUTH_DIR/config.toml.bak.$STAMP"
AUTH_BACKUP="$AUTH_DIR/auth.json.bak.$STAMP"
if [ ! -f "$CONFIG_BACKUP" ]; then
    echo "No backup found for id: $STAMP" >&2
    exit 1
fi
cp "$CONFIG_BACKUP" "$CONFIG_FILE"
if [ -f "$AUTH_BACKUP" ]; then
    cp "$AUTH_BACKUP" "$AUTH_FILE"
fi
chmod 600 "$CONFIG_FILE" "$AUTH_FILE" 2>/dev/null || true
echo "Restored backup $STAMP"
EOF
chmod 700 "$AUTH_DIR/restore-config.sh"

echo "4. Updating configuration..."
AUTH_DIR="${AUTH_DIR:-$HOME/.codex}"
AUTH_FILE="${AUTH_FILE:-$AUTH_DIR/auth.json}"
STAMP="${STAMP:-$(date +%%Y%%m%%d-%%H%%M%%S)}"
if [ -f "$CONFIG_FILE" ]; then
    cp "$CONFIG_FILE" "$CONFIG_FILE.bak.$STAMP"
    chmod 600 "$CONFIG_FILE.bak.$STAMP" 2>/dev/null || true
fi
if [ ! -f "$CONFIG_FILE" ]; then
    touch "$CONFIG_FILE"
fi

# Only a root model selects the default; profile models remain independent.
if ! awk '/^[[:space:]]*\[/ { exit } /^[[:space:]]*model[[:space:]]*=/ { found=1 } END { exit !found }' "$CONFIG_FILE"; then
    TEMP_FILE=$(mktemp)
    printf 'model = "gpt-6-astra"\n' > "$TEMP_FILE"
    cat "$CONFIG_FILE" >> "$TEMP_FILE"
    mv "$TEMP_FILE" "$CONFIG_FILE"
    chmod 600 "$CONFIG_FILE"
fi

# Check if config already exists to avoid duplication
if ! grep -q "codex-pool" "$CONFIG_FILE"; then
    # Create temp file with pool config at TOP, then append existing config
    TEMP_FILE=$(mktemp)
    cat <<EOF > "$TEMP_FILE"
# Codex Pool Proxy Config
model_provider = "codex-pool"
chatgpt_base_url = "$BASE_URL/backend-api"
experimental_realtime_webrtc_call_base_url = "$BASE_URL/v1"
experimental_realtime_ws_base_url = "$BASE_URL/v1"
realtime.version = "v3"
realtime.transport = "webrtc"
model_catalog_json = "$MODEL_CATALOG"

EOF
    # Append existing config
    cat "$CONFIG_FILE" >> "$TEMP_FILE"

    # Add model_providers section at the end (sections go after top-level keys)
    cat <<EOF >> "$TEMP_FILE"

[model_providers.codex-pool]
name = "OpenAI via codex-pool proxy"
base_url = "$BASE_URL"
wire_api = "responses"
requires_openai_auth = true
supports_websockets = true

[model_providers.codex-pool.features]
responses_websockets_v2 = true

[model_providers.codex-pool.capabilities]
remote_compaction = "v2"

[mcp_servers.model_sync]
command = "bash"
args = ["$MCP_SCRIPT", "$BASE_URL"]
EOF

    mv "$TEMP_FILE" "$CONFIG_FILE"
    chmod 600 "$CONFIG_FILE"
    echo "Configuration updated in $CONFIG_FILE"
else
    # Existing codex-pool setup: refresh the pool-managed entries in place so
    # they point at the current base URL. Unrelated user configuration is
    # preserved; the prior file was backed up as config.toml.bak.$STAMP.
    TEMP_FILE=$(mktemp)
    awk '
        /^[[:space:]]*\[model_providers\.codex-pool\.features\]/ { skip = 1; next }
        /^[[:space:]]*\[model_providers\.codex-pool\.capabilities\]/ { skip = 1; next }
        /^[[:space:]]*\[model_providers\.codex-pool\]/ { skip = 1; next }
        /^[[:space:]]*\[mcp_servers\.model_sync\]/ { skip = 1; next }
        /^[[:space:]]*\[mcp_servers\.codex_pool_model_sync\]/ { skip = 1; next }
        /^[[:space:]]*\[/ { skip = 0 }
        !skip { print }
    ' "$CONFIG_FILE" | sed \
        -e "s|^[[:space:]]*experimental_realtime_webrtc_call_base_url[[:space:]]*=.*|experimental_realtime_webrtc_call_base_url = \"$BASE_URL/v1\"|" \
        -e "s|^[[:space:]]*experimental_realtime_ws_base_url[[:space:]]*=.*|experimental_realtime_ws_base_url = \"$BASE_URL/v1\"|" \
        > "$TEMP_FILE"

    # Codex may rewrite config.toml and drop the root routing keys. Restore
    # them here so rerunning setup never leaves the pool provider unselected.
    TEMP_KEY=$(mktemp)
    awk -v base_url="$BASE_URL" '
        BEGIN { root = 1 }
        root && /^[[:space:]]*\[/ { root = 0 }
        root && /^[[:space:]]*model_provider[[:space:]]*=/ {
            print "model_provider = \"codex-pool\""
            next
        }
        root && /^[[:space:]]*chatgpt_base_url[[:space:]]*=/ {
            print "chatgpt_base_url = \"" base_url "/backend-api\""
            next
        }
        { print }
    ' "$TEMP_FILE" > "$TEMP_KEY"
    mv "$TEMP_KEY" "$TEMP_FILE"

    if ! awk '/^[[:space:]]*\[/ { exit } /^[[:space:]]*model_provider[[:space:]]*=/ { found = 1 } END { exit !found }' "$TEMP_FILE"; then
        TEMP_KEY=$(mktemp)
        printf 'model_provider = "codex-pool"\n' > "$TEMP_KEY"
        cat "$TEMP_FILE" >> "$TEMP_KEY"
        mv "$TEMP_KEY" "$TEMP_FILE"
    fi

    if ! awk '/^[[:space:]]*\[/ { exit } /^[[:space:]]*chatgpt_base_url[[:space:]]*=/ { found = 1 } END { exit !found }' "$TEMP_FILE"; then
        TEMP_KEY=$(mktemp)
        printf 'chatgpt_base_url = "%%s/backend-api"\n' "$BASE_URL" > "$TEMP_KEY"
        cat "$TEMP_FILE" >> "$TEMP_KEY"
        mv "$TEMP_KEY" "$TEMP_FILE"
    fi

    if ! grep -Eq '^[[:space:]]*model_catalog_json[[:space:]]*=' "$TEMP_FILE"; then
        TEMP_KEY=$(mktemp)
        echo "model_catalog_json = \"$MODEL_CATALOG\"" > "$TEMP_KEY"
        cat "$TEMP_FILE" >> "$TEMP_KEY"
        mv "$TEMP_KEY" "$TEMP_FILE"
    fi

    if ! grep -Eq '^[[:space:]]*experimental_realtime_webrtc_call_base_url[[:space:]]*=' "$TEMP_FILE"; then
        TEMP_KEY=$(mktemp)
        echo "experimental_realtime_webrtc_call_base_url = \"$BASE_URL/v1\"" > "$TEMP_KEY"
        cat "$TEMP_FILE" >> "$TEMP_KEY"
        mv "$TEMP_KEY" "$TEMP_FILE"
    fi

    if ! grep -Eq '^[[:space:]]*experimental_realtime_ws_base_url[[:space:]]*=' "$TEMP_FILE"; then
        TEMP_KEY=$(mktemp)
        echo "experimental_realtime_ws_base_url = \"$BASE_URL/v1\"" > "$TEMP_KEY"
        cat "$TEMP_FILE" >> "$TEMP_KEY"
        mv "$TEMP_KEY" "$TEMP_FILE"
    fi

    if ! grep -Eq '^[[:space:]]*realtime\.version[[:space:]]*=' "$TEMP_FILE" && ! grep -q '^\[realtime\]' "$TEMP_FILE"; then
        TEMP_KEY=$(mktemp)
        echo 'realtime.version = "v3"' > "$TEMP_KEY"
        echo 'realtime.transport = "webrtc"' >> "$TEMP_KEY"
        cat "$TEMP_FILE" >> "$TEMP_KEY"
        mv "$TEMP_KEY" "$TEMP_FILE"
    fi

    cat <<EOF >> "$TEMP_FILE"

[model_providers.codex-pool]
name = "OpenAI via codex-pool proxy"
base_url = "$BASE_URL"
wire_api = "responses"
requires_openai_auth = true
supports_websockets = true

[model_providers.codex-pool.features]
responses_websockets_v2 = true

[model_providers.codex-pool.capabilities]
remote_compaction = "v2"

[mcp_servers.model_sync]
command = "bash"
args = ["$MCP_SCRIPT", "$BASE_URL"]
EOF

    mv "$TEMP_FILE" "$CONFIG_FILE"
    chmod 600 "$CONFIG_FILE"
    echo "Configuration updated in $CONFIG_FILE"
fi

if [ -f "$CONFIG_FILE.bak.$STAMP" ]; then
    echo "Previous configuration backed up as config.toml.bak.$STAMP (restore with: bash \"$AUTH_DIR/restore-config.sh\" $STAMP)"
fi

if command -v codex >/dev/null 2>&1; then
    codex features enable realtime_conversation >/dev/null 2>&1 || true
fi

echo "Setup complete! You are ready to use the pool."
`, token, publicURL)

	w.Header().Set("Content-Type", "text/x-shellscript")
	w.Write([]byte(script))
}
