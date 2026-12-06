package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	zaiTokenRequestTimeout   = 15 * time.Second
	zaiTokenExchangeTimeout  = 45 * time.Second
	zaiTokenRefreshLead      = 120 * time.Second
	zaiTokenRefreshJitter    = 60 * time.Second
	zaiTokenDeferredRetry    = 5 * time.Second
	zaiBusinessUnknownTTL    = 5 * time.Minute
	zaiTokenMaxRetryWait     = time.Second
	zaiTokenMinRetryWait     = 250 * time.Millisecond
	zaiProjectTokenClient    = "codex-pool"
	zaiProjectTokenClientVer = "1.0.0"
)

type zaiTokenLocation struct {
	OrganizationID string
	ProjectID      string
	APIKeyID       string
}

func (l zaiTokenLocation) complete() bool {
	return l.OrganizationID != "" && l.ProjectID != "" && l.APIKeyID != ""
}

type zaiProjectToken struct {
	Token     string
	ExpiresAt time.Time
	RenewAt   time.Time
	Location  zaiTokenLocation
}

type zaiTokenError struct {
	code       string
	status     int
	transient  bool
	retryAfter time.Duration
}

func (e *zaiTokenError) Error() string { return "Z.ai project token: " + e.code }

func zaiTokenFailure(code string) *zaiTokenError { return &zaiTokenError{code: code} }

func zaiTokenRejected(err error) bool {
	var failure *zaiTokenError
	if !errors.As(err, &failure) {
		return false
	}
	return failure.status == http.StatusUnauthorized || failure.status == http.StatusForbidden ||
		failure.code == "token_disabled" || failure.code == "login_failed"
}

type zaiTimedToken struct {
	token     string
	expiresAt time.Time
	refreshAt time.Time
	retryAt   time.Time
}

func (t *zaiTimedToken) fresh(now time.Time) bool {
	if t == nil || (!t.expiresAt.IsZero() && !now.Before(t.expiresAt)) {
		return false
	}
	if !t.retryAt.IsZero() {
		return now.Before(t.retryAt)
	}
	return now.Before(t.refreshAt)
}

func (t *zaiTimedToken) renewAt() time.Time {
	if !t.retryAt.IsZero() {
		return t.retryAt
	}
	return t.refreshAt
}

func (t *zaiTimedToken) issued(location zaiTokenLocation) zaiProjectToken {
	return zaiProjectToken{Token: t.token, ExpiresAt: t.expiresAt, RenewAt: t.renewAt(), Location: location}
}

func (t *zaiTimedToken) usable(now time.Time) bool {
	return t != nil && !t.expiresAt.IsZero() && now.Before(t.expiresAt)
}

type zaiTokenAccount struct {
	oauth    string
	business *zaiTimedToken
	pat      *zaiTimedToken
	location zaiTokenLocation
}

type zaiProjectTokens struct {
	apiOrigin     string
	transport     http.RoundTripper
	clientType    string
	clientVersion string
	now           func() time.Time
	sleep         func(context.Context, time.Duration) error
	jitter        func(time.Duration) time.Duration

	mu       sync.Mutex
	accounts map[string]*zaiTokenAccount
	flight   singleflight.Group
}

func newZAIProjectTokens(apiOrigin string, transport http.RoundTripper) *zaiProjectTokens {
	return &zaiProjectTokens{
		apiOrigin:     strings.TrimRight(apiOrigin, "/"),
		transport:     transport,
		clientType:    zaiProjectTokenClient,
		clientVersion: zaiProjectTokenClientVer,
		now:           time.Now,
		sleep: func(ctx context.Context, d time.Duration) error {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
		jitter: func(limit time.Duration) time.Duration {
			if limit <= 0 {
				return 0
			}
			return rand.N(limit)
		},
		accounts: make(map[string]*zaiTokenAccount),
	}
}

func (c *zaiProjectTokens) Resolve(ctx context.Context, accountKey, oauthToken string, hint zaiTokenLocation) (zaiProjectToken, error) {
	oauthToken = strings.TrimSpace(oauthToken)
	if accountKey == "" || oauthToken == "" {
		return zaiProjectToken{}, zaiTokenFailure("login_required")
	}
	if token, ok := c.cached(accountKey, oauthToken, hint); ok {
		return token, nil
	}
	result := c.flight.DoChan(accountKey, func() (any, error) {
		exchange, cancel := context.WithTimeout(context.WithoutCancel(ctx), zaiTokenExchangeTimeout)
		defer cancel()
		return c.issue(exchange, accountKey, oauthToken)
	})
	select {
	case <-ctx.Done():
		return zaiProjectToken{}, ctx.Err()
	case outcome := <-result:
		if outcome.Err != nil {
			return zaiProjectToken{}, outcome.Err
		}
		return outcome.Val.(zaiProjectToken), nil
	}
}

func (c *zaiProjectTokens) Invalidate(accountKey, token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if account := c.accounts[accountKey]; account != nil && account.pat != nil && account.pat.token == token {
		account.pat = nil
	}
}

func (c *zaiProjectTokens) Forget(accountKey string) {
	c.mu.Lock()
	delete(c.accounts, accountKey)
	c.mu.Unlock()
}

func (c *zaiProjectTokens) account(accountKey, oauthToken string, hint zaiTokenLocation) *zaiTokenAccount {
	account := c.accounts[accountKey]
	if account == nil || account.oauth != oauthToken {
		account = &zaiTokenAccount{oauth: oauthToken}
		c.accounts[accountKey] = account
	}
	if !account.location.complete() && hint.complete() {
		account.location = hint
	}
	return account
}

func (c *zaiProjectTokens) cached(accountKey, oauthToken string, hint zaiTokenLocation) (zaiProjectToken, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	account := c.account(accountKey, oauthToken, hint)
	if !account.pat.fresh(c.now()) {
		return zaiProjectToken{}, false
	}
	return account.pat.issued(account.location), true
}

func (c *zaiProjectTokens) current(accountKey string, account *zaiTokenAccount) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.accounts[accountKey] == account
}

func (c *zaiProjectTokens) issue(ctx context.Context, accountKey, oauthToken string) (zaiProjectToken, error) {
	c.mu.Lock()
	account := c.account(accountKey, oauthToken, zaiTokenLocation{})
	if account.pat.fresh(c.now()) {
		token := account.pat.issued(account.location)
		c.mu.Unlock()
		return token, nil
	}
	c.mu.Unlock()

	for attempt := 0; ; attempt++ {
		business, err := c.businessToken(ctx, account)
		if err != nil {
			return zaiProjectToken{}, err
		}
		token, err := c.issueWith(ctx, accountKey, account, business)
		var failure *zaiTokenError
		if attempt == 0 && errors.As(err, &failure) && failure.code == "business_rejected" {
			c.mu.Lock()
			if account.business != nil && account.business.token == business {
				account.business = nil
			}
			c.mu.Unlock()
			continue
		}
		if err != nil && errors.As(err, &failure) && failure.code == "business_rejected" {
			err = &zaiTokenError{code: "http_401", status: http.StatusUnauthorized}
		}
		return token, err
	}
}

func (c *zaiProjectTokens) businessToken(ctx context.Context, account *zaiTokenAccount) (string, error) {
	c.mu.Lock()
	cached := account.business
	c.mu.Unlock()
	now := c.now()
	if cached.fresh(now) {
		return cached.token, nil
	}
	started := now
	var answer struct {
		AccessToken      string   `json:"access_token"`
		AccessTokenCamel string   `json:"accessToken"`
		ExpiresIn        *float64 `json:"expires_in"`
		ExpiresInCamel   *float64 `json:"expiresIn"`
	}
	err := c.call(ctx, http.MethodPost, c.apiOrigin+"/api/auth/z/login", "", map[string]string{"token": account.oauth}, &answer)
	if err != nil {
		var failure *zaiTokenError
		if errors.As(err, &failure) && failure.transient && cached.usable(c.now()) {
			c.mu.Lock()
			if account.business == cached {
				cached.retryAt = c.now().Add(zaiTokenDeferredRetry)
			}
			c.mu.Unlock()
			return cached.token, nil
		}
		if errors.As(err, &failure) && (failure.status == http.StatusUnauthorized || failure.status == http.StatusForbidden || strings.HasPrefix(failure.code, "business_")) {
			failure.code = "login_failed"
		}
		return "", err
	}
	token := firstNonEmpty(answer.AccessToken, answer.AccessTokenCamel)
	if token == "" {
		return "", zaiTokenFailure("invalid_response")
	}
	var deadlines []time.Time
	if exp, ok := zaiJWTExpiry(token); ok {
		deadlines = append(deadlines, exp)
	}
	for _, ttl := range []*float64{answer.ExpiresIn, answer.ExpiresInCamel} {
		if ttl != nil && *ttl > 0 {
			deadlines = append(deadlines, started.Add(time.Duration(*ttl*float64(time.Second))))
			break
		}
	}
	timed := &zaiTimedToken{token: token}
	cacheUntil := started.Add(zaiBusinessUnknownTTL)
	if len(deadlines) > 0 {
		timed.expiresAt = deadlines[0]
		for _, d := range deadlines[1:] {
			if d.Before(timed.expiresAt) {
				timed.expiresAt = d
			}
		}
		cacheUntil = timed.expiresAt
	}
	if !cacheUntil.After(c.now()) {
		return "", zaiTokenFailure("invalid_response")
	}
	timed.refreshAt = renewalTime(started, cacheUntil, 0)
	c.mu.Lock()
	account.business = timed
	c.mu.Unlock()
	return token, nil
}

func renewalTime(issuedAt, expiresAt time.Time, jitter time.Duration) time.Time {
	lead := zaiTokenRefreshLead + jitter
	if half := expiresAt.Sub(issuedAt) / 2; lead > half {
		lead = half
	}
	return expiresAt.Add(-lead)
}

func (c *zaiProjectTokens) issueWith(ctx context.Context, accountKey string, account *zaiTokenAccount, business string) (zaiProjectToken, error) {
	c.mu.Lock()
	location := account.location
	previous := account.pat
	c.mu.Unlock()
	if !location.complete() {
		var err error
		if location, err = c.locate(ctx, business); err != nil {
			return zaiProjectToken{}, err
		}
		c.mu.Lock()
		account.location = location
		c.mu.Unlock()
	}

	target := c.keysURL(location) + "/" + url.PathEscape(location.APIKeyID) + "/access_tokens"
	body := map[string]string{"clientType": c.clientType, "clientVersion": c.clientVersion}
	var answer struct {
		Enable      *bool    `json:"enable"`
		AccessToken string   `json:"accessToken"`
		TokenType   string   `json:"tokenType"`
		ExpiresIn   *float64 `json:"expiresIn"`
		ExpiresAt   *float64 `json:"expiresAt"`
	}
	started := c.now()
	var err error
	for attempt := 1; ; attempt++ {
		err = c.call(ctx, http.MethodPost, target, "Bearer "+business, body, &answer)
		var failure *zaiTokenError
		if err == nil || attempt >= 2 || !errors.As(err, &failure) || !failure.transient {
			break
		}
		if previous.usable(c.now()) {
			break
		}
		wait := zaiTokenMinRetryWait + c.jitter(zaiTokenMaxRetryWait-zaiTokenMinRetryWait)
		if failure.retryAfter > zaiTokenMaxRetryWait {
			break
		}
		if failure.retryAfter > wait {
			wait = failure.retryAfter
		}
		if c.sleep(ctx, wait) != nil || !c.current(accountKey, account) {
			break
		}
	}
	if err != nil {
		err = zaiBusinessRefusal(err)
		var failure *zaiTokenError
		errors.As(err, &failure)
		switch {
		case failure != nil && failure.transient && previous.usable(c.now()):
			c.mu.Lock()
			if account.pat == previous {
				previous.retryAt = c.now().Add(zaiTokenDeferredRetry)
			}
			token := previous.issued(location)
			c.mu.Unlock()
			return token, nil
		case failure != nil && failure.status == http.StatusNotFound:
			c.mu.Lock()
			account.location = zaiTokenLocation{}
			c.mu.Unlock()
		}
		return zaiProjectToken{}, err
	}

	if answer.Enable != nil && !*answer.Enable {
		return zaiProjectToken{}, zaiTokenFailure("token_disabled")
	}
	token := strings.TrimSpace(answer.AccessToken)
	if token == "" || !strings.EqualFold(strings.TrimSpace(answer.TokenType), "Bearer") ||
		answer.ExpiresIn == nil || *answer.ExpiresIn <= 0 || answer.ExpiresAt == nil || *answer.ExpiresAt <= 0 {
		return zaiProjectToken{}, zaiTokenFailure("invalid_response")
	}
	expiresAt := time.Unix(int64(*answer.ExpiresAt), 0)
	if fromStart := started.Add(time.Duration(*answer.ExpiresIn * float64(time.Second))); fromStart.Before(expiresAt) {
		expiresAt = fromStart
	}
	if !expiresAt.After(c.now()) {
		return zaiProjectToken{}, zaiTokenFailure("invalid_response")
	}
	if !c.current(accountKey, account) {
		return zaiProjectToken{}, zaiTokenFailure("scope_invalidated")
	}
	timed := &zaiTimedToken{token: token, expiresAt: expiresAt, refreshAt: renewalTime(started, expiresAt, c.jitter(zaiTokenRefreshJitter))}
	c.mu.Lock()
	account.pat = timed
	c.mu.Unlock()
	return timed.issued(location), nil
}

func (c *zaiProjectTokens) keysURL(location zaiTokenLocation) string {
	return c.apiOrigin + "/api/biz/v1/organization/" + url.PathEscape(location.OrganizationID) +
		"/projects/" + url.PathEscape(location.ProjectID) + "/api_keys"
}

func (c *zaiProjectTokens) locate(ctx context.Context, business string) (zaiTokenLocation, error) {
	var customer struct {
		Organizations []zaiCustomerOrganization `json:"organizations"`
	}
	customerURL := c.apiOrigin + "/api/biz/customer/getCustomerInfo"
	err := c.call(ctx, http.MethodGet, customerURL, business, nil, &customer)
	if zaiTokenStatus(err) == http.StatusUnauthorized {
		err = c.call(ctx, http.MethodGet, customerURL, "Bearer "+business, nil, &customer)
	}
	if err != nil {
		return zaiTokenLocation{}, zaiBusinessRefusal(err)
	}
	organizationID, projectID, ok := zaiPersonalProject(customer.Organizations)
	if !ok {
		return zaiTokenLocation{}, zaiTokenFailure("no_personal_project")
	}
	location := zaiTokenLocation{OrganizationID: organizationID, ProjectID: projectID}
	keysURL := c.keysURL(location)
	var keys []struct {
		Name   string `json:"name"`
		APIKey string `json:"apiKey"`
	}
	if err := c.call(ctx, http.MethodGet, keysURL, "Bearer "+business, nil, &keys); err != nil {
		return zaiTokenLocation{}, zaiBusinessRefusal(err)
	}
	named := false
	for _, key := range keys {
		if key.Name != zaiKeyName {
			continue
		}
		if named || strings.TrimSpace(key.APIKey) == "" {
			return zaiTokenLocation{}, zaiTokenFailure("ambiguous_key")
		}
		named = true
		location.APIKeyID = strings.TrimSpace(key.APIKey)
	}
	if !named {
		var created struct {
			APIKey string `json:"apiKey"`
		}
		err := c.call(ctx, http.MethodPost, keysURL, "Bearer "+business, map[string]any{"name": zaiKeyName, "usageScene": zaiCodingPlanUsageScene}, &created)
		if err != nil {
			return zaiTokenLocation{}, zaiBusinessRefusal(err)
		}
		if location.APIKeyID = strings.TrimSpace(created.APIKey); location.APIKeyID == "" {
			return zaiTokenLocation{}, zaiTokenFailure("invalid_response")
		}
	}
	return location, nil
}

func zaiBusinessRefusal(err error) error {
	if zaiTokenStatus(err) == http.StatusUnauthorized {
		return &zaiTokenError{code: "business_rejected", status: http.StatusUnauthorized}
	}
	return err
}

func zaiTokenStatus(err error) int {
	var failure *zaiTokenError
	if errors.As(err, &failure) {
		return failure.status
	}
	return 0
}

func (c *zaiProjectTokens) call(ctx context.Context, method, target, authorization string, body, output any) error {
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return zaiTokenFailure("request_failed")
		}
		content = bytes.NewReader(encoded)
	}
	ctx, cancel := context.WithTimeout(ctx, zaiTokenRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, content)
	if err != nil {
		return zaiTokenFailure("request_failed")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if c.transport == nil {
		return zaiTokenFailure("request_failed")
	}
	client := &http.Client{Transport: c.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return &zaiTokenError{code: "timeout", transient: true}
		}
		if errors.Is(err, context.Canceled) {
			return zaiTokenFailure("cancelled")
		}
		return &zaiTokenError{code: "network_error", transient: true}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		failure := &zaiTokenError{code: "http_" + strconv.Itoa(resp.StatusCode), status: resp.StatusCode}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			failure.transient = true
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			failure.retryAfter = zaiRetryAfter(resp.Header.Get("Retry-After"), c.now())
		}
		return failure
	}
	var envelope zaiEnvelope
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope); err != nil {
		return zaiTokenFailure("invalid_response")
	}
	if code := zaiCodeString(envelope.Code); (code != "0" && code != "200") || (envelope.Success != nil && !*envelope.Success) {
		if code == "" {
			code = "unknown"
		}
		return zaiTokenFailure("business_" + code)
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" || json.Unmarshal(envelope.Data, output) != nil {
		return zaiTokenFailure("invalid_response")
	}
	return nil
}

func zaiRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds * float64(time.Second))
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

func zaiJWTExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp json.Number `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == "" {
		return time.Time{}, false
	}
	seconds, err := claims.Exp.Float64()
	if err != nil || seconds <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(seconds), 0), true
}
