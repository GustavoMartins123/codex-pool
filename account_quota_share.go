package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.etcd.io/bbolt"

	"codex-pool-proxy/internal/poolid"
)

// An account quota share caps a grant recipient at a percentage of an
// account's upstream quota window (the 5-hour and weekly windows Codex,
// Claude and Antigravity report). Shares are reservations: a recipient's
// slice is measured against the whole window, other recipients cannot
// spend it, and the owner and recipients without a share use only what no
// share reserves.
//
// Upstream reports quota for the whole account, so the pool attributes each
// rise in an account's used percentage to the parties that sent traffic
// through it since the previous reading, in proportion to their weighted
// token usage. Usage that no party sent, such as the owner using the
// account outside the pool, stays unattributed and counts against the
// unreserved part.

const bucketAccountQuotaLedger = "account_quota_ledger"

const (
	quotaShareWindowFiveHour = "five_hour"
	quotaShareWindowWeekly   = "weekly"

	quotaShareMaxClients = 32
	// quotaShareRateSmoothing weights the newest percent-per-unit sample
	// that estimates traffic the upstream has not reported yet.
	quotaShareRateSmoothing = 0.3
	// quotaShareRolloverDrop is the fall in the used percentage, in
	// points, that marks a window reset when the reset time is unknown.
	quotaShareRolloverDrop = 2.0
	quotaShareFlushDelay   = time.Second
	// quotaShareRetention drops ledger meters whose window ended this long
	// ago, which removes accounts that left the pool.
	quotaShareRetention = 8 * 24 * time.Hour
)

var quotaShareWindows = []string{quotaShareWindowFiveHour, quotaShareWindowWeekly}

type quotaShareLimit struct {
	FiveHourPercent float64 `json:"five_hour_percent,omitempty"`
	WeeklyPercent   float64 `json:"weekly_percent,omitempty"`
}

func (l quotaShareLimit) percent(window string) float64 {
	switch window {
	case quotaShareWindowFiveHour:
		return l.FiveHourPercent
	case quotaShareWindowWeekly:
		return l.WeeklyPercent
	}
	return 0
}

func (l quotaShareLimit) empty() bool { return l.FiveHourPercent == 0 && l.WeeklyPercent == 0 }

// accountQuotaShare is the recipient's slice of each window, with optional
// tighter caps for individual client credentials (machine tokens) of the
// recipient. Client caps never reserve anything: they divide the
// recipient's own slice.
type accountQuotaShare struct {
	FiveHourPercent float64                    `json:"five_hour_percent,omitempty"`
	WeeklyPercent   float64                    `json:"weekly_percent,omitempty"`
	Clients         map[string]quotaShareLimit `json:"clients,omitempty"`
}

func (s *accountQuotaShare) limit() quotaShareLimit {
	if s == nil {
		return quotaShareLimit{}
	}
	return quotaShareLimit{FiveHourPercent: s.FiveHourPercent, WeeklyPercent: s.WeeklyPercent}
}

func validQuotaSharePercent(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 100
}

func (s *accountQuotaShare) validate() error {
	if s == nil {
		return nil
	}
	if !validQuotaSharePercent(s.FiveHourPercent) || !validQuotaSharePercent(s.WeeklyPercent) {
		return errors.New("quota share percentages must be between 0 and 100")
	}
	if s.limit().empty() && len(s.Clients) == 0 {
		return errors.New("a quota share needs a 5-hour or weekly percentage")
	}
	if len(s.Clients) > quotaShareMaxClients {
		return fmt.Errorf("a quota share allows at most %d client limits", quotaShareMaxClients)
	}
	for id, client := range s.Clients {
		if id == "" || len(id) > 80 || strings.TrimSpace(id) != id {
			return errors.New("invalid client credential in quota share")
		}
		if !validQuotaSharePercent(client.FiveHourPercent) || !validQuotaSharePercent(client.WeeklyPercent) || client.empty() {
			return errors.New("client quota limits must be between 0 and 100 and set at least one window")
		}
		for _, window := range quotaShareWindows {
			if parent := s.limit().percent(window); parent > 0 && client.percent(window) > parent {
				return errors.New("a client quota limit cannot exceed the recipient's share")
			}
		}
	}
	return nil
}

func quotaShareProviderSupported(provider AccountType) bool {
	return provider == AccountTypeCodex || provider == AccountTypeClaude || provider == AccountTypeAntigravity
}

// quotaShareFamilies lists the separately metered quota families of a
// provider. Codex and Claude meter the whole account as one family.
func quotaShareFamilies(provider AccountType) []string {
	if provider == AccountTypeAntigravity {
		return []string{antigravityQuotaFamilyGemini, antigravityQuotaFamilyArgon, antigravityQuotaFamilyThirdParty}
	}
	return []string{""}
}

var quotaShareFamilyPrefixes = map[string][]string{
	antigravityQuotaFamilyGemini:     {"gemini"},
	antigravityQuotaFamilyArgon:      {"gemini"},
	antigravityQuotaFamilyThirdParty: {"claude", "gpt"},
}

// grantCoversQuotaFamily reports whether a grant may draw from a family.
// A model the pool cannot place counts for every family, so a reservation
// is never smaller than the grant's reach.
func grantCoversQuotaFamily(g accountGrant, family string) bool {
	if family == "" {
		return true
	}
	for _, model := range g.Models {
		lower := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(model), "antigravity/"))
		if prefix, _, wildcard := strings.Cut(lower, "*"); wildcard {
			for _, known := range quotaShareFamilyPrefixes[family] {
				if strings.HasPrefix(prefix, known) || strings.HasPrefix(known, prefix) {
					return true
				}
			}
			continue
		}
		if f := antigravityQuotaFamily(lower); f == "" || f == family {
			return true
		}
	}
	return false
}

func quotaShareGrantLive(g accountGrant, now time.Time) bool {
	return g.RevokedAt == nil && g.ExpiresAt.After(now) && g.QuotaShare != nil
}

// quotaShareReservations returns each recipient's reserved percentage of
// one family's window: the largest share among the recipient's live grants
// that reach the family.
func quotaShareReservations(grants []accountGrant, family, window string, now time.Time) map[string]float64 {
	out := map[string]float64{}
	for _, g := range grants {
		if !quotaShareGrantLive(g, now) || !grantCoversQuotaFamily(g, family) {
			continue
		}
		if percent := g.QuotaShare.limit().percent(window); percent > out[g.RecipientID] {
			out[g.RecipientID] = percent
		}
	}
	return out
}

// checkQuotaShareReservations refuses a set of grants whose reservations
// exceed a whole window of any family.
func checkQuotaShareReservations(provider AccountType, grants []accountGrant, now time.Time) error {
	for _, family := range quotaShareFamilies(provider) {
		for _, window := range quotaShareWindows {
			total := 0.0
			for _, percent := range quotaShareReservations(grants, family, window, now) {
				total += percent
			}
			if total > 100+1e-9 {
				return &policyError{Status: http.StatusConflict, Code: "quota_share_oversubscribed", Message: "Quota shares on this account would reserve more than 100% of a quota window."}
			}
		}
	}
	return nil
}

// quotaMeterReading is the account's current position in one quota window.
type quotaMeterReading struct {
	Key     string
	Family  string
	Window  string
	UsedPct float64 // 0-100
	ResetAt time.Time
	Length  time.Duration
}

func quotaMeterKey(provider AccountType, accountID, family, window string) string {
	return string(provider) + "|" + accountID + "|" + family + "|" + window
}

func quotaWindowName(minutes int, fallback string) (string, time.Duration) {
	switch {
	case minutes >= 24*60:
		return quotaShareWindowWeekly, time.Duration(minutes) * time.Minute
	case minutes > 0:
		return quotaShareWindowFiveHour, time.Duration(minutes) * time.Minute
	case fallback == quotaShareWindowWeekly:
		return fallback, 7 * 24 * time.Hour
	}
	return quotaShareWindowFiveHour, 5 * time.Hour
}

func validQuotaFraction(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1
}

// quotaShareFamily resolves the quota family a model draws from on an
// account, or false when the pool cannot meter it.
func (p *poolState) quotaShareFamily(a *Account, model string) (string, bool) {
	if a.Type != AccountTypeAntigravity {
		return "", true
	}
	family := antigravityQuotaFamily(model)
	if family == "" {
		return "", false
	}
	if family == antigravityQuotaFamilyArgon && p.antigravity != nil {
		// Ultra plans fold Argon into the Gemini bucket.
		if snapshot, ok := p.antigravity.models.AccountSnapshot(a.ID); ok && len(snapshot.QuotaSummary.familyBuckets(family)) == 0 {
			family = antigravityQuotaFamilyGemini
		}
	}
	return family, true
}

// quotaShareReadings reads the windows a family draws from on an account.
func (p *poolState) quotaShareReadings(a *Account, family string) []quotaMeterReading {
	var out []quotaMeterReading
	add := func(window string, length time.Duration, used float64, reset time.Time) {
		if !validQuotaFraction(used) {
			return
		}
		for _, existing := range out {
			if existing.Window == window {
				return
			}
		}
		out = append(out, quotaMeterReading{Key: quotaMeterKey(a.Type, a.ID, family, window), Family: family, Window: window, UsedPct: used * 100, ResetAt: reset, Length: length})
	}
	switch a.Type {
	case AccountTypeCodex, AccountTypeClaude:
		a.mu.Lock()
		snap := a.Usage
		a.mu.Unlock()
		if usagePrimaryWindowAvailable(snap) {
			window, length := quotaWindowName(snap.PrimaryWindowMinutes, quotaShareWindowFiveHour)
			add(window, length, usagePrimaryUsed(snap), snap.PrimaryResetAt)
		}
		if usageSecondaryWindowAvailable(snap) {
			window, length := quotaWindowName(snap.SecondaryWindowMinutes, quotaShareWindowWeekly)
			add(window, length, usageSecondaryUsed(snap), snap.SecondaryResetAt)
		}
	case AccountTypeAntigravity:
		if p.antigravity == nil || family == "" {
			return nil
		}
		snapshot, ok := p.antigravity.models.AccountSnapshot(a.ID)
		if !ok || snapshot.QuotaSummary == nil {
			return nil
		}
		buckets := snapshot.QuotaSummary.familyBuckets(family)
		for _, w := range []struct {
			bucket, name string
			length       time.Duration
		}{{"5h", quotaShareWindowFiveHour, 5 * time.Hour}, {"weekly", quotaShareWindowWeekly, 7 * 24 * time.Hour}} {
			if remaining, reset := antigravityBucketsWindow(buckets, w.bucket); remaining != nil {
				add(w.name, w.length, antigravityUsedFraction(remaining), reset)
			}
		}
	}
	return out
}

// quotaMeterState is the ledger of one account window.
type quotaMeterState struct {
	ResetAt    time.Time          `json:"reset_at,omitempty"`
	UsedPct    float64            `json:"used_pct"`
	ObservedAt time.Time          `json:"observed_at,omitempty"`
	PctPerUnit float64            `json:"pct_per_unit,omitempty"`
	Pending    map[string]float64 `json:"pending,omitempty"`
	Attributed map[string]float64 `json:"attributed,omitempty"`
}

func (st *quotaMeterState) pendingTotal() float64 {
	total := 0.0
	for _, units := range st.Pending {
		total += units
	}
	return total
}

// observe moves the ledger to a new reading, attributing any rise in the
// used percentage to the parties whose traffic is still pending.
func (st *quotaMeterState) observe(r quotaMeterReading, now time.Time) bool {
	if !r.ResetAt.IsZero() && !r.ResetAt.After(now) {
		// The reading describes a window that already ended: the quota has
		// refilled even if upstream has not said so yet.
		if st.UsedPct == 0 && len(st.Attributed) == 0 && st.ResetAt.IsZero() && !st.ObservedAt.IsZero() {
			return false
		}
		st.UsedPct, st.Attributed, st.ResetAt, st.ObservedAt = 0, nil, time.Time{}, now
		return true
	}
	if st.ObservedAt.IsZero() {
		// The first reading is a baseline: usage before it belongs to no
		// party the pool can name.
		st.ResetAt, st.UsedPct, st.ObservedAt = r.ResetAt, r.UsedPct, now
		return true
	}
	rolled := !st.ResetAt.IsZero() && !st.ResetAt.After(now) ||
		!st.ResetAt.IsZero() && !r.ResetAt.IsZero() && r.ResetAt.Sub(st.ResetAt) > r.Length/2 ||
		r.UsedPct+quotaShareRolloverDrop < st.UsedPct
	changed := false
	if rolled {
		st.UsedPct, st.Attributed = 0, nil
		changed = true
	}
	if !r.ResetAt.IsZero() && !r.ResetAt.Equal(st.ResetAt) {
		st.ResetAt = r.ResetAt
		changed = true
	}
	st.ObservedAt = now
	delta := r.UsedPct - st.UsedPct
	if delta <= 0 {
		return changed
	}
	st.UsedPct = r.UsedPct
	total := st.pendingTotal()
	if total <= 0 {
		return true
	}
	if st.Attributed == nil {
		st.Attributed = map[string]float64{}
	}
	for party, units := range st.Pending {
		st.Attributed[party] += delta * units / total
	}
	rate := delta / total
	if st.PctPerUnit <= 0 {
		st.PctPerUnit = rate
	} else {
		st.PctPerUnit += quotaShareRateSmoothing * (rate - st.PctPerUnit)
	}
	st.Pending = nil
	return true
}

func (st *quotaMeterState) partyUsed(party string) float64 {
	return st.Attributed[party] + st.Pending[party]*st.PctPerUnit
}

func (st *quotaMeterState) principalUsed(principal string) float64 {
	used := 0.0
	seen := map[string]bool{}
	for _, parties := range []map[string]float64{st.Attributed, st.Pending} {
		for party := range parties {
			if seen[party] {
				continue
			}
			seen[party] = true
			if p, _ := poolid.Split(party); p == principal {
				used += st.partyUsed(party)
			}
		}
	}
	return used
}

func (st *quotaMeterState) totalUsed() float64 {
	return math.Min(100, st.UsedPct+st.pendingTotal()*st.PctPerUnit)
}

func quotaShareParty(principal, client string) string {
	if principal == "" || client == "" {
		return principal
	}
	return poolid.Join(principal, client)
}

// quotaShareUnits weighs a request by how much quota it plausibly used:
// output costs several times fresh input, and cache reads a fraction.
func quotaShareUnits(ru RequestUsage) float64 {
	cached := math.Max(0, float64(ru.CachedInputTokens))
	input := math.Max(0, float64(ru.InputTokens))
	if ru.InputTokenMode != "exclusive" {
		input = math.Max(0, input-cached)
	}
	units := input + 0.1*cached + 1.25*math.Max(0, float64(ru.CacheCreationTokens)) + 5*math.Max(0, float64(ru.OutputTokens))
	if units <= 0 {
		return 1
	}
	return units
}

type quotaShareLedger struct {
	mu      sync.Mutex
	flushMu sync.Mutex
	db      passportRepository
	meters  map[string]*quotaMeterState
	dirty   map[string]bool
	timer   *time.Timer
}

func loadQuotaShareLedger(db passportRepository, now time.Time) (*quotaShareLedger, error) {
	l := &quotaShareLedger{db: db, meters: map[string]*quotaMeterState{}, dirty: map[string]bool{}}
	stale := []string{}
	err := db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucketAccountQuotaLedger))
		if b == nil {
			return errors.New("account quota ledger unavailable")
		}
		return b.ForEach(func(k, v []byte) error {
			var st quotaMeterState
			if json.Unmarshal(v, &st) != nil {
				stale = append(stale, string(k))
				return nil
			}
			last := st.ResetAt
			if last.IsZero() {
				last = st.ObservedAt
			}
			if last.Add(quotaShareRetention).Before(now) {
				stale = append(stale, string(k))
				return nil
			}
			l.meters[string(k)] = &st
			return nil
		})
	})
	if err != nil || len(stale) == 0 {
		return l, err
	}
	return l, db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucketAccountQuotaLedger))
		for _, k := range stale {
			if err := b.Delete([]byte(k)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (l *quotaShareLedger) meterLocked(key string) *quotaMeterState {
	st := l.meters[key]
	if st == nil {
		st = &quotaMeterState{}
		l.meters[key] = st
	}
	return st
}

func (l *quotaShareLedger) markDirtyLocked(key string) {
	l.dirty[key] = true
	if l.timer == nil {
		l.timer = time.AfterFunc(quotaShareFlushDelay, func() {
			if err := l.flush(); err != nil {
				logger.Warn("account quota ledger flush failed", "error", err)
			}
		})
	}
}

// flush writes changed meters. Flushes are serialized and each snapshots
// the ledger after the previous one finished, so a write never replaces a
// newer state with an older one.
func (l *quotaShareLedger) flush() error {
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.mu.Lock()
	l.timer = nil
	writes := make(map[string][]byte, len(l.dirty))
	for key := range l.dirty {
		raw, err := json.Marshal(l.meters[key])
		if err != nil {
			l.mu.Unlock()
			return err
		}
		writes[key] = raw
	}
	l.dirty = map[string]bool{}
	l.mu.Unlock()
	if len(writes) == 0 {
		return nil
	}
	err := l.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucketAccountQuotaLedger))
		if b == nil {
			return errors.New("account quota ledger unavailable")
		}
		for key, raw := range writes {
			if err := b.Put([]byte(key), raw); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// Keep the meters dirty for the next change's flush rather than
		// retrying a failing store on a timer.
		l.mu.Lock()
		for key := range writes {
			l.dirty[key] = true
		}
		l.mu.Unlock()
	}
	return err
}

func (l *quotaShareLedger) observe(readings []quotaMeterReading, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range readings {
		if l.meterLocked(r.Key).observe(r, now) {
			l.markDirtyLocked(r.Key)
		}
	}
}

// record queues a party's traffic on every window it drew from, then reads
// the windows again: a provider that reports usage with the response has
// already counted this request.
func (l *quotaShareLedger) record(readings []quotaMeterReading, party string, units float64, now time.Time) {
	if units <= 0 || math.IsNaN(units) || math.IsInf(units, 0) {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range readings {
		st := l.meterLocked(r.Key)
		if st.ObservedAt.IsZero() {
			st.observe(r, now)
		}
		if st.Pending == nil {
			st.Pending = map[string]float64{}
		}
		st.Pending[party] += units
		st.observe(r, now)
		l.markDirtyLocked(r.Key)
	}
}

// snapshot copies the meter so callers can read it without the lock.
func (l *quotaShareLedger) snapshot(key string) quotaMeterState {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.meters[key]
	if st == nil {
		return quotaMeterState{}
	}
	out := *st
	out.Pending = make(map[string]float64, len(st.Pending))
	for k, v := range st.Pending {
		out.Pending[k] = v
	}
	out.Attributed = make(map[string]float64, len(st.Attributed))
	for k, v := range st.Attributed {
		out.Attributed[k] = v
	}
	return out
}

func (p *PassportStore) liveQuotaShareGrants(provider AccountType, accountID string, now time.Time) ([]accountGrant, error) {
	var out []accountGrant
	err := p.db.View(func(tx *bbolt.Tx) error {
		grants, err := accountGrantsByResource(tx, provider, accountID, "")
		for _, g := range grants {
			if quotaShareGrantLive(g, now) {
				out = append(out, g)
			}
		}
		return err
	})
	return out, err
}

// quotaShareDecision says whether a party may draw from an account now.
type quotaShareDecision struct {
	Blocked bool
	ResetAt time.Time
}

// quotaShareCheck decides whether identity's next request for model may
// use account a. A recipient with a share is held to it; everyone else
// (the owner, operators, recipients without a share) is held to the part
// of the window that no share reserves.
func (p *poolState) quotaShareCheck(identity string, a *Account, model string, now time.Time) quotaShareDecision {
	auth := p.accountAuthority
	if auth == nil || auth.quotaShares == nil || a == nil || !quotaShareProviderSupported(a.Type) {
		return quotaShareDecision{}
	}
	family, ok := p.quotaShareFamily(a, model)
	if !ok {
		return quotaShareDecision{}
	}
	grants, err := auth.liveQuotaShareGrants(a.Type, a.ID, now)
	if err != nil || len(grants) == 0 {
		return quotaShareDecision{}
	}
	readings := p.quotaShareReadings(a, family)
	if len(readings) == 0 {
		return quotaShareDecision{}
	}
	auth.quotaShares.observe(readings, now)
	actor := auth.accountActor(identity)
	_, client := poolid.Split(identity)
	own, err := auth.accountGrantForUse(identity, a, model)
	if err != nil {
		return quotaShareDecision{}
	}
	var decision quotaShareDecision
	block := func(r quotaMeterReading) {
		decision.Blocked = true
		if r.ResetAt.After(decision.ResetAt) {
			decision.ResetAt = r.ResetAt
		}
	}
	for _, r := range readings {
		st := auth.quotaShares.snapshot(r.Key)
		if own != nil && own.QuotaShare != nil {
			if limit, ok := own.QuotaShare.Clients[client]; ok && client != "" {
				if cap := limit.percent(r.Window); cap > 0 && st.partyUsed(quotaShareParty(actor, client)) >= cap {
					block(r)
					continue
				}
			}
			if cap := own.QuotaShare.limit().percent(r.Window); cap > 0 {
				if st.principalUsed(actor) >= cap {
					block(r)
				}
				continue
			}
		}
		reserved, held := 0.0, 0.0
		for recipient, percent := range quotaShareReservations(grants, r.Family, r.Window, now) {
			if recipient == actor {
				continue
			}
			reserved += percent
			held += math.Min(st.principalUsed(recipient), percent)
		}
		if reserved > 0 && st.totalUsed()-held >= 100-reserved {
			block(r)
		}
	}
	return decision
}

// recordQuotaShareUsage attributes a finished request to its party on
// every window the request drew from.
func (p *poolState) recordQuotaShareUsage(a *Account, ru RequestUsage, now time.Time) {
	if p == nil || p.accountAuthority == nil || p.accountAuthority.quotaShares == nil || a == nil || !quotaShareProviderSupported(a.Type) {
		return
	}
	family, ok := p.quotaShareFamily(a, ru.Model)
	if !ok {
		return
	}
	readings := p.quotaShareReadings(a, family)
	if len(readings) == 0 {
		return
	}
	principal := ru.UserID
	if actor := p.accountAuthority.accountActor(quotaShareParty(ru.UserID, ru.ClientCredentialID)); actor != "" {
		principal = actor
	}
	p.accountAuthority.quotaShares.record(readings, quotaShareParty(principal, ru.ClientCredentialID), quotaShareUnits(ru), now)
}

func quotaShareExhaustedError(reset time.Time, now time.Time) *policyError {
	err := &policyError{Status: http.StatusTooManyRequests, Code: "account_quota_share_exhausted", Message: "Your share of the quota on every account available to you is used up for the current window."}
	if reset.After(now) {
		err.RetryAfter = reset.Sub(now)
		err.Message += " It refills at " + reset.UTC().Format(time.RFC3339) + "."
	}
	return err
}
