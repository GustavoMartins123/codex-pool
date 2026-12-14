package admission

import "errors"

// ErrShadowPrincipalMismatch is returned when an internal shadow request is
// attached to a different principal than the live request.
var ErrShadowPrincipalMismatch = errors.New("traffic shadow principal mismatch")

// EarlyResponse identifies a response served before a provider request is
// built. The HTTP caller owns the response body and status.
type EarlyResponse uint8

const (
	EarlyResponseNone EarlyResponse = iota
	EarlyResponseContext
	EarlyResponsePoolModels
	EarlyResponseOpenAIModels
	EarlyResponseGeminiModels
)

// Request contains the transport-independent facts needed to choose the
// admission stages. Path is expected to be normalized by the HTTP edge.
type Request struct {
	Method           string
	Path             string
	WebSocketUpgrade bool
	ContextPath      bool
	UserID           string
	ShadowPrincipal  string
	InternalShadow   bool
}

// Decision describes which admission stages the caller should run. The
// admission side effects remain with the consumer, which owns the queue,
// policy store, audit sink, request context and HTTP response.
type Decision struct {
	Queue          bool
	ReadOnlyPolicy bool
	EarlyResponse  EarlyResponse
}

// Decide applies the ordering rules at the admission boundary. A shadow
// principal mismatch fails before any queue or policy state can be acquired.
func Decide(req Request) (Decision, error) {
	if req.InternalShadow && req.ShadowPrincipal != req.UserID {
		return Decision{}, ErrShadowPrincipalMismatch
	}

	decision := Decision{
		Queue:          req.Method != "GET" && !req.WebSocketUpgrade,
		ReadOnlyPolicy: req.InternalShadow,
	}
	if req.ContextPath {
		decision.EarlyResponse = EarlyResponseContext
		return decision, nil
	}
	if req.Method != "GET" {
		return decision, nil
	}
	switch req.Path {
	case "/api/pool/models":
		decision.EarlyResponse = EarlyResponsePoolModels
	case "/v1/models":
		decision.EarlyResponse = EarlyResponseOpenAIModels
	case "/v1beta/models":
		decision.EarlyResponse = EarlyResponseGeminiModels
	}
	return decision, nil
}
