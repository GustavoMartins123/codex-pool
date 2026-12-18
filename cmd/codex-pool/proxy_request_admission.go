package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"codex-pool-proxy/internal/admission"
	"codex-pool-proxy/internal/clientip"
	"codex-pool-proxy/internal/httpwire"
)

// admitProxyRequest takes what a request holds while it is proxied: its
// place in the fair queue, the account grant state and the client policy
// admission. The model catalogs and native context operations are answered
// here, with the queue slot held, before any policy admission. It reports
// false when it has answered the request, after returning what it took.
// Otherwise the caller defers release, which returns the policy admission,
// then the grant state, then the queue slot.
func (h *proxyHandler) admitProxyRequest(w http.ResponseWriter, r *http.Request, caller proxyCaller, shadow trafficShadowIdentity, internalShadow bool) (_ *http.Request, _ *policyAdmission, _ func(), ok bool) {
	var releases []func()
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	defer func() {
		if !ok {
			release()
		}
	}()
	userID, principalID, clientID := caller.userID, caller.principalID, caller.clientID
	decision, err := admission.Decide(admission.Request{
		Method:           r.Method,
		Path:             httpwire.NormalizePath(r.URL.Path),
		WebSocketUpgrade: httpwire.IsWebSocketUpgradeRequest(r),
		ContextPath:      isContextRequestPath(r.URL.Path),
		UserID:           userID,
		ShadowPrincipal:  shadow.principal,
		InternalShadow:   internalShadow,
	})
	if errors.Is(err, admission.ErrShadowPrincipalMismatch) {
		http.Error(w, "traffic shadow principal mismatch", http.StatusForbidden)
		return nil, nil, nil, false
	}
	if err != nil {
		http.Error(w, "admission unavailable", http.StatusServiceUnavailable)
		return nil, nil, nil, false
	}
	if decision.Queue {
		releaseQueue, err := h.admitQueuedRequest(r, principalID)
		if err != nil {
			respondPolicyError(w, err)
			return nil, nil, nil, false
		}
		releases = append(releases, releaseQueue)
	}
	switch decision.EarlyResponse {
	case admission.EarlyResponseContext:
		h.proxyNativeContext(w, r, userID)
		return nil, nil, nil, false
	case admission.EarlyResponsePoolModels:
		serveClientPoolModels(w, h.catalogPool(userID))
		return nil, nil, nil, false
	case admission.EarlyResponseOpenAIModels:
		serveUnifiedOpenAIModels(w, h.catalogPool(userID))
		return nil, nil, nil, false
	case admission.EarlyResponseGeminiModels:
		serveUnifiedGeminiModels(w, r, h.catalogPool(userID))
		return nil, nil, nil, false
	}
	grantState := newGrantRequestState()
	releases = append(releases, grantState.Release)
	r = r.WithContext(context.WithValue(r.Context(), grantRequestContextKey{}, grantState))
	var admission *policyAdmission
	if h.passport == nil {
		http.Error(w, "passport unavailable", http.StatusServiceUnavailable)
		return nil, nil, nil, false
	}
	{
		var candidateAdmission *policyAdmission
		var policyErr error
		if decision.ReadOnlyPolicy {
			candidateAdmission, policyErr = h.passport.beginPolicyRequestReadOnly(principalID, clientID, h.cfg.hotClientPolicies())
		} else {
			candidateAdmission, policyErr = h.passport.beginPolicyRequest(principalID, clientID, h.cfg.hotClientPolicies(), time.Now())
		}
		if policyErr != nil {
			h.auditPolicyDecision(&policyAdmission{principalID: principalID, clientID: clientID}, "policy.request_blocked", policyErr)
			respondPolicyError(w, policyErr)
			return nil, nil, nil, false
		}
		admission = candidateAdmission
		if admission != nil {
			releases = append(releases, admission.Release)
			r = r.WithContext(context.WithValue(r.Context(), policyAdmissionContextKey{}, admission))
			if profile := strings.TrimSpace(admission.policy.Routing.Profile); profile != "" {
				r.Header.Set("X-Pool-Routing", profile)
			}
			r.Header.Set("X-Pool-Priority", strconv.Itoa(admission.priority))
			h.auditPolicyDecision(admission, "policy.request_admitted", nil)
		}
	}
	return r, admission, release, true
}

// recordRequestOrigin returns the hashed origin and the IP of the client and
// queues the origin's metadata for storage, without the IP when IP privacy
// is on.
func (h *proxyHandler) recordRequestOrigin(r *http.Request, userID string) (originID, originIP string) {
	originID = clientip.OriginID(r, h.originHashSalt())
	originIP = clientip.Get(r)
	if h.store != nil && originID != "" && originIP != "" {
		storedIP := originIP
		if h.cfg.ipPrivacy {
			storedIP = ""
		}
		h.store.enqueueOriginMetadata(originID, storedIP, userID, r.UserAgent(), r.URL.Path, time.Now())
	}
	return originID, originIP
}
