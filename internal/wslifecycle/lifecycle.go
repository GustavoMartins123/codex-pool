// Package wslifecycle tracks relayed WebSocket sessions: how a relay ended,
// which close frame to send, heartbeats, and draining sessions on shutdown.
package wslifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

type Termination struct {
	Side    string
	Code    websocket.StatusCode
	Outcome string
	Reason  string
	Err     error
}

func Classify(err error) Termination {
	term := Termination{Side: "relay", Code: websocket.StatusNormalClosure, Outcome: "normal", Err: err}
	if err == nil {
		term.Reason = "relay completed"
		return term
	}

	message := err.Error()
	term.Reason = message
	switch {
	case strings.HasPrefix(message, "upstream->client read:"), strings.HasPrefix(message, "client->upstream write:"), strings.HasPrefix(message, "upstream heartbeat:"):
		term.Side = "upstream"
	case strings.HasPrefix(message, "client->upstream read:"), strings.HasPrefix(message, "upstream->client write:"), strings.HasPrefix(message, "client heartbeat:"):
		term.Side = "client"
	}

	if code := websocket.CloseStatus(err); code != -1 {
		term.Code = code
	} else {
		term.Code = websocket.StatusAbnormalClosure
	}

	switch {
	case errors.Is(err, context.Canceled):
		term.Outcome = "canceled"
	case term.Code == websocket.StatusNormalClosure || term.Code == websocket.StatusGoingAway:
		term.Outcome = "normal"
	case term.Side == "client" && (strings.Contains(message, "EOF") || strings.Contains(message, "closed")):
		term.Outcome = "canceled"
	default:
		term.Outcome = "error"
	}
	return term
}

func (t Termination) AccountFailure() bool {
	return t.Outcome == "error" && t.Side != "client"
}

func (t Termination) WireCloseCode() websocket.StatusCode {
	switch t.Code {
	case websocket.StatusNormalClosure, websocket.StatusGoingAway,
		websocket.StatusProtocolError, websocket.StatusUnsupportedData,
		websocket.StatusPolicyViolation, websocket.StatusMessageTooBig,
		websocket.StatusMandatoryExtension, websocket.StatusInternalError,
		websocket.StatusServiceRestart, websocket.StatusTryAgainLater, websocket.StatusBadGateway:
		return t.Code
	default:
		if t.Outcome == "normal" || t.Outcome == "canceled" {
			return websocket.StatusGoingAway
		}
		return websocket.StatusInternalError
	}
}

func (t Termination) WireReason() string {
	reason := t.Reason
	if reason == "" {
		reason = t.Outcome
	}
	if len(reason) > 120 {
		reason = reason[:120]
	}
	return reason
}

type Closer interface {
	Close(websocket.StatusCode, string) error
}

// BeginClose gives the close frame a brief chance to reach the peer
// without making the handler wait for coder/websocket's full five-second close
// handshake. Returning immediately races request-context cancellation, which
// turns the intended close into a raw EOF at the client.
func BeginClose(conn Closer, code websocket.StatusCode, reason string) {
	done := make(chan struct{})
	go func() {
		_ = conn.Close(code, reason)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(50 * time.Millisecond):
	}
}

type Session struct {
	registry *Registry
	conn     Closer
	active   atomic.Bool
	started  atomic.Bool
	terminal atomic.Bool
	closing  atomic.Bool
}

func (s *Session) SetActive(active bool) {
	if s == nil {
		return
	}
	s.active.Store(active)
	if active {
		s.started.Store(true)
		s.terminal.Store(false)
	} else if s.started.Load() {
		s.terminal.Store(true)
	}
	if !active && s.registry.IsDraining() {
		s.requestRestart()
	}
}

func NormalizeCompleted(term Termination, session *Session) Termination {
	if session != nil && session.terminal.Load() && term.Side == "upstream" && term.Code == websocket.StatusAbnormalClosure {
		term.Code = websocket.StatusNormalClosure
		term.Outcome = "normal"
		term.Reason = "upstream closed after completed response"
	}
	return term
}

func (s *Session) requestRestart() {
	if s == nil || !s.closing.CompareAndSwap(false, true) {
		return
	}
	go BeginClose(s.conn, websocket.StatusServiceRestart, "server restarting")
}

type Registry struct {
	mu       sync.Mutex
	sessions map[*Session]struct{}
	draining bool
}

func NewRegistry() *Registry {
	return &Registry{sessions: make(map[*Session]struct{})}
}

func (r *Registry) Register(conn Closer) *Session {
	session := &Session{registry: r, conn: conn}
	r.mu.Lock()
	r.sessions[session] = struct{}{}
	draining := r.draining
	r.mu.Unlock()
	if draining {
		session.requestRestart()
	}
	return session
}

func (r *Registry) Unregister(session *Session) {
	if r == nil || session == nil {
		return
	}
	r.mu.Lock()
	delete(r.sessions, session)
	r.mu.Unlock()
}

func (r *Registry) IsDraining() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.draining
}

func (r *Registry) BeginDrain() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.draining = true
	sessions := make([]*Session, 0, len(r.sessions))
	for session := range r.sessions {
		sessions = append(sessions, session)
	}
	r.mu.Unlock()
	for _, session := range sessions {
		if !session.active.Load() {
			session.requestRestart()
		}
	}
}

func (r *Registry) ForceCloseAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	sessions := make([]*Session, 0, len(r.sessions))
	for session := range r.sessions {
		sessions = append(sessions, session)
	}
	r.mu.Unlock()
	for _, session := range sessions {
		session.requestRestart()
	}
}

func (r *Registry) Count() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}

func (r *Registry) Wait(ctx context.Context) bool {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if r.Count() == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

type Pinger interface {
	Ping(context.Context) error
}

func StartHeartbeat(ctx context.Context, dst Pinger, interval time.Duration, label string) (<-chan error, func()) {
	if interval <= 0 {
		return nil, func() {}
	}
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-timer.C:
				if err := dst.Ping(ctx); err != nil {
					select {
					case errCh <- fmt.Errorf("%s heartbeat: %w", label, err):
					default:
					}
					return
				}
				timer.Reset(interval)
			}
		}
	}()
	var once sync.Once
	return errCh, func() { once.Do(func() { close(done) }) }
}
