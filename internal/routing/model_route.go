package routing

import (
	"strconv"
	"strings"
)

// ModelRoute describes one model family without referring to a provider
// implementation. Provider is an opaque key owned by the caller. The route
// callbacks are pure model/body transformations supplied by the caller.
type ModelRoute struct {
	Provider  string
	Match     func(string) bool
	Canonical func(string) string
	Rewrite   func([]byte, string) []byte
	Discover  bool
}

// ModelRouteDecision is the result of a model lookup. Matched distinguishes an
// intentional no-provider result from an unknown model, so callers can keep
// fail-closed behavior when a configured provider is unavailable.
type ModelRouteDecision struct {
	Provider       string
	CanonicalModel string
	Body           []byte
	Matched        bool
}

// ModelResolver resolves a configured model to an opaque provider key and its
// canonical upstream model ID.
type ModelResolver func(model string) (provider, canonical string, ok bool)

// ModelRewriter rewrites the request body for a canonical model. The caller
// owns the request codec, keeping this package independent of proxy details.
type ModelRewriter func([]byte, string) []byte

// ModelDiscovery resolves a discovered model for an opaque provider key.
type ModelDiscovery func(provider, model string) (canonical string, ok bool)

func (route ModelRoute) modelID(model string) string {
	if route.Canonical == nil {
		return model
	}
	return route.Canonical(model)
}

// ResolveBufferedModel applies the configured model resolver first, followed
// by the ordered family routes. The order and nil results are deliberate. A
// matched route without a rewrite function returns no body so the caller can
// preserve its existing unavailable-provider behavior.
func ResolveBufferedModel(model string, body []byte, routes []ModelRoute, resolve ModelResolver, rewrite ModelRewriter, discover ModelDiscovery) ModelRouteDecision {
	if resolve != nil {
		if provider, canonical, ok := resolve(model); ok {
			return ModelRouteDecision{
				Provider:       provider,
				CanonicalModel: canonical,
				Body:           rewriteBody(body, canonical, rewrite),
				Matched:        true,
			}
		}
	}
	for _, route := range routes {
		if route.Match == nil || !route.Match(model) {
			continue
		}
		if route.Rewrite == nil {
			return ModelRouteDecision{
				Provider:       route.Provider,
				CanonicalModel: route.modelID(model),
				Matched:        true,
			}
		}
		canonical := route.modelID(model)
		if route.Discover && discover != nil {
			if discovered, ok := discover(route.Provider, model); ok {
				canonical = discovered
			}
		}
		return ModelRouteDecision{
			Provider:       route.Provider,
			CanonicalModel: canonical,
			Body:           route.Rewrite(body, canonical),
			Matched:        true,
		}
	}
	return ModelRouteDecision{}
}

// ResolveStreamedModel applies the configured resolver first, then resolves a
// discovered model or an ordered family route. The body is intentionally not
// touched because streamed callers rewrite only the model token they peeked.
func ResolveStreamedModel(model string, routes []ModelRoute, resolve ModelResolver, discover ModelDiscovery) ModelRouteDecision {
	if resolve != nil {
		if provider, canonical, ok := resolve(model); ok {
			return ModelRouteDecision{
				Provider:       provider,
				CanonicalModel: canonical,
				Matched:        true,
			}
		}
	}
	for _, route := range routes {
		canonical := ""
		discovered := false
		if discover != nil {
			canonical, discovered = discover(route.Provider, model)
		}
		if !discovered && (route.Match == nil || !route.Match(model)) {
			continue
		}
		if !discovered {
			canonical = route.modelID(model)
		}
		return ModelRouteDecision{
			Provider:       route.Provider,
			CanonicalModel: canonical,
			Matched:        true,
		}
	}
	return ModelRouteDecision{CanonicalModel: model}
}

func rewriteBody(body []byte, model string, rewrite ModelRewriter) []byte {
	if rewrite == nil {
		return nil
	}
	return rewrite(body, model)
}

// ParseThinkingSuffix extracts a positive token budget or named effort from a
// model suffix. It is shared by model routing and body preparation.
func ParseThinkingSuffix(model string) (baseName string, budget int, hasSuffix bool) {
	idx := strings.LastIndex(model, "(")
	if idx < 0 || !strings.HasSuffix(model, ")") {
		return model, 0, false
	}
	budgetStr := model[idx+1 : len(model)-1]
	if n, err := strconv.Atoi(budgetStr); err == nil && n > 0 {
		return model[:idx], n, true
	}
	switch strings.ToLower(budgetStr) {
	case "max":
		return model[:idx], 65536, true
	case "high":
		return model[:idx], 32768, true
	case "medium":
		return model[:idx], 8192, true
	case "low":
		return model[:idx], 1024, true
	default:
		return model, 0, false
	}
}
