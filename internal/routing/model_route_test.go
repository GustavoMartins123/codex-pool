package routing

import "testing"

func TestResolveBufferedModelPrefersConfiguredResolver(t *testing.T) {
	routes := []ModelRoute{{
		Provider: "family",
		Match:    func(string) bool { return true },
		Canonical: func(string) string {
			return "family-canonical"
		},
		Rewrite: func(body []byte, model string) []byte {
			return []byte(`{"model":"` + model + `"}`)
		},
	}}
	got := ResolveBufferedModel("configured", []byte(`{"model":"configured"}`), routes,
		func(string) (string, string, bool) { return "configured-provider", "configured-canonical", true },
		func(body []byte, model string) []byte { return []byte(`{"model":"` + model + `"}`) }, nil)
	if !got.Matched || got.Provider != "configured-provider" || got.CanonicalModel != "configured-canonical" {
		t.Fatalf("decision = %+v", got)
	}
	if string(got.Body) != `{"model":"configured-canonical"}` {
		t.Fatalf("body = %s", got.Body)
	}
}

func TestResolveBufferedModelUsesDiscoveredCanonical(t *testing.T) {
	routes := []ModelRoute{{
		Provider: "qwen",
		Match:    func(model string) bool { return model == "qwen-client" },
		Canonical: func(string) string {
			return "qwen-default"
		},
		Rewrite:  func(body []byte, model string) []byte { return []byte(model) },
		Discover: true,
	}}
	got := ResolveBufferedModel("qwen-client", []byte(`{"model":"qwen-client"}`), routes, nil,
		func(body []byte, model string) []byte { return []byte(model) },
		func(provider, model string) (string, bool) {
			if provider == "qwen" && model == "qwen-client" {
				return "qwen-discovered", true
			}
			return "", false
		})
	if !got.Matched || got.Provider != "qwen" || got.CanonicalModel != "qwen-discovered" || string(got.Body) != "qwen-discovered" {
		t.Fatalf("decision = %+v", got)
	}
}

func TestResolveBufferedModelPreservesNilRewriteAsMatched(t *testing.T) {
	routes := []ModelRoute{{Provider: "unconfigured", Match: func(model string) bool { return model == "model" }}}
	got := ResolveBufferedModel("model", []byte(`{"model":"model"}`), routes, nil, nil, nil)
	if !got.Matched || got.Provider != "unconfigured" || got.Body != nil {
		t.Fatalf("decision = %+v", got)
	}
	unknown := ResolveBufferedModel("unknown", nil, routes, nil, nil, nil)
	if unknown.Matched || unknown.Provider != "" || unknown.Body != nil {
		t.Fatalf("unknown decision = %+v", unknown)
	}
}

func TestResolveStreamedModelAllowsDiscoveredModelOutsideMatcher(t *testing.T) {
	routes := []ModelRoute{{
		Provider: "discovered",
		Match:    func(string) bool { return false },
		Canonical: func(string) string {
			return "route-canonical"
		},
	}}
	got := ResolveStreamedModel("live-model", routes, nil,
		func(provider, model string) (string, bool) {
			return provider + ":" + model, true
		})
	if !got.Matched || got.Provider != "discovered" || got.CanonicalModel != "discovered:live-model" {
		t.Fatalf("decision = %+v", got)
	}
}

func TestResolveStreamedModelUnknownIsUnmatched(t *testing.T) {
	got := ResolveStreamedModel("unknown", []ModelRoute{{Provider: "p", Match: func(string) bool { return false }}}, nil, nil)
	if got.Matched || got.Provider != "" || got.CanonicalModel != "unknown" {
		t.Fatalf("decision = %+v", got)
	}
}

func TestParseThinkingSuffix(t *testing.T) {
	for _, tc := range []struct {
		model  string
		base   string
		budget int
		ok     bool
	}{
		{model: "claude-sonnet-4-5(16384)", base: "claude-sonnet-4-5", budget: 16384, ok: true},
		{model: "gpt-5.3-codex(high)", base: "gpt-5.3-codex", budget: 32768, ok: true},
		{model: "gpt-5.3-codex(max)", base: "gpt-5.3-codex", budget: 65536, ok: true},
		{model: "model(0)", base: "model(0)", ok: false},
		{model: "model", base: "model", ok: false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			base, budget, ok := ParseThinkingSuffix(tc.model)
			if base != tc.base || budget != tc.budget || ok != tc.ok {
				t.Fatalf("ParseThinkingSuffix(%q) = (%q, %d, %v), want (%q, %d, %v)", tc.model, base, budget, ok, tc.base, tc.budget, tc.ok)
			}
		})
	}
}
