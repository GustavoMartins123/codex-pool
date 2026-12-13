package main

import (
	"net/http"
	"strings"
	"sync"

	"codex-pool-proxy/internal/transport"
)

type codexTransportKey struct {
	accountID string
	base      *http.Transport
	webSocket bool
}

// codexTransportPool caches one isolated *http.Transport clone per Codex
// account and base transport so different ChatGPT accounts never share a TLS
// session or HTTP/2 connection. Non-*http.Transport round-trippers (such as
// test mocks) pass through unchanged.
type codexTransportPool struct {
	mu         sync.Mutex
	transports map[codexTransportKey]*http.Transport
}

func (p *codexTransportPool) roundTripper(accountID string, base http.RoundTripper) http.RoundTripper {
	if p == nil || base == nil {
		return base
	}
	baseHTTP, ok := base.(*http.Transport)
	if !ok {
		return base
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return base
	}
	key := codexTransportKey{accountID: accountID, base: baseHTTP}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.transports == nil {
		p.transports = make(map[codexTransportKey]*http.Transport)
	}
	if tr, exists := p.transports[key]; exists {
		return tr
	}
	tr := transport.CloneCodexAccount(baseHTTP)
	p.transports[key] = tr
	return tr
}

func (p *codexTransportPool) webSocketClient(accountID string, base http.RoundTripper) *http.Client {
	if p == nil || base == nil {
		return nil
	}
	baseHTTP, ok := base.(*http.Transport)
	if !ok {
		return nil
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil
	}
	key := codexTransportKey{accountID: accountID, base: baseHTTP, webSocket: true}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.transports == nil {
		p.transports = make(map[codexTransportKey]*http.Transport)
	}
	tr, exists := p.transports[key]
	if !exists {
		tr = transport.CloneCodexAccountWebSocket(baseHTTP)
		p.transports[key] = tr
	}
	return &http.Client{Transport: tr}
}

func (h *proxyHandler) codexRoundTripper(account *Account) http.RoundTripper {
	if h == nil {
		return nil
	}
	base := h.codexTransport
	if base == nil {
		base = h.transport
	}
	if account == nil || account.Type != AccountTypeCodex {
		return base
	}
	return h.codexTransports.roundTripper(account.ID, base)
}

func (h *proxyHandler) codexWebSocketClient(account *Account) *http.Client {
	if h == nil {
		return nil
	}
	base := h.codexTransport
	if base == nil {
		base = h.transport
	}
	if account == nil || account.Type != AccountTypeCodex {
		return nil
	}
	return h.codexTransports.webSocketClient(account.ID, base)
}

func (h *proxyHandler) codexRefreshRoundTripper(account *Account, base http.RoundTripper) http.RoundTripper {
	if h == nil || account == nil || account.Type != AccountTypeCodex {
		return base
	}
	return h.codexTransports.roundTripper(account.ID, base)
}

// codexLoginTransport gives each Codex OAuth sign-in code exchange its own
// isolated direct-egress transport so new logins never reuse an existing
// account's TLS connection. The returned closer releases idle connections.
func (h *proxyHandler) codexLoginTransport() (http.RoundTripper, func()) {
	var base http.RoundTripper
	if h != nil {
		base = h.refreshTransport
		if base == nil {
			base = h.codexTransport
		}
		if base == nil {
			base = h.transport
		}
	}
	if baseHTTP, ok := base.(*http.Transport); ok {
		clone := transport.CloneCodexAccount(baseHTTP)
		return clone, clone.CloseIdleConnections
	}
	return base, func() {}
}

func (h *proxyHandler) transportForAccount(account *Account) http.RoundTripper {
	if h == nil {
		return nil
	}
	if account != nil && account.Type == AccountTypeCodex {
		return h.codexRoundTripper(account)
	}
	return h.transport
}
