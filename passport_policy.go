package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.etcd.io/bbolt"
)

const bucketPassportPolicyUsage = "passport_policy_usage"

type PolicySelector struct {
	Allow []string `toml:"allow" json:"allow,omitempty"`
	Deny  []string `toml:"deny" json:"deny,omitempty"`
}

type PolicyLimits struct {
	TokenReservation   int64 `toml:"token_reservation" json:"token_reservation,omitempty"`
	RequestsPerMinute  int   `toml:"requests_per_minute" json:"requests_per_minute,omitempty"`
	ConcurrentRequests int   `toml:"concurrent_requests" json:"concurrent_requests,omitempty"`
	DailyRequests      int64 `toml:"daily_requests" json:"daily_requests,omitempty"`
	MonthlyRequests    int64 `toml:"monthly_requests" json:"monthly_requests,omitempty"`
	DailyTokens        int64 `toml:"daily_tokens" json:"daily_tokens,omitempty"`
	MonthlyTokens      int64 `toml:"monthly_tokens" json:"monthly_tokens,omitempty"`
}

type PolicyRouting struct {
	Profile string `toml:"profile" json:"profile,omitempty"`
}

type ClientPolicy struct {
	Models    PolicySelector `toml:"models" json:"models,omitempty"`
	Providers PolicySelector `toml:"providers" json:"providers,omitempty"`
	Limits    PolicyLimits   `toml:"limits" json:"limits,omitempty"`
	Routing   PolicyRouting  `toml:"routing" json:"routing,omitempty"`
	Priority  int            `toml:"priority" json:"priority,omitempty"`
}

func (p ClientPolicy) configured() bool {
	return len(p.Models.Allow)+len(p.Models.Deny)+len(p.Providers.Allow)+len(p.Providers.Deny) > 0 ||
		p.Limits != (PolicyLimits{}) || strings.TrimSpace(p.Routing.Profile) != "" || p.Priority != 0
}

func defaultPolicyPriority(kind PrincipalKind) int {
	switch kind {
	case PrincipalOperator:
		return 100
	case PrincipalMember:
		return 50
	default:
		return 10
	}
}

type policyUsageCounter struct {
	ReservedTokens int64 `json:"reserved_tokens,omitempty"`
	Requests       int64 `json:"requests"`
	Tokens         int64 `json:"tokens"`
}

type policyError struct {
	Status  int
	Code    string
	Message string
	// RetryAfter, when set, tells the client when the refusal ends.
	RetryAfter time.Duration
}

func (e *policyError) Error() string { return e.Message }

type policyAdmission struct {
	holds          []policyBudgetHold
	store          *PassportStore
	readOnly       bool
	principalID    string
	clientID       string
	policy         ClientPolicy
	priority       int
	configured     bool
	reservedTokens int64
	releaseOnce    sync.Once
	attemptMu      sync.Mutex
	attempt        *policyTokenAttempt
}

type policyAdmissionContextKey struct{}

func policyAdmissionFromRequest(r *http.Request) *policyAdmission {
	if r == nil {
		return nil
	}
	admission, _ := r.Context().Value(policyAdmissionContextKey{}).(*policyAdmission)
	return admission
}

func (a *policyAdmission) Release() {
	if a == nil || a.store == nil || a.readOnly {
		return
	}
	a.releaseOnce.Do(a.releaseBudgetHolds)
}

func normalizePolicyValue(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.TrimPrefix(value, "antigravity/")
	return value
}

func policyMatches(values []string, candidate string) bool {
	candidate = normalizePolicyValue(candidate)
	for _, value := range values {
		value = normalizePolicyValue(value)
		if value == "*" || value == candidate {
			return true
		}
	}
	return false
}

func policyAllows(selector PolicySelector, candidate string) bool {
	if policyMatches(selector.Deny, candidate) {
		return false
	}
	return len(selector.Allow) == 0 || policyMatches(selector.Allow, candidate)
}

func (a *policyAdmission) CheckModel(model string) error {
	if a == nil {
		return nil
	}
	if strings.TrimSpace(model) == "" && len(a.policy.Models.Allow)+len(a.policy.Models.Deny) > 0 {
		return &policyError{Status: 422, Code: "policy_model_required", Message: "model is required by client policy"}
	}
	if policyAllows(a.policy.Models, model) {
		return nil
	}
	return &policyError{
		Status:  http.StatusForbidden,
		Code:    "policy_model_denied",
		Message: fmt.Sprintf("client policy does not allow model %q", model),
	}
}

func (a *policyAdmission) CheckProvider(provider AccountType) error {
	if a.hasTokenBudget() && provider != AccountTypeCodex && provider != AccountTypeClaude {
		return unboundedPolicyRequest()
	}
	if a == nil || provider == "" || policyAllows(a.policy.Providers, string(provider)) {
		return nil
	}
	return &policyError{
		Status:  http.StatusForbidden,
		Code:    "policy_provider_denied",
		Message: fmt.Sprintf("client policy does not allow provider %q", provider),
	}
}

func readPolicyCounter(bucket *bbolt.Bucket, key string) (policyUsageCounter, error) {
	var counter policyUsageCounter
	if bucket == nil {
		return counter, errors.New("policy usage unavailable")
	}
	if raw := bucket.Get([]byte(key)); raw != nil {
		if err := json.Unmarshal(raw, &counter); err != nil {
			return counter, err
		}
	}
	if counter.Requests < 0 || counter.Tokens < 0 || counter.ReservedTokens < 0 || counter.Tokens > math.MaxInt64-counter.ReservedTokens {
		return counter, errors.New("invalid policy usage counter")
	}
	return counter, nil
}

func writePolicyCounter(bucket *bbolt.Bucket, key string, counter policyUsageCounter) error {
	if counter.Requests < 0 || counter.Tokens < 0 || counter.ReservedTokens < 0 || counter.Tokens > math.MaxInt64-counter.ReservedTokens {
		return errors.New("invalid policy usage counter")
	}
	raw, err := json.Marshal(counter)
	if err != nil {
		return err
	}
	return bucket.Put([]byte(key), raw)
}

func policyUsageKeys(clientID string, now time.Time) (minute, day, month string) {
	now = now.UTC()
	return policyMinutePrefix + clientID + "|" + now.Format("200601021504"),
		"day|" + clientID + "|" + now.Format("20060102"),
		"month|" + clientID + "|" + now.Format("200601")
}

// policyMinutePrefix starts every per-minute rate counter key.
const policyMinutePrefix = "minute|"

// minuteCounterSweepBatch bounds each startup sweep transaction.
const minuteCounterSweepBatch = 4096

// pruneMinuteCounters deletes a scope's per-minute counters older than the
// current key. Only the current minute is ever read, and bbolt never shrinks,
// so keeping them grew the store by one key per scope and active minute.
func pruneMinuteCounters(bucket *bbolt.Bucket, scope, current string) error {
	prefix := []byte(policyMinutePrefix + scope + "|")
	var stale [][]byte
	cursor := bucket.Cursor()
	for k, _ := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && string(k) < current; k, _ = cursor.Next() {
		stale = append(stale, append([]byte(nil), k...))
	}
	for _, k := range stale {
		if err := bucket.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// sweepMinuteCounters removes per-minute counters written before pruning
// existed, in bounded transactions so a large backlog never becomes one huge
// write.
func (p *PassportStore) sweepMinuteCounters(now time.Time) error {
	current := now.UTC().Format("200601021504")
	prefix := []byte(policyMinutePrefix)
	for {
		deleted := 0
		if err := p.db.Update(func(tx *bbolt.Tx) error {
			bucket := tx.Bucket([]byte(bucketPassportPolicyUsage))
			if bucket == nil {
				return errors.New("policy usage unavailable")
			}
			var stale [][]byte
			cursor := bucket.Cursor()
			for k, _ := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && len(stale) < minuteCounterSweepBatch; k, _ = cursor.Next() {
				if string(k[bytes.LastIndexByte(k, '|')+1:]) < current {
					stale = append(stale, append([]byte(nil), k...))
				}
			}
			for _, k := range stale {
				if err := bucket.Delete(k); err != nil {
					return err
				}
			}
			deleted = len(stale)
			return nil
		}); err != nil {
			return err
		}
		if deleted < minuteCounterSweepBatch {
			return nil
		}
	}
}

func (p *PassportStore) resolveClientPolicy(principalID, clientID string, configured map[string]ClientPolicy) (*Principal, ClientPolicy, bool, bool) {
	principal, policy, exists, err := p.evaluateClientPolicy(principalID, clientID, configured)
	return principal, policy, exists, err == nil
}

// beginPolicyRequestReadOnly admits a request for authorization checks
// (CheckModel/CheckProvider) without consuming any client budget: no
// request counters, no concurrency slot, no token reservation. Used by
// traffic-experiment legs whose consumption is accounted to the experiment.
func (p *PassportStore) beginPolicyRequestReadOnly(principalID, clientID string, configured map[string]ClientPolicy) (*policyAdmission, error) {
	principal, policy, _, err := p.evaluateClientPolicy(principalID, clientID, configured)
	if err != nil {
		return nil, &policyError{Status: 403, Code: "policy_unavailable", Message: err.Error()}
	}
	if principal == nil {
		return nil, &policyError{Status: http.StatusForbidden, Code: "policy_identity_missing", Message: "client policy identity is unavailable"}
	}
	priority := policy.Priority
	explicitPolicy := policy.configured()
	if priority == 0 {
		priority = defaultPolicyPriority(principal.Kind)
	}
	return &policyAdmission{store: nil, principalID: principalID, clientID: clientID, policy: policy, priority: priority, configured: explicitPolicy, readOnly: true}, nil
}

func (p *PassportStore) beginPolicyRequest(principalID, clientID string, configured map[string]ClientPolicy, now time.Time) (*policyAdmission, error) {
	return p.reservePolicyRequest(principalID, clientID, configured, now)
}

func policyTokenReservation(limits PolicyLimits, day, month policyUsageCounter, reserved int64) int64 {
	if limits.DailyTokens <= 0 && limits.MonthlyTokens <= 0 {
		return 0
	}
	estimate := limits.TokenReservation
	if limits.DailyTokens > 0 {
		headroom := limits.DailyTokens - day.Tokens - day.ReservedTokens - reserved
		if estimate > headroom {
			estimate = headroom
		}
	}
	if limits.MonthlyTokens > 0 {
		headroom := limits.MonthlyTokens - month.Tokens - month.ReservedTokens - reserved
		if estimate > headroom {
			estimate = headroom
		}
	}
	if estimate < 0 {
		return 0
	}
	return estimate
}

func (p *PassportStore) recordPolicyTokens(clientID string, tokens int64, now time.Time) error {
	if p == nil || clientID == "" || tokens <= 0 {
		return nil
	}
	p.mu.RLock()
	client := p.clients[clientID]
	var principalID string
	if client != nil {
		principalID = client.PrincipalID
	}
	p.mu.RUnlock()
	if principalID == "" {
		return errors.New("policy token usage references an unknown client")
	}
	_, dayKey, monthKey := policyUsageKeys(clientID, now)
	_, principalDay, principalMonth := policyUsageKeys("principal:"+principalID, now)
	keys := []string{dayKey, monthKey, principalDay, principalMonth}
	if sponsor := p.guestBudgetSponsor(p.principal(principalID)); sponsor != nil {
		_, sponsorDay, sponsorMonth := policyUsageKeys("principal:"+sponsor.ID, now)
		keys = append(keys, sponsorDay, sponsorMonth)
	}
	return p.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketPassportPolicyUsage))
		for _, key := range keys {
			counter, err := readPolicyCounter(bucket, key)
			if err != nil {
				return err
			}
			counter.Tokens += tokens
			if err := writePolicyCounter(bucket, key, counter); err != nil {
				return err
			}
		}
		return nil
	})
}

func respondPolicyError(w http.ResponseWriter, err error) {
	var blocked *policyError
	if !errors.As(err, &blocked) {
		blocked = &policyError{Status: http.StatusInternalServerError, Code: "policy_unavailable", Message: "client policy could not be evaluated"}
	}
	w.Header().Set("Content-Type", "application/json")
	if blocked.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(int64((blocked.RetryAfter+time.Second-1)/time.Second), 10))
	}
	w.WriteHeader(blocked.Status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": blocked.Code, "message": blocked.Message}})
}

func (h *proxyHandler) auditPolicyDecision(admission *policyAdmission, action string, err error) {
	if h == nil || h.passport == nil || admission == nil {
		return
	}
	if err == nil && !admission.configured {
		return
	}
	detail := fmt.Sprintf("client=%s priority=%d", admission.clientID, admission.priority)
	if err != nil {
		detail += " reason=" + err.Error()
	}
	_ = h.passport.recordAudit(admission.principalID, action, admission.clientID, detail)
}

func (h *proxyHandler) enforcePolicy(w http.ResponseWriter, admission *policyAdmission, check func() error) bool {
	if admission == nil {
		return true
	}
	if err := check(); err != nil {
		h.auditPolicyDecision(admission, "policy.request_blocked", err)
		respondPolicyError(w, err)
		return false
	}
	return true
}
