package main

import (
	"fmt"
	"net/http"
	"strings"
)

func (h *proxyHandler) serveGeminiSetupScript(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	token := strings.TrimPrefix(r.URL.Path, "/setup/gemini/")
	if !validSetupToken(token) {
		http.Error(w, "invalid token", http.StatusBadRequest)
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
	// The Gemini script embeds the credentials itself, so this is the single
	// redemption of the nonce.
	user := passportClientAsPoolUser(h, h.passport.redeemConfigDownloadNonce(token))
	if user == nil {
		http.Error(w, "invalid token", http.StatusNotFound)
		return
	}

	// Generate pool OAuth credentials for this user
	secret := h.passportConfig.jwtSecret
	if secret == "" {
		http.Error(w, "JWT secret not configured", http.StatusServiceUnavailable)
		return
	}
	geminiAuth, err := generateGeminiAuth(secret, user)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Script sets env vars to bypass Google OAuth validation and route through proxy
	// Uses GOOGLE_GENAI_USE_GCA + GOOGLE_CLOUD_ACCESS_TOKEN to skip getTokenInfo() check
	if wantsPowerShell(r) {
		script := fmt.Sprintf(`#requires -Version 5.1
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$BaseUrl = '%s'
$PoolToken = '%s'

# PS 5.1 writes UTF-8 with BOM which breaks parsers. Write without BOM.
function Set-Utf8NoBom {
  param([string]$Path, [string]$Value)
  $utf8 = New-Object System.Text.UTF8Encoding($false)
  [System.IO.File]::WriteAllText($Path, $Value, $utf8)
}

Write-Host 'Configuring Gemini CLI for pool access...'
Write-Host ''

# Set env vars for the current session
$env:CODE_ASSIST_ENDPOINT = $BaseUrl
$env:GOOGLE_GENAI_USE_GCA = '1'
$env:GOOGLE_CLOUD_ACCESS_TOKEN = $PoolToken

# Persist env vars for future PowerShell sessions
$profilePath = $PROFILE.CurrentUserAllHosts
New-Item -ItemType Directory -Force -Path (Split-Path $profilePath) | Out-Null
if (-not (Test-Path $profilePath)) { New-Item -ItemType File -Force -Path $profilePath | Out-Null }

$start = '# >>> Gemini Pool Configuration >>>'
$end = '# <<< Gemini Pool Configuration <<<'
$nl = [Environment]::NewLine
$blockLines = @(
  $start,
  ('$env:CODE_ASSIST_ENDPOINT = "' + $BaseUrl + '"'),
  ('$env:GOOGLE_GENAI_USE_GCA = "1"'),
  ('$env:GOOGLE_CLOUD_ACCESS_TOKEN = "' + $PoolToken + '"'),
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
Write-Host ("Added Gemini pool config to " + $profilePath)

Write-Host ''
Write-Host 'Setup complete!'
Write-Host ''
Write-Host ("Gemini CLI will use the pool proxy at: " + $BaseUrl)
Write-Host 'No Google login required - validation is bypassed.'
Write-Host ''
Write-Host 'Start a new terminal, or run: . $PROFILE'
`, publicURL, geminiAuth.AccessToken)

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(script))
		return
	}

	script := fmt.Sprintf(`#!/bin/bash
set -e
BASE_URL="%s"
POOL_TOKEN="%s"

echo "Configuring Gemini CLI for pool access..."
echo ""

# Add env vars to shell profile
add_to_profile() {
    for profile in "$HOME/.zshrc" "$HOME/.bashrc"; do
        if [ -f "$profile" ]; then
            # Remove old Gemini-related env vars
            grep -v "GEMINI_API_KEY=" "$profile" 2>/dev/null | \
            grep -v "GOOGLE_GEMINI_BASE_URL=" 2>/dev/null | \
            grep -v "CODE_ASSIST_ENDPOINT=" 2>/dev/null | \
            grep -v "GOOGLE_GENAI_USE_GCA=" 2>/dev/null | \
            grep -v "GOOGLE_CLOUD_ACCESS_TOKEN=" 2>/dev/null > "$profile.tmp" || true
            mv "$profile.tmp" "$profile"

            # Add pool configuration
            cat >> "$profile" << 'ENVEOF'

# Gemini Pool Configuration
export CODE_ASSIST_ENDPOINT="%s"
export GOOGLE_GENAI_USE_GCA=1
export GOOGLE_CLOUD_ACCESS_TOKEN="%s"
ENVEOF
            echo "✓ Added Gemini pool config to $(basename $profile)"
            return
        fi
    done

    # Fallback: create .zshrc
    cat >> "$HOME/.zshrc" << 'ENVEOF'

# Gemini Pool Configuration
export CODE_ASSIST_ENDPOINT="%s"
export GOOGLE_GENAI_USE_GCA=1
export GOOGLE_CLOUD_ACCESS_TOKEN="%s"
ENVEOF
    echo "✓ Created ~/.zshrc with Gemini pool config"
}

add_to_profile

echo ""
echo "Setup complete!"
echo ""
echo "Gemini CLI will use the pool proxy at: $BASE_URL"
echo "No Google login required - validation is bypassed."
echo ""
echo "Run 'source ~/.zshrc' or start a new terminal, then run 'gemini'."
`, publicURL, geminiAuth.AccessToken,
		publicURL, geminiAuth.AccessToken,
		publicURL, geminiAuth.AccessToken)

	w.Header().Set("Content-Type", "text/x-shellscript")
	w.Write([]byte(script))
}
