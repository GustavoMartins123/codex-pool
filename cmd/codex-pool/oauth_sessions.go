package main

import (
	"sync"
	"time"
)

// oauthSessionTTL bounds how long a started Claude or Codex login can be
// completed.
const oauthSessionTTL = 10 * time.Minute

// providerLogins holds the provider sign-ins that are in flight.
type providerLogins struct {
	claude              oauthSessionStore[*ClaudeOAuthSession]
	codex               oauthSessionStore[*CodexOAuthSession]
	zai                 zaiLoginSessions
	qwen                qwenLoginSessions
	antigravity         antigravityOAuthSessionStore
	antigravityLoopback antigravityLoopbackListeners
}

// oauthSession is a pending login keyed by its PKCE verifier.
type oauthSession interface {
	oauthActorID() string
	oauthCreatedAt() time.Time
}

func (s *ClaudeOAuthSession) oauthActorID() string      { return s.ActorID }
func (s *ClaudeOAuthSession) oauthCreatedAt() time.Time { return s.CreatedAt }
func (s *CodexOAuthSession) oauthActorID() string       { return s.ActorID }
func (s *CodexOAuthSession) oauthCreatedAt() time.Time  { return s.CreatedAt }

// oauthSessionStore holds the pending Claude or Codex logins of one server.
type oauthSessionStore[S oauthSession] struct {
	sync.RWMutex
	sessions map[string]S
}

func (s *oauthSessionStore[S]) put(verifier string, session S) {
	s.Lock()
	if s.sessions == nil {
		s.sessions = make(map[string]S)
	}
	s.sessions[verifier] = session
	s.Unlock()
}

// claim returns the session for verifier and removes it when actorID
// started it. Another actor sees the session but cannot consume it.
func (s *oauthSessionStore[S]) claim(verifier, actorID string) (S, bool) {
	s.Lock()
	session, ok := s.sessions[verifier]
	if ok && session.oauthActorID() == actorID {
		delete(s.sessions, verifier)
	}
	s.Unlock()
	return session, ok
}

func (s *oauthSessionStore[S]) remove(verifier string) {
	s.Lock()
	delete(s.sessions, verifier)
	s.Unlock()
}

// sweep drops sessions older than oauthSessionTTL.
func (s *oauthSessionStore[S]) sweep(now time.Time) {
	s.Lock()
	defer s.Unlock()
	for verifier, session := range s.sessions {
		if now.Sub(session.oauthCreatedAt()) > oauthSessionTTL {
			delete(s.sessions, verifier)
		}
	}
}
