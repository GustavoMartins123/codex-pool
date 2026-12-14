package main

import (
	"strings"

	"codex-pool-proxy/internal/requestjson"
	"codex-pool-proxy/internal/routing"
)

type providerModelRoute = routing.ModelRoute

const resolvedProviderRouteKey = "\x00resolved-provider"

func configuredModelRoutes() (buffered, streamed []providerModelRoute) {
	qwen := providerModelRoute{
		Provider: string(AccountTypeQwen), Match: isQwenModel, Canonical: strings.TrimSpace,
		Rewrite: requestjson.RewriteModel, Discover: true,
	}
	claude := providerModelRoute{
		Provider: string(AccountTypeClaude), Match: isClaudeModel,
		Canonical: claudeCanonicalModel, Rewrite: requestjson.RewriteModel,
	}
	kimi := providerModelRoute{Provider: string(AccountTypeKimi), Match: isKimiModel}
	minimax := providerModelRoute{
		Provider: string(AccountTypeMinimax), Match: isMinimaxModel,
		Canonical: minimaxCanonicalModel, Rewrite: requestjson.RewriteModel,
	}
	zai := providerModelRoute{
		Provider: string(AccountTypeZAI), Match: isZAIModel,
		Canonical: zaiCanonicalModel, Rewrite: requestjson.RewriteModel,
	}
	xiaomi := providerModelRoute{
		Provider: string(AccountTypeXiaomi), Match: isXiaomiModel,
		Canonical: xiaomiCanonicalModel, Rewrite: requestjson.RewriteModel,
	}
	grok := providerModelRoute{
		Provider: string(AccountTypeGrok), Match: isGrokModel,
		Canonical: grokCanonicalModel, Rewrite: rewriteAndSanitizeGrokRequestBody,
	}
	adverserial := providerModelRoute{
		Provider: string(AccountTypeAdverserial), Match: isAdverserialModel,
		Rewrite: rewriteAndClampAdverserialRequestBody,
	}
	opencodeGo := providerModelRoute{
		Provider: string(AccountTypeOpencodeGo), Match: isOpencodeGoModel,
		Rewrite: opencodeGoUpstreamBody,
	}
	opencodeGoStreamed := opencodeGo
	opencodeGoStreamed.Canonical = opencodeGoStreamCanonicalModel
	codex := providerModelRoute{Provider: string(AccountTypeCodex), Match: isOpenAIModel}

	buffered = []providerModelRoute{qwen, kimi, minimax, zai, xiaomi, adverserial, grok, opencodeGo, codex, claude}
	streamed = []providerModelRoute{qwen, claude, kimi, minimax, zai, xiaomi, grok, adverserial, opencodeGoStreamed}
	return buffered, streamed
}

func (r *ProviderRegistry) resolveBufferedModel(pool *poolState, model string, body []byte) (ProviderDriver, []byte) {
	var resolvedProvider ProviderDriver
	decision := routing.ResolveBufferedModel(model, body, r.bufferedModelRoutes,
		func(model string) (string, string, bool) {
			provider, canonical, ok := r.ResolveModel(model)
			if !ok {
				return "", "", false
			}
			resolvedProvider = provider
			return resolvedProviderRouteKey, canonical, true
		},
		requestjson.RewriteModel,
		func(provider, model string) (string, bool) {
			if pool == nil {
				return "", false
			}
			return pool.discoveredCanonicalModel(AccountType(provider), model)
		})
	if !decision.Matched {
		return nil, nil
	}
	if decision.Provider == resolvedProviderRouteKey {
		return resolvedProvider, decision.Body
	}
	if decision.Provider == "" {
		return nil, nil
	}
	provider := r.ForType(AccountType(decision.Provider))
	if provider == nil {
		return nil, nil
	}
	return provider, decision.Body
}

func (r *ProviderRegistry) resolveStreamedModel(pool *poolState, model string) (ProviderDriver, string) {
	var resolvedProvider ProviderDriver
	decision := routing.ResolveStreamedModel(model, r.streamedModelRoutes,
		func(model string) (string, string, bool) {
			provider, canonical, ok := r.ResolveModel(model)
			if !ok {
				return "", "", false
			}
			resolvedProvider = provider
			return resolvedProviderRouteKey, canonical, true
		},
		func(provider, model string) (string, bool) {
			if pool == nil {
				return "", false
			}
			return pool.discoveredCanonicalModel(AccountType(provider), model)
		})
	if !decision.Matched {
		return nil, model
	}
	if decision.Provider == resolvedProviderRouteKey {
		return resolvedProvider, decision.CanonicalModel
	}
	if decision.Provider == "" {
		return nil, model
	}
	provider := r.ForType(AccountType(decision.Provider))
	if provider == nil {
		return nil, model
	}
	return provider, decision.CanonicalModel
}
