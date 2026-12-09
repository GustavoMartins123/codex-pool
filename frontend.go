package main

import (
	"embed"
	"errors"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

//go:embed templates/cute_code_landing.html templates/og-image.png templates/og-image-transparent.webp templates/favicon.png
var friendContent embed.FS

//go:embed web/dist/index.html web/dist/assets/*
var signalRoomContent embed.FS

func (h *proxyHandler) serveFavicon(w http.ResponseWriter, r *http.Request) {
	data, err := friendContent.ReadFile("templates/favicon.png")
	if err != nil {
		http.Error(w, "favicon not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func (h *proxyHandler) servePassportSPA(w http.ResponseWriter, r *http.Request) {
	data, err := signalRoomContent.ReadFile("web/dist/index.html")
	if err != nil {
		http.Error(w, "internal error: signal room missing", http.StatusInternalServerError)
		return
	}
	noStore(w)
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self'; font-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (h *proxyHandler) serveSignalRoomAsset(w http.ResponseWriter, r *http.Request) {
	assetPath := strings.TrimPrefix(r.URL.Path, "/")
	data, err := signalRoomContent.ReadFile("web/dist/" + assetPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if contentType := mime.TypeByExtension(filepath.Ext(assetPath)); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(data)
}

func (h *proxyHandler) serveOGImage(w http.ResponseWriter, r *http.Request) {
	data, err := friendContent.ReadFile("templates/og-image.png")
	if err != nil {
		http.Error(w, "image not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(data)
}

func (h *proxyHandler) serveHeroImage(w http.ResponseWriter, r *http.Request) {
	data, err := friendContent.ReadFile("templates/og-image-transparent.webp")
	if err != nil {
		http.Error(w, "image not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(data)
}

var errInvalidPublicHost = errors.New("invalid request Host; configure PUBLIC_URL or send a valid Host header")

func (h *proxyHandler) getEffectivePublicURL(r *http.Request) (string, error) {
	return effectivePublicURL(h.passportConfig.publicURL, r)
}

// effectivePublicURL returns the configured public URL, or the origin of r
// when none is configured. An inferred host must be safe to put in a setup
// script.
func effectivePublicURL(configured string, r *http.Request) (string, error) {
	if configured != "" {
		return configured, nil
	}
	// Infer from request
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Host
	// The inferred URL is interpolated into setup scripts, and Go accepts
	// shell metacharacters such as $, ( and ' in Host headers.
	if !inferredHostPattern.MatchString(host) {
		return "", errInvalidPublicHost
	}
	origin := scheme + "://" + host
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Hostname() == "" || strings.HasPrefix(host, "[") && net.ParseIP(parsed.Hostname()) == nil {
		return "", errInvalidPublicHost
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return "", errInvalidPublicHost
		}
	}
	return origin, nil
}

var inferredHostPattern = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9.-]+)(:[0-9]{1,5})?$`)

func wantsPowerShell(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("shell"))) {
	case "powershell", "pwsh", "ps", "ps1":
		return true
	default:
		return false
	}
}

// maxSetupTokenLength bounds path tokens well above the 32-character
// base64url config download nonces minted by mintConfigDownloadNonce.
const maxSetupTokenLength = 128

// validSetupToken reports whether a path token has the shape of a config
// download nonce. Setup scripts interpolate the token into shell and
// PowerShell source, so anything outside the base64url alphabet is rejected
// before a script is rendered.
func validSetupToken(token string) bool {
	if token == "" || len(token) > maxSetupTokenLength {
		return false
	}
	for _, c := range token {
		if c != '-' && c != '_' && !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}
