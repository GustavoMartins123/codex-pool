package main

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex-pool-proxy/internal/account"
	"codex-pool-proxy/internal/accountstate"
	"codex-pool-proxy/internal/credstore"
	"codex-pool-proxy/internal/routing"
	"codex-pool-proxy/internal/usage"
)

type AccountType = account.AccountType

const (
	AccountTypeCodex       = account.AccountTypeCodex
	AccountTypeGemini      = account.AccountTypeGemini
	AccountTypeAntigravity = account.AccountTypeAntigravity
	AccountTypeClaude      = account.AccountTypeClaude
	AccountTypeKimi        = account.AccountTypeKimi
	AccountTypeMinimax     = account.AccountTypeMinimax
	AccountTypeZAI         = account.AccountTypeZAI
	AccountTypeXiaomi      = account.AccountTypeXiaomi
	AccountTypeGrok        = account.AccountTypeGrok
	AccountTypeAdverserial = account.AccountTypeAdverserial
	AccountTypeOpencodeGo  = account.AccountTypeOpencodeGo
	AccountTypeQwen        = account.AccountTypeQwen
	AccountTypeAIStudio    = account.AccountTypeAIStudio
)

type Account struct {
	mu sync.Mutex

	Type            AccountType // codex, gemini, or claude
	ID              string
	File            string
	vault           credstore.Vault
	Label           string
	AccessToken     string
	RefreshToken    string
	IDToken         string
	PlanType        string
	PlanName        string // provider display name for PlanType, e.g. "Google AI Ultra"
	PlanSharing     string // "family" when someone else's Google One family plan covers it; set by the operator
	RateLimitTier   string
	PlanCheckedAt   time.Time
	planQuotaShape  string // Antigravity quota windows at the last plan check
	MonthlyCost     float64
	DailyTokenLimit int64
	Disabled        bool
	Inflight        int64
	ExpiresAt       time.Time
	LastRefresh     time.Time
	// RefreshBlocked means a transient refresh failure was observed while the
	// current access token was still usable. Do not keep refreshing proactively;
	// clear it only after an auth failure or a successful refresh.
	RefreshBlocked bool
	// NeedsLogin records that the refresh token was permanently rejected
	// (session ended, token reused or invalidated). The access token may still
	// serve traffic, but only an interactive relogin can recover the account.
	NeedsLogin bool
	// AuthError keeps the last permanent credential rejection reason for
	// operator surfaces; it is only meaningful while NeedsLogin is set.
	AuthError string
	// placeholder marks an account imported without credentials. It waits for
	// its first sign-in and is never routed. It is not part of the serialized
	// account shape: only loadPlaceholderAccount sets it.
	placeholder       bool
	AddedAt           time.Time
	Usage             UsageSnapshot
	Penalty           float64
	LastPenalty       time.Time
	Dead              bool
	LastUsed          time.Time
	RateLimitUntil    time.Time
	BackoffLevel      int // exponent: cooldown = min(1s * 2^level, 30m)
	AllowedSourceIPs  []string
	Email             string
	Models            map[string]DiscoveredModel
	ModelsFetchedAt   time.Time
	NeedsVerification bool
	VerificationURL   string
	HealthError       string

	codex  codexAccountState
	claude claudeAccountState
	grok   grokAccountState
	google googleAccountState
	qwen   qwenAccountState
	zai    zaiAccountState

	// Aggregated token counters (in-memory for now; persist later)
	Totals AccountUsage

	// Unified lifecycle state (CP-03). Derived from the flags above by
	// observeAccountStates — a projection, not authoritative storage.
	LifecycleState   accountstate.State        `json:"lifecycle_state,omitempty"`
	LifecycleReason  string                    `json:"lifecycle_reason,omitempty"`
	LifecycleHistory []accountstate.Transition `json:"lifecycle_history,omitempty"`
}

type RateLimitResetCredit struct {
	ID        string
	ExpiresAt time.Time
}

type accountUsageSnapshot struct {
	Type           AccountType
	Dead           bool
	Disabled       bool
	HealthBlocked  bool
	RateLimitUntil time.Time
	Usage          UsageSnapshot
}

func snapshotAccountUsage(a *Account) accountUsageSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return accountUsageSnapshot{
		Type:           a.Type,
		Dead:           a.Dead,
		Disabled:       a.Disabled,
		HealthBlocked:  accountHealthBlockedLocked(a),
		RateLimitUntil: a.RateLimitUntil,
		Usage:          a.Usage,
	}
}

func (a *Account) applyRateLimitObject(rl map[string]any) {
	if a == nil {
		return
	}
	newSnap, ok := parseCodexRateLimitMap(rl, time.Now(), "body")
	if !ok {
		return
	}
	a.mu.Lock()
	a.Usage = mergeUsage(a.Usage, newSnap)
	a.mu.Unlock()
}

// applyRateLimitsFromTokenCount updates account usage from Codex token_count rate_limits.
func (a *Account) applyRateLimitsFromTokenCount(rl map[string]any) {
	if a == nil {
		return
	}
	newSnap, ok := parseCodexRateLimitMap(rl, time.Now(), "token_count")
	if !ok {
		return
	}
	a.mu.Lock()
	a.Usage = mergeUsage(a.Usage, newSnap)
	a.mu.Unlock()
}

// UsageSnapshot captures Codex usage headroom and optional credit info.
// PrimaryUsed/SecondaryUsed are kept for backward compatibility; values are 0-1.
type UsageSnapshot struct {
	PrimaryUsed            float64
	SecondaryUsed          float64
	PrimaryUsedPercent     float64
	SecondaryUsedPercent   float64
	PrimaryUsageReported   bool
	SecondaryUsageReported bool
	PrimaryWindowMinutes   int
	SecondaryWindowMinutes int
	PrimaryResetAt         time.Time
	SecondaryResetAt       time.Time
	CreditsBalance         float64
	HasCredits             bool
	CreditsUnlimited       bool
	RetrievedAt            time.Time
	Source                 string
	primarySet             bool
	secondarySet           bool
	creditsSet             bool
}

type RequestUsage = usage.RequestUsage

// AccountUsage stores aggregates for an account with time windows.
type AccountUsage struct {
	TotalInputTokens     int64   `json:"total_input_tokens"`
	TotalCachedTokens    int64   `json:"total_cached_tokens"`
	TotalOutputTokens    int64   `json:"total_output_tokens"`
	TotalReasoningTokens int64   `json:"total_reasoning_tokens"`
	TotalBillableTokens  int64   `json:"total_billable_tokens"`
	TotalCostEstimate    float64 `json:"total_cost_estimate"`
	RequestCount         int64   `json:"request_count"`
	// For calculating tokens-per-percent
	LastPrimaryPct   float64   `json:"last_primary_pct"`
	LastSecondaryPct float64   `json:"last_secondary_pct"`
	LastUpdated      time.Time `json:"last_updated"`
}

// TokenCapacity tracks tokens-per-percent for capacity analysis.
type TokenCapacity struct {
	PlanType               string  `json:"plan_type"`
	SampleCount            int64   `json:"sample_count"`
	TotalTokens            int64   `json:"total_tokens"`
	TotalPrimaryPctDelta   float64 `json:"total_primary_pct_delta"`
	TotalSecondaryPctDelta float64 `json:"total_secondary_pct_delta"`

	// Raw token type totals for weighted estimation
	TotalInputTokens     int64 `json:"total_input_tokens"`
	TotalCachedTokens    int64 `json:"total_cached_tokens"`
	TotalOutputTokens    int64 `json:"total_output_tokens"`
	TotalReasoningTokens int64 `json:"total_reasoning_tokens"`

	// Derived: raw billable tokens per 1% of quota
	TokensPerPrimaryPct   float64 `json:"tokens_per_primary_pct,omitempty"`
	TokensPerSecondaryPct float64 `json:"tokens_per_secondary_pct,omitempty"`

	// Derived: weighted effective tokens per 1% (accounts for token cost differences)
	// Formula: effective = input + (cached * 0.1) + (output * OutputMultiplier) + (reasoning * ReasoningMultiplier)
	EffectivePerPrimaryPct   float64 `json:"effective_per_primary_pct,omitempty"`
	EffectivePerSecondaryPct float64 `json:"effective_per_secondary_pct,omitempty"`

	// Estimated multipliers (refined over time with more data)
	OutputMultiplier    float64 `json:"output_multiplier,omitempty"`    // How much more output costs vs input (typically 3-5x)
	ReasoningMultiplier float64 `json:"reasoning_multiplier,omitempty"` // How much reasoning costs vs input
}

// applyRequestUsage increments aggregate counters for the account.
func (a *Account) applyRequestUsage(u RequestUsage) {
	a.mu.Lock()
	a.Totals.TotalInputTokens += u.InputTokens
	a.Totals.TotalCachedTokens += u.CachedInputTokens
	a.Totals.TotalOutputTokens += u.OutputTokens
	a.Totals.TotalReasoningTokens += u.ReasoningTokens
	a.Totals.TotalBillableTokens += u.BillableTokens
	a.Totals.RequestCount++
	if u.PrimaryUsedPct > 0 {
		a.Totals.LastPrimaryPct = u.PrimaryUsedPct
	}
	if u.SecondaryUsedPct > 0 {
		a.Totals.LastSecondaryPct = u.SecondaryUsedPct
	}
	a.Totals.LastUpdated = u.Timestamp
	a.mu.Unlock()
}

// Note: Individual account loading functions are now in the provider files:
// - provider_codex.go: CodexProvider.LoadAccount
// - provider_claude.go: ClaudeProvider.LoadAccount
// - provider_gemini.go: GeminiProvider.LoadAccount

// poolState wraps accounts with a mutex.
const (
	maxConversationPins = 16384
	conversationPinTTL  = 6 * time.Hour
)

type poolState struct {
	catalogVerifications map[string]modelVerification
	registry             *ProviderRegistry

	antigravity          *antigravityRuntime
	accountAuthority     *PassportStore
	catalogScoped        bool
	catalogAccountAllows func(*Account, string) bool
	mu                   sync.RWMutex
	accounts             []*Account
	convPin              map[string]string // conversation_id -> account ID
	convOwner            map[string]string // conversation_id -> user ID owner
	convUpdatedAt        map[string]time.Time
	routing              routingPolicySet
	routingTelemetry     map[string]routingTelemetry
	circuitBreakers      *routing.CircuitBreakerManager
	debug                bool
	rr                   uint64
	tierThreshold        float64 // secondary usage % at which we stop preferring a tier (default 0.50)
}

func newPoolState(accs []*Account, debug bool) *poolState {
	return &poolState{
		accounts: accs, convPin: map[string]string{}, convOwner: map[string]string{}, convUpdatedAt: map[string]time.Time{}, debug: debug, tierThreshold: 0.50,
		routing: newRoutingPolicySet(RoutingConfigFile{}), routingTelemetry: make(map[string]routingTelemetry),
		circuitBreakers: routing.NewCircuitBreakerManager(),
		antigravity:     newAntigravityRuntime(),
	}
}

// replace swaps the pool accounts while preserving conversation pins for surviving accounts.
func (p *poolState) replace(accs []*Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accounts = accs
	liveAccountIDs := make(map[string]bool, len(accs))
	for _, a := range accs {
		if a != nil && !a.Dead && !a.Disabled {
			liveAccountIDs[a.ID] = true
		}
	}
	for convID, accountID := range p.convPin {
		if !liveAccountIDs[accountID] {
			p.unpinLocked(convID)
		}
	}
	p.rr = 0
}

func (p *poolState) count() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.accounts)
}

// accountTier returns the preference tier for an account (1 = best, 2 = mid, 3 = last resort).
// Claude: tier 1 = max/team/max_team, tier 2 = unknown/other, tier 3 = pro
// Codex: tier 1 = pro/promax/prolite, tier 2 = team, tier 3 = everything else (plus/free/unknown)
// Gemini: tier 1 = ultra, tier 2 = everything else
func accountTier(accType AccountType, planType string) int {
	switch accType {
	case AccountTypeClaude:
		p := strings.ToLower(strings.TrimSpace(planType))
		switch p {
		case "max", "team", "max_team":
			return 1
		case "pro":
			return 3
		default:
			return 2
		}
	case AccountTypeCodex:
		if isCodexProAccessPlan(planType) {
			return 1
		}
		if codexAccountTier(planType) == AccountTierTeamBasic {
			return 2
		}
		return 3
	case AccountTypeGemini, AccountTypeAntigravity:
		plan := strings.ToLower(strings.TrimSpace(planType))
		if strings.Contains(plan, "ultra") || strings.Contains(plan, "pro") || strings.Contains(plan, "paid") {
			return 1
		}
		return 2
	}
	return 2
}

const (
	accountPlanCheckInterval = time.Hour
	// accountPlanCheckRetry is how soon a failed plan check runs again.
	accountPlanCheckRetry = 5 * time.Minute
)

func accountPlanCheckDue(a *Account, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.PlanCheckedAt.IsZero() && now.Sub(a.PlanCheckedAt) < accountPlanCheckInterval {
		return false
	}
	a.PlanCheckedAt = now
	return true
}

// accountPlanCheckFailed schedules the next plan check after the retry delay
// instead of a whole interval, so one failed call does not keep a stale plan
// for an hour.
func accountPlanCheckFailed(a *Account, now time.Time) {
	a.mu.Lock()
	a.PlanCheckedAt = now.Add(accountPlanCheckRetry - accountPlanCheckInterval)
	a.mu.Unlock()
}

func updateAccountPlan(rt *antigravityRuntime, a *Account, plan string) {
	a.mu.Lock()
	previous := a.PlanType
	a.PlanType = plan
	a.mu.Unlock()
	if previous == plan {
		return
	}
	log.Printf("%s account %s plan changed: %s -> %s", a.Type, a.ID, previous, plan)
	if err := saveAccount(rt, a); err != nil {
		log.Printf("save %s plan change: %v", a.ID, err)
	}
}

const codexPlanProMax = "promax"

func isCodexProAccessPlan(planType string) bool {
	switch account.NormalizeCodexPlanType(planType) {
	case "pro", codexPlanProMax, "prolite":
		return true
	default:
		return false
	}
}

func accountAllowsClientIPLocked(a *Account, clientIP string) bool {
	if a == nil || len(a.AllowedSourceIPs) == 0 {
		return true
	}
	clientIP = strings.TrimSpace(clientIP)
	if clientIP == "" {
		return false
	}
	for _, allowedIP := range a.AllowedSourceIPs {
		if strings.EqualFold(strings.TrimSpace(allowedIP), clientIP) {
			return true
		}
	}
	return false
}

// nearestCooldown returns how long until the next rate-limited account of the
// given type becomes available. Returns 0 if no accounts are cooling down.
// This lets the retry loop wait briefly instead of returning 503 immediately.
func (p *poolState) nearestCooldown(accountType AccountType, exclude map[string]bool) time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := time.Now()
	var nearest time.Duration
	for _, a := range p.accounts {
		if exclude != nil && exclude[a.ID] {
			continue
		}
		a.mu.Lock()
		if a.Dead || a.Disabled || (accountType != "" && a.Type != accountType) {
			a.mu.Unlock()
			continue
		}
		if !a.RateLimitUntil.IsZero() && a.RateLimitUntil.After(now) {
			wait := a.RateLimitUntil.Sub(now)
			if nearest == 0 || wait < nearest {
				nearest = wait
			}
		}
		a.mu.Unlock()
	}
	return nearest
}

// hasRoutableAccountOfType reports whether at least one live account of the
// type passes the routing gates (health, cooldown, usage thresholds).
func (p *poolState) hasRoutableAccountOfType(accountType AccountType, exclude map[string]bool) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := time.Now()
	for _, a := range p.accounts {
		if a == nil || a.Type != accountType || exclude[a.ID] {
			continue
		}
		a.mu.Lock()
		ok := accountAvailableForRoutingLocked(p.antigravity, a, now)
		a.mu.Unlock()
		if ok {
			return true
		}
	}
	return false
}

// nearestUsageReset returns how long until the next usage-exhausted account
// of the given type clears its hard exclude, and whether any exhausted
// account has a known future window reset at all. This lets the request path
// hold requests for the 5h/weekly window reset instead of returning 503
// immediately.
func (p *poolState) nearestUsageReset(accountType AccountType, exclude map[string]bool) (time.Duration, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := time.Now()
	var nearest time.Duration
	known := false
	for _, a := range p.accounts {
		if a == nil || (exclude != nil && exclude[a.ID]) {
			continue
		}
		a.mu.Lock()
		if a.Dead || a.Disabled || accountHealthBlockedLocked(a) || (accountType != "" && a.Type != accountType) {
			a.mu.Unlock()
			continue
		}
		var accountReset time.Duration
		exhausted, resetKnown := false, true
		for _, window := range []struct {
			used    float64
			limit   float64
			resetAt time.Time
			// Grok monthly spend in the Primary slot never excludes, so it
			// has no reset to wait for.
			enforced bool
		}{
			{accountPrimaryUsageLocked(a), primaryHardExcludeThreshold, a.Usage.PrimaryResetAt, a.Type != AccountTypeGrok},
			{accountSecondaryUsageLocked(a), secondaryHardExcludeThreshold, a.Usage.SecondaryResetAt, true},
		} {
			if !window.enforced || window.used < window.limit {
				continue
			}
			exhausted = true
			if window.resetAt.IsZero() || !window.resetAt.After(now) {
				resetKnown = false
				break
			}
			if wait := window.resetAt.Sub(now); wait > accountReset {
				accountReset = wait
			}
		}
		if cooldown := a.RateLimitUntil.Sub(now); cooldown > accountReset {
			accountReset = cooldown
		}
		if exhausted && resetKnown && (!known || accountReset < nearest) {
			nearest, known = accountReset, true
		}
		a.mu.Unlock()
	}
	return nearest, known
}

// usageResetWithinBudget reports whether the type has no routable accounts
// right now, every account is usage-exhausted with a known window reset, and
// the nearest reset lands inside the given budget. Callers use this to hold
// the request for the original provider instead of switching to a fallback
// model mid-conversation.
func (p *poolState) usageResetWithinBudget(accountType AccountType, budget time.Duration, exclude map[string]bool) bool {
	if p.hasRoutableAccountOfType(accountType, exclude) {
		return false
	}
	nearest, known := p.nearestUsageReset(accountType, exclude)
	return known && nearest > 0 && nearest <= budget
}

func accountSupportsDiscoveredModel(account *Account, model string) bool {
	if account == nil {
		return false
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	_, ok := accountDiscoveredModel(account, model)
	return ok
}

func accountDiscoveredModel(account *Account, model string) (DiscoveredModel, bool) {
	for id, discovered := range account.Models {
		if strings.EqualFold(id, model) {
			return discovered, true
		}
	}
	return DiscoveredModel{}, false
}

func (p *poolState) discoveredCanonicalModel(accountType AccountType, model string) (string, bool) {
	model = strings.TrimSpace(model)
	for _, account := range p.allAccounts() {
		if account.Type != accountType {
			continue
		}
		account.mu.Lock()
		discovered, ok := accountDiscoveredModel(account, model)
		account.mu.Unlock()
		if ok {
			return discovered.ID, true
		}
	}
	return "", false
}

func (p *poolState) discoveredModelKnown(accountType AccountType, model string) bool {
	_, ok := p.discoveredCanonicalModel(accountType, model)
	return ok
}

func (p *poolState) discoveredModelRequiresEntitlement(accountType AccountType, model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	if accountType == AccountTypeQwen || accountType == AccountTypeAIStudio {
		return true
	}
	if entry, ok := modelForProvider(accountType, model); ok {
		return entry.RequiresDiscovery
	}
	if accountType == AccountTypeGrok {
		if _, ok := grokModelByName(model); ok {
			return false
		}
	}
	return p.discoveredModelKnown(accountType, model)
}

func (p *poolState) excludeInflightWhenIdleAvailable(accountType AccountType, exclude map[string]bool) {
	if p == nil || exclude == nil {
		return
	}
	p.mu.RLock()
	defer p.mu.RUnlock()

	hasIdle := false
	for _, account := range p.accounts {
		if account != nil && account.Type == accountType && atomic.LoadInt64(&account.Inflight) == 0 {
			hasIdle = true
			break
		}
	}
	if !hasIdle {
		return
	}
	for _, account := range p.accounts {
		if account != nil && account.Type == accountType && atomic.LoadInt64(&account.Inflight) > 0 {
			exclude[account.ID] = true
		}
	}
}

func (p *poolState) excludeImageIncapable(exclude map[string]bool) {
	if p == nil || exclude == nil {
		return
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, account := range p.accounts {
		if account == nil || account.Type != AccountTypeCodex || atomic.LoadInt32(&account.codex.ImageGenerationSupport) >= 0 {
			continue
		}
		retryAt := atomic.LoadInt64(&account.codex.ImageGenerationRetryAt)
		if retryAt > 0 && time.Now().Unix() >= retryAt {
			atomic.StoreInt32(&account.codex.ImageGenerationSupport, 0)
			atomic.StoreInt32(&account.codex.ImageGenerationFailures, 0)
			atomic.StoreInt64(&account.codex.ImageGenerationRetryAt, 0)
			continue
		}
		exclude[account.ID] = true
	}
}

func recordImageGenerationResult(account *Account, success bool) {
	if account == nil {
		return
	}
	if success {
		atomic.StoreInt32(&account.codex.ImageGenerationFailures, 0)
		atomic.StoreInt32(&account.codex.ImageGenerationSupport, 1)
		atomic.StoreInt64(&account.codex.ImageGenerationRetryAt, 0)
		return
	}
	atomic.AddInt32(&account.codex.ImageGenerationFailures, 1)
	atomic.StoreInt32(&account.codex.ImageGenerationSupport, -1)
	atomic.StoreInt64(&account.codex.ImageGenerationRetryAt, time.Now().Add(10*time.Minute).Unix())
}

func planMatchesRequired(planType, requiredPlan string) bool {
	if requiredPlan == "" {
		return true
	}
	plan := strings.ToLower(strings.TrimSpace(planType))
	required := strings.ToLower(strings.TrimSpace(requiredPlan))
	if account.NormalizeCodexPlanType(plan) == account.NormalizeCodexPlanType(required) {
		return true
	}
	if required == requiredPlanClaudePremium {
		return strings.HasPrefix(plan, "max") || strings.HasPrefix(plan, "team")
	}
	if required == "pro" {
		return isCodexProAccessPlan(plan)
	}
	return plan == required
}

// countByType returns the number of accounts of a given type (or all if empty).
func (p *poolState) countByType(accountType AccountType) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if accountType == "" {
		return len(p.accounts)
	}
	count := 0
	for _, a := range p.accounts {
		if a.Type == accountType {
			count++
		}
	}
	return count
}

func scoreAccount(a *Account, now time.Time) float64 {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return scoreAccountLocked(a, now)
}

func scoreAccountBreakdownLocked(a *Account, now time.Time) routing.QuotaScore {
	decayPenaltyLocked(a, now)
	primaryUsed := a.Usage.PrimaryUsedPercent
	secondaryUsed := a.Usage.SecondaryUsedPercent
	if primaryUsed == 0 && a.Usage.PrimaryUsed > 0 {
		primaryUsed = a.Usage.PrimaryUsed
	}
	if secondaryUsed == 0 && a.Usage.SecondaryUsed > 0 {
		secondaryUsed = a.Usage.SecondaryUsed
	}
	return routing.ScoreQuota(routing.QuotaSignals{
		PrimaryUsed: primaryUsed, SecondaryUsed: secondaryUsed,
		PrimaryAvailable: usagePrimaryWindowAvailable(a.Usage), SecondaryAvailable: usageSecondaryWindowAvailable(a.Usage),
		PrimaryResetAt: a.Usage.PrimaryResetAt, SecondaryResetAt: a.Usage.SecondaryResetAt,
		PrimaryBurst: a.Type != AccountTypeGrok, Penalty: a.Penalty,
		ExpiresAt: a.ExpiresAt, LastUsed: a.LastUsed,
		HasCredits: a.Usage.CreditsUnlimited || a.Usage.HasCredits, HealthBlocked: accountHealthBlockedLocked(a),
	}, now)
}

func scoreAccountLocked(a *Account, now time.Time) float64 {
	return scoreAccountBreakdownLocked(a, now).Score
}

func scoreTooltipFromBreakdownLocked(a *Account, now time.Time, breakdown routing.QuotaScore) string {
	if a.Disabled {
		return "Not scored because this account is disabled."
	}
	if a.Dead {
		return "Not scored because this account is marked dead."
	}
	if a.NeedsVerification || strings.TrimSpace(a.VerificationURL) != "" {
		return "Not scored because this account requires revalidation."
	}
	if strings.TrimSpace(a.HealthError) != "" {
		return "Not scored because this account has a health block."
	}

	lines := make([]string, 0, 12)
	lines = append(lines, fmt.Sprintf("Final score: %.2f", breakdown.Score))
	switch breakdown.BaseWindow {
	case "7d":
		lines = append(lines, fmt.Sprintf("7d headroom: %.2f from %.0f%% weekly usage", breakdown.BaseHeadroom, breakdown.SecondaryUsed*100))
	case "5h":
		lines = append(lines, fmt.Sprintf("5h headroom: %.2f from %.0f%% five-hour usage", breakdown.BaseHeadroom, breakdown.PrimaryUsed*100))
	default:
		lines = append(lines, "No current Codex usage window data; neutral headroom used")
	}
	if !breakdown.PrimaryAvailable && breakdown.SecondaryAvailable {
		lines = append(lines, "5h window is not currently exposed")
	}

	if breakdown.DrainMultiplier != 1.0 {
		lines = append(lines, fmt.Sprintf("Drain multiplier: x%.2f", breakdown.DrainMultiplier))
	}
	if breakdown.PrimaryPaceBonus > 0 {
		lines = append(lines, fmt.Sprintf("5h pace bonus: +%.2f", breakdown.PrimaryPaceBonus))
	}
	if breakdown.PrimaryPenalty > 0 {
		lines = append(lines, fmt.Sprintf("5h high-usage penalty: -%.2f at %.0f%%", breakdown.PrimaryPenalty, breakdown.PrimaryUsed*100))
	}
	if breakdown.ExpiryPenalty > 0 {
		lines = append(lines, fmt.Sprintf("Expiry penalty: -%.2f", breakdown.ExpiryPenalty))
	}
	if breakdown.PenaltyApplied > 0 {
		lines = append(lines, fmt.Sprintf("Penalty applied: -%.2f (raw %.2f x %.2f)", breakdown.PenaltyApplied, breakdown.PenaltyRaw, breakdown.PenaltyFactor))
	}
	if breakdown.ClampedToFloor {
		lines = append(lines, "Headroom floor applied: 0.01")
	}
	if breakdown.RecentUseBonus > 0 {
		lines = append(lines, fmt.Sprintf("Recent-use bonus: +%.2f", breakdown.RecentUseBonus))
	}
	if breakdown.CreditBonus > 1.0 {
		lines = append(lines, fmt.Sprintf("Credits multiplier: x%.2f", breakdown.CreditBonus))
	}
	if a.codex.CyberAccess {
		lines = append(lines, "Cyber routing weight: 2x when quota health is competitive.")
	}
	if accountCoolingDownLocked(a, now) {
		lines = append(lines, "Cooldown is separate from score; this account is currently cooling down.")
	}

	lines = append(lines, fmt.Sprintf("Pre-credit headroom: %.2f", breakdown.HeadroomPreCredit))
	return strings.Join(lines, "\n")
}

func scoreTooltipLocked(a *Account, now time.Time) string {
	return scoreTooltipFromBreakdownLocked(a, now, scoreAccountBreakdownLocked(a, now))
}

// allAccounts returns a copy of all accounts for stats/reporting.
func (p *poolState) allAccounts() []*Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*Account, len(p.accounts))
	copy(out, p.accounts)
	return out
}

// account returns the pool account with the given ID, or nil.
func (p *poolState) account(id string) *Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.getLocked(id)
}

// removeAccount drops the account from the pool along with the
// conversations pinned to it.
func (p *poolState) removeAccount(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	accounts := make([]*Account, 0, len(p.accounts))
	for _, a := range p.accounts {
		if a != nil && a.ID == id {
			continue
		}
		accounts = append(accounts, a)
	}
	p.accounts = accounts
	p.unpinAccountLocked(id)
}

// mergeUsage blends a newer usage snapshot with prior data, preserving meaningful
// fields that were absent or zeroed in the new payload.
func mergeUsage(prev, next UsageSnapshot) UsageSnapshot {
	res := next
	hardSource := res.Source == "body" || res.Source == "headers" || res.Source == "wham"
	authoritativeZero := res.Source == "claude-api" || res.Source == "wham"
	hardReset := res.PrimaryUsedPercent == 0 && res.SecondaryUsedPercent == 0

	if !res.primarySet {
		if res.PrimaryUsedPercent == 0 && prev.PrimaryUsedPercent > 0 && !authoritativeZero && !(hardSource && hardReset) {
			res.PrimaryUsedPercent = prev.PrimaryUsedPercent
		}
		if res.PrimaryUsed == 0 && prev.PrimaryUsed > 0 && !authoritativeZero && !(hardSource && hardReset) {
			res.PrimaryUsed = prev.PrimaryUsed
		}
		if res.PrimaryWindowMinutes == 0 && prev.PrimaryWindowMinutes > 0 {
			res.PrimaryWindowMinutes = prev.PrimaryWindowMinutes
		}
		if res.PrimaryResetAt.IsZero() && !prev.PrimaryResetAt.IsZero() {
			res.PrimaryResetAt = prev.PrimaryResetAt
		}
	}
	if !res.secondarySet {
		if res.SecondaryUsedPercent == 0 && prev.SecondaryUsedPercent > 0 && !authoritativeZero && !(hardSource && hardReset) {
			res.SecondaryUsedPercent = prev.SecondaryUsedPercent
		}
		if res.SecondaryUsed == 0 && prev.SecondaryUsed > 0 && !authoritativeZero && !(hardSource && hardReset) {
			res.SecondaryUsed = prev.SecondaryUsed
		}
		if res.SecondaryWindowMinutes == 0 && prev.SecondaryWindowMinutes > 0 {
			res.SecondaryWindowMinutes = prev.SecondaryWindowMinutes
		}
		if res.SecondaryResetAt.IsZero() && !prev.SecondaryResetAt.IsZero() {
			res.SecondaryResetAt = prev.SecondaryResetAt
		}
	}
	if !res.creditsSet {
		if res.CreditsBalance == 0 && prev.CreditsBalance > 0 {
			res.CreditsBalance = prev.CreditsBalance
		}
		res.HasCredits = res.HasCredits || prev.HasCredits
		res.CreditsUnlimited = res.CreditsUnlimited || prev.CreditsUnlimited
	}

	res.primarySet = res.primarySet || prev.primarySet
	res.secondarySet = res.secondarySet || prev.secondarySet
	res.creditsSet = res.creditsSet || prev.creditsSet
	if res.RetrievedAt.IsZero() || (!prev.RetrievedAt.IsZero() && prev.RetrievedAt.After(res.RetrievedAt)) {
		res.RetrievedAt = prev.RetrievedAt
	}
	if res.Source == "" {
		res.Source = prev.Source
	}
	return res
}

func (p *poolState) getLocked(id string) *Account {
	for _, a := range p.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

// decayPenalty slowly reduces penalties over time to avoid permanent punishment.
func decayPenalty(a *Account, now time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	decayPenaltyLocked(a, now)
}

func decayPenaltyLocked(a *Account, now time.Time) {
	if a.LastPenalty.IsZero() {
		a.LastPenalty = now
		return
	}
	if now.Sub(a.LastPenalty) < 5*time.Minute {
		return
	}
	// decay 20% every 5 minutes.
	a.Penalty *= 0.8
	if a.Penalty < 0.01 {
		a.Penalty = 0
	}
	a.LastPenalty = now
}

// setDebug turns the pool's routing debug log on or off.
func (p *poolState) setDebug(enabled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.debug = enabled
}

func (p *poolState) debugf(format string, args ...any) {
	if p == nil || !p.debug {
		return
	}
	log.Printf(format, args...)
}

func (p *poolState) accountsForType(accountType AccountType) []*Account {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []*Account
	for _, a := range p.accounts {
		if a != nil && (accountType == "" || a.Type == accountType) {
			out = append(out, a)
		}
	}
	return out
}
