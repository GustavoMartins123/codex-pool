package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"regexp"
	"strings"
)

func (h *proxyHandler) serveCuteCodeLanding(w http.ResponseWriter, r *http.Request) {
	data, err := friendContent.ReadFile("templates/cute_code_landing.html")
	if err != nil {
		http.Error(w, "internal error: template missing", http.StatusInternalServerError)
		return
	}
	tmpl, err := template.New("cute-code").Parse(string(data))
	if err != nil {
		http.Error(w, "internal error: template parse failed", http.StatusInternalServerError)
		return
	}
	publicURL, err := h.getEffectivePublicURL(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var page bytes.Buffer
	if err := tmpl.Execute(&page, map[string]string{"PublicURL": publicURL}); err != nil {
		http.Error(w, "internal error: template render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src "+inlineScriptHashes(page.Bytes())+"; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, must-revalidate")
	_, _ = w.Write(page.Bytes())
}

var inlineScriptPattern = regexp.MustCompile(`(?s)<script>(.*?)</script>`)

// inlineScriptHashes allows exactly the inline scripts of a rendered page.
// The landing embeds the public URL in its script, so the hash is computed
// per response instead of once.
func inlineScriptHashes(page []byte) string {
	sources := []string{}
	for _, match := range inlineScriptPattern.FindAllSubmatch(page, -1) {
		sum := sha256.Sum256(match[1])
		sources = append(sources, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
	}
	if len(sources) == 0 {
		return "'none'"
	}
	return strings.Join(sources, " ")
}

func (h *proxyHandler) generateCuteCodeSettingsForToken(token string, r *http.Request) ([]byte, error) {
	publicURL, err := h.getEffectivePublicURL(r)
	if err != nil {
		return nil, err
	}
	secret := h.passportConfig.jwtSecret
	if secret == "" {
		return nil, fmt.Errorf("JWT secret not configured")
	}
	if h.passport == nil {
		return nil, fmt.Errorf("passport not configured")
	}
	var user *PoolUser
	if client := h.passport.redeemConfigDownloadNonce(token); client != nil {
		user = passportClientAsPoolUser(h, client)
	}
	if user == nil {
		return nil, fmt.Errorf("invalid token")
	}
	claudeAuth, err := generateClaudeAuth(secret, user)
	if err != nil {
		return nil, err
	}
	return generateCuteCodeSettingsJSON(h.pool.antigravity, publicURL, claudeAuth.AccessToken)
}

func (h *proxyHandler) serveCuteCodeSettingsConfig(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	token := strings.TrimPrefix(r.URL.Path, "/config/cute-code/")
	if !validSetupToken(token) {
		http.Error(w, "invalid token", http.StatusBadRequest)
		return
	}
	settingsJSON, err := h.generateCuteCodeSettingsForToken(token, r)
	if err != nil {
		if errors.Is(err, errInvalidPublicHost) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(settingsJSON)
}

func (h *proxyHandler) serveCuteCodeSetupScript(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	token := strings.TrimPrefix(r.URL.Path, "/setup/cute-code/")
	if !validSetupToken(token) {
		http.Error(w, "invalid token", http.StatusBadRequest)
		return
	}
	if h.passport == nil {
		http.Error(w, "passport not configured", http.StatusServiceUnavailable)
		return
	}
	// Peek only: the nonce stays valid for the config fetch inside the script.
	if h.passport.peekConfigDownloadNonce(token) == nil {
		http.Error(w, "invalid token", http.StatusNotFound)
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

$ConfigUrl = '%s/config/cute-code/%s'

function Set-Utf8NoBom {
  param([string]$Path, [string]$Value)
  $utf8 = New-Object System.Text.UTF8Encoding($false)
  [System.IO.File]::WriteAllText($Path, $Value, $utf8)
}

Write-Host 'Installing cute-code...'
try {
  Invoke-Expression (Invoke-RestMethod 'https://git.irrigate.cc/pp/cute-code/raw/branch/main/install.ps1')
} catch {
  Write-Host "Warning: cute-code installer failed or was already installed: $_"
}

Write-Host 'Configuring cute-code for Codex Pool...'
$claudeDir = $env:CLAUDE_CONFIG_DIR
if ([string]::IsNullOrWhiteSpace($claudeDir)) { $claudeDir = Join-Path $HOME '.claude' }
New-Item -ItemType Directory -Force -Path $claudeDir | Out-Null
$settingsFile = Join-Path $claudeDir 'settings.json'

$incoming = Invoke-RestMethod -Uri $ConfigUrl
$settings = $null
try { $settings = Get-Content -Path $settingsFile -Raw | ConvertFrom-Json } catch {}
if ($null -eq $settings) { $settings = New-Object PSObject }

foreach ($prop in $incoming.PSObject.Properties) {
  $settings | Add-Member -MemberType NoteProperty -Name $prop.Name -Value $prop.Value -Force
}

Set-Utf8NoBom -Path $settingsFile -Value ($settings | ConvertTo-Json -Depth 20)
Write-Host "cute-code pool settings saved to $settingsFile"
Write-Host 'Run: cute-code --model gpt-6-astra'
`, publicURL, token)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(script))
		return
	}

	script := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
CONFIG_URL="%s/config/cute-code/%s"
CLAUDE_DIR="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
SETTINGS_FILE="$CLAUDE_DIR/settings.json"
TMP_FILE="$(mktemp)"

mkdir -p "$CLAUDE_DIR"

printf 'Installing cute-code...\n'
if command -v curl >/dev/null 2>&1; then
    curl -fsSL https://git.irrigate.cc/pp/cute-code/raw/branch/main/install.sh | bash || true
fi

curl -fsSL "$CONFIG_URL" -o "$TMP_FILE"

if command -v node >/dev/null 2>&1; then
    SETTINGS_FILE="$SETTINGS_FILE" TMP_FILE="$TMP_FILE" node << 'NODE_SCRIPT'
const fs = require('fs');
const settingsFile = process.env.SETTINGS_FILE;
const tmpFile = process.env.TMP_FILE;
let settings = {};
let incoming = {};
try { settings = JSON.parse(fs.readFileSync(settingsFile, 'utf8')); } catch {}
incoming = JSON.parse(fs.readFileSync(tmpFile, 'utf8'));
settings = { ...settings, ...incoming };
fs.writeFileSync(settingsFile, JSON.stringify(settings, null, 2) + '\n');
NODE_SCRIPT
elif command -v python3 >/dev/null 2>&1; then
    SETTINGS_FILE="$SETTINGS_FILE" TMP_FILE="$TMP_FILE" python3 << 'PYTHON_SCRIPT'
import json, os
settings_file = os.environ['SETTINGS_FILE']
tmp_file = os.environ['TMP_FILE']
try:
    with open(settings_file) as f: settings = json.load(f)
except Exception:
    settings = {}
with open(tmp_file) as f: incoming = json.load(f)
settings.update(incoming)
with open(settings_file, 'w') as f:
    json.dump(settings, f, indent=2)
    f.write('\n')
PYTHON_SCRIPT
else
    cp "$SETTINGS_FILE" "$SETTINGS_FILE.bak" 2>/dev/null || true
    cp "$TMP_FILE" "$SETTINGS_FILE"
fi

rm -f "$TMP_FILE"
printf 'cute-code pool settings saved to %%s\n' "$SETTINGS_FILE"
printf 'Run: cute-code --model gpt-6-astra\n'
`, publicURL, token)
	w.Header().Set("Content-Type", "text/x-shellscript")
	w.Write([]byte(script))
}
