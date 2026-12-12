package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"codex-pool-proxy/internal/codexrequest"
	"codex-pool-proxy/internal/effortcap"
	"codex-pool-proxy/internal/errclass"
	"codex-pool-proxy/internal/hostedmcp"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/requestjson"
	"codex-pool-proxy/internal/requestlog"
	"codex-pool-proxy/internal/routing"
	"codex-pool-proxy/internal/wslifecycle"
	"github.com/coder/websocket"
)

// codexCyberSwapOptions configures the cyber-aware Codex websocket relay.
type codexCyberSwapOptions struct {
	ReqID                       string
	Runtime                     requestlog.Runtime
	RequestPath                 string
	Provider                    ProviderDriver
	InitialAccount              *Account
	InitialContextAccount       *Account
	InitialOutURL               *url.URL
	InitialUpstreamHeaders      http.Header
	ConversationID              string
	RoutingProfile              RoutingProfile
	RequiredPlan                string
	ClientIP                    string
	UserID                      string
	OriginID                    string
	IdleTimeout                 time.Duration
	DownstreamHeartbeatInterval time.Duration
	ReadLimit                   int64
	CompressionEnabled          bool
	UpstreamCompressionEnabled  bool
	ClientSentTurnMetadata      bool
	LogLabel                    string

	PrepareAccount func(next *Account) (func(bool), error)
}

func (o codexCyberSwapOptions) upstreamCompressionEnabled() bool {
	return o.CompressionEnabled || o.UpstreamCompressionEnabled
}

// codexCyberSwapResult tells the caller how the relay finished.
type codexCyberSwapResult struct {
	statusCode   int
	err          error
	termination  wslifecycle.Termination
	swapped      bool
	finalAccount *Account
	// handedOff reports that the relay asked the client to reconnect so
	// the conversation continues on another account.
	handedOff bool
}

// swapPendingErr is returned from the upstream pump on a cyber_policy
// hit or a quota-exhaustion error. next is the swap target, or nil when
// no candidate was available; frame is the original upstream payload,
// forwarded to the client when the swap is skipped or fails so the user
// sees the real upstream error instead of a fabricated message. quota
// marks a retry swap to any eligible account (exhausted quota or a model
// at capacity) as opposed to the one-shot cyber_policy swap.
type swapPendingErr struct {
	next           *Account
	frame          []byte
	conversationID string
	quota          bool
	// delay is how long to wait before dialing next.
	delay time.Duration
}

func (e *swapPendingErr) Error() string {
	if e == nil || e.next == nil {
		return "cyber swap pending"
	}
	return "cyber swap pending: " + e.next.ID
}

// reconnectPendingErr ends the relay so the client reconnects. It is used
// when a turn must leave its account but the relay cannot replay it: a
// fresh connection carries no previous response, so Codex resends its
// complete input there, and the conversation is pinned to next.
type reconnectPendingErr struct {
	next           *Account
	conversationID string
	reason         string
}

func (e *reconnectPendingErr) Error() string {
	return "websocket handoff: " + e.reason
}

type wsFrame struct {
	msgType websocket.MessageType
	data    []byte
	err     error
}

// relayCodexWithCyberSwap runs the Codex websocket relay with universal
// cyber_policy suppression. On a non-cyber account the first cyber_policy
// frame triggers a one-shot hot-swap to a cyber_access account: the new
// upstream is dialed, the buffered response.create is replayed, and the
// stream continues against the new account. The client never sees a
// cyber_policy frame on any path.
func (h *proxyHandler) relayCodexWithCyberSwap(
	w http.ResponseWriter,
	clientReq *http.Request,
	opts codexCyberSwapOptions,
) codexCyberSwapResult {
	ctx := clientReq.Context()

	upstreamConn, upstreamResp, subprotocols, err := dialUpstreamWebSocketWithClient(ctx, opts.InitialOutURL, opts.InitialUpstreamHeaders, clientReq.Header, opts.ReadLimit, opts.upstreamCompressionEnabled(), h.codexWebSocketClient(opts.InitialAccount))
	if err != nil {
		// A rejected account credential is recoverable: refresh and redial the
		// same account once, then fall over to another eligible account
		// before giving up. Exhausting the pool is reported as a retryable
		// upstream condition, never as a client credential failure.
		excluded := map[string]bool{opts.InitialAccount.ID: true}
		for attempt := 0; err != nil && upstreamResp != nil && upstreamResp.StatusCode == http.StatusUnauthorized; attempt++ {
			if h.retryPoolAuth(ctx, opts.InitialAccount) {
				_ = upstreamResp.Body.Close()
				upstreamConn, upstreamResp, opts.InitialContextAccount, err = h.dialSwappedUpstream(ctx, opts, opts.InitialAccount, subprotocols)
				if err == nil || upstreamResp == nil || upstreamResp.StatusCode != http.StatusUnauthorized {
					break
				}
			}
			h.applyWebSocketStatusEffects(opts.ReqID, opts.InitialAccount, opts.UserID, "", false, false, http.StatusUnauthorized)
			if attempt+1 >= h.cfg.maxAttempts {
				break
			}
			next := h.pool.selectRoute(routing.Request{
				UserID: opts.UserID, ConversationID: opts.ConversationID, Exclude: excluded,
				Provider: string(AccountTypeCodex), RequiredPlan: opts.RequiredPlan, ClientIP: opts.ClientIP,
				Profile: string(RoutingLegacy),
			}).Account
			if next == nil {
				break
			}
			_ = upstreamResp.Body.Close()
			excluded[next.ID] = true
			finish := func(bool) {}
			if opts.PrepareAccount != nil {
				finish, err = opts.PrepareAccount(next)
				if err != nil {
					respondPolicyError(w, err)
					return codexCyberSwapResult{err: err}
				}
			}
			opts.InitialAccount = next
			upstreamConn, upstreamResp, opts.InitialContextAccount, err = h.dialSwappedUpstream(ctx, opts, next, subprotocols)
			finish(err == nil)
		}
		if err != nil {
			if upstreamResp != nil {
				if upstreamTokenRevoked(upstreamResp) {
					h.pool.disableAccountPermanently(opts.InitialAccount, opts.ReqID, "upstream token revoked")
				}
				// Withhold the upstream 401: a websocket upgrade rejected for
				// account reasons must not read as a pool credential failure.
				if upstreamResp.StatusCode == http.StatusUnauthorized {
					_ = upstreamResp.Body.Close()
					logger.WarnContext(ctx, "upstream authentication unavailable", "account", opts.InitialAccount.ID, "path", "websocket")
					writeUpstreamAuthError(w)
					return codexCyberSwapResult{statusCode: http.StatusServiceUnavailable, finalAccount: opts.InitialAccount}
				}
				status := writeWebSocketRejection(w, upstreamResp)
				return codexCyberSwapResult{statusCode: status, finalAccount: opts.InitialAccount}
			}
			http.Error(w, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)
			return codexCyberSwapResult{err: err, finalAccount: opts.InitialAccount}
		}
	}
	captureCodexResponseState(h.pool.antigravity, opts.InitialAccount, upstreamResp, opts.ReqID)
	forwardCodexWebSocketUpgradeHeaders(w.Header(), upstreamResp.Header, opts.ReadLimit)
	h.noteCodexTurnState(opts.UserID, opts.ConversationID, opts.InitialAccount, upstreamResp.Header.Get(codexTurnStateHeader))

	acceptOpts := &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	}
	if opts.CompressionEnabled {
		acceptOpts.CompressionMode = websocket.CompressionNoContextTakeover
	}
	if subprotocol := upstreamConn.Subprotocol(); subprotocol != "" {
		acceptOpts.Subprotocols = []string{subprotocol}
	}
	clientConn, err := websocket.Accept(w, clientReq, acceptOpts)
	if err != nil {
		upstreamConn.CloseNow()
		return codexCyberSwapResult{err: fmt.Errorf("accept client WS: %w", err), finalAccount: opts.InitialAccount}
	}
	clientConn.SetReadLimit(opts.ReadLimit)
	registry := h.webSocketRegistry()
	session := registry.Register(clientConn)
	defer registry.Unregister(session)

	logger.InfoContext(ctx, "websocket relay connected", "relay", opts.LogLabel, "host", opts.InitialOutURL.Host, "cyber_aware", true)

	// Long-lived relay context. The reader goroutines bind to this so
	// they survive across swap rounds; per-round writers/inspectors are
	// gated by a per-round context derived from it.
	relayCtx, relayCancel := context.WithCancel(ctx)
	defer relayCancel()

	state := &codexRelayState{
		credentialRequest:    clientReq,
		policyAdmission:      policyAdmissionFromRequest(clientReq),
		h:                    h,
		opts:                 opts,
		owner:                opts.UserID,
		ctx:                  relayCtx,
		clientConn:           clientConn,
		clientWriter:         &webSocketWriter{conn: clientConn},
		upstreamConn:         upstreamConn,
		activeAccount:        opts.InitialAccount,
		contextAccount:       opts.InitialContextAccount,
		subprotocols:         subprotocols,
		clientCh:             startWebSocketReader(relayCtx, clientConn),
		upstreamCh:           startWebSocketReader(relayCtx, upstreamConn),
		session:              session,
		activeConversationID: opts.ConversationID,
		// Already on a cyber account — no further swap is meaningful.
		swapDone: opts.InitialAccount.codex.CyberAccess,
	}
	defer state.closeAll()

	statusCode, relayErr := state.run()
	var termination wslifecycle.Termination
	var reconnect *reconnectPendingErr
	if errors.As(relayErr, &reconnect) {
		// A requested reconnect is neither an account nor a tunnel failure.
		termination = wslifecycle.Termination{Side: "relay", Code: websocket.StatusServiceRestart, Outcome: "handoff", Reason: reconnect.reason + "; reconnect to continue"}
		relayErr = nil
		state.handedOff = true
	} else {
		termination = wslifecycle.NormalizeCompleted(wslifecycle.Classify(relayErr), session)
	}
	state.closePeer(termination)
	return state.result(statusCode, relayErr, termination)
}

type codexRelayTurn struct {
	grantAdmission *policyAdmission
	request        []byte
	model          string
	conversationID string
	account        *Account
	responseID     string
	assistantText  strings.Builder

	// continues is the previous_response_id the request chains from.
	continues string
	// input is the complete input the request resolves to upstream;
	// inputKnown is false when the pool cannot reconstruct it.
	input      []json.RawMessage
	inputBytes int
	inputKnown bool
	// output holds the response's output items in input form;
	// outputUnknown marks output the chain could not retain.
	output        []codexOutputItem
	outputBytes   int
	outputUnknown bool
	// outputForwarded marks response output already sent to the client;
	// replaying the turn elsewhere would duplicate it.
	outputForwarded bool
	// overloadedAccounts lists the accounts whose upstream refused this
	// turn for lack of model capacity, so a retry never lands on them again.
	overloadedAccounts []string
}

type codexRelayState struct {
	credentialRequest *http.Request
	owner             string
	// Both pumps transition turns under this lock; response IDs bind to the
	// request snapshot, never to the most recently received client frame.
	turnMu sync.Mutex
	turns  []*codexRelayTurn
	h      *proxyHandler
	opts   codexCyberSwapOptions
	ctx    context.Context

	clientConn     *websocket.Conn
	clientWriter   *webSocketWriter
	upstreamConn   *websocket.Conn
	activeAccount  *Account
	contextAccount *Account
	subprotocols   []string

	clientCh   <-chan wsFrame
	upstreamCh <-chan wsFrame
	session    *wslifecycle.Session
	// clientHeartbeatErr spans the relay, not a round: the client socket
	// survives swaps, and a ping cancelled mid-write would close it.
	clientHeartbeatErr <-chan error

	// swapDone covers both "we already swapped" and "we tried and gave
	// up" — once true, no further swap attempts.
	swapDone bool

	activeConversationID string
	recordedResponses    map[string]struct{}
	// history is the complete input behind the latest completed response,
	// so a swap can replay a request that chains from it.
	history *codexInputHistory
	// bridgedResponses are response IDs the provider bridge served; the
	// Codex upstream never minted them.
	bridgedResponses map[string]struct{}
	// activity is the current round's idle-timer signal, so bridged turns
	// that bypass the frame pumps still keep the relay alive.
	activity        chan<- struct{}
	handedOff       bool
	clientClosing   bool
	upstreamClosing bool
	// policyAdmission is the admission of the upgrade request. It counted
	// the socket's first turn; every later turn is counted against it.
	policyAdmission *policyAdmission
	turnsStarted    int
}

func (s *codexRelayState) run() (int, error) {
	var stopClientHeartbeat func()
	s.clientHeartbeatErr, stopClientHeartbeat = wslifecycle.StartHeartbeat(s.ctx, s.clientWriter, s.opts.DownstreamHeartbeatInterval, "client")
	defer stopClientHeartbeat()
	for {
		err := s.relayOnce()
		if err == nil {
			return 101, nil
		}
		var reconnect *reconnectPendingErr
		if errors.As(err, &reconnect) {
			s.pinHandOff(reconnect)
			return 101, err
		}
		var swap *swapPendingErr
		if errors.As(err, &swap) {
			if swap.next != nil {
				if swap.delay > 0 {
					// Client heartbeats run for the whole relay, so the
					// client socket stays open while the turn waits; a
					// client that goes away ends the wait without a replay.
					wait := time.NewTimer(swap.delay)
					select {
					case <-s.ctx.Done():
						wait.Stop()
						return 101, s.ctx.Err()
					case err := <-s.clientHeartbeatErr:
						wait.Stop()
						return 101, err
					case <-wait.C:
					}
				}
				if doErr := s.doSwap(swap.next); doErr != nil {
					var blocked *policyError
					if errors.As(doErr, &blocked) {
						return 101, doErr
					}
					if isContextError(doErr) {
						if err := s.writeContextError(doErr); err != nil {
							return http.StatusSwitchingProtocols, err
						}
						continue
					}
					if errors.Is(doErr, errCodexReplayUnavailable) {
						logger.InfoContext(s.ctx, "swap needs a chain the pool cannot replay; asking the client to reconnect", "next_account", swap.next.ID)
						reconnect := &reconnectPendingErr{next: swap.next, conversationID: swap.conversationID, reason: "account changed"}
						s.pinHandOff(reconnect)
						return 101, reconnect
					}
					if len(swap.frame) == 0 {
						return 101, doErr
					}
					if swap.quota {
						logger.WarnContext(s.ctx, "quota swap dial failed; forwarding upstream error frame", "error", doErr)
						s.forwardCyberPolicy(swap.frame)
						return 101, nil
					}
					logger.WarnContext(s.ctx, "account swap dial failed; forwarding upstream cyber_policy frame", "error", doErr)
					s.forwardCyberPolicy(swap.frame)
					s.legacyPin(swap.conversationID)
					return 101, nil
				}
				continue
			}
			// No swap target — surface the upstream's real cyber_policy
			// frame and end the relay cleanly.
			s.forwardCyberPolicy(swap.frame)
			s.legacyPin(swap.conversationID)
			return 101, nil
		}
		return 101, err
	}
}

// pinHandOff pins the conversation to the reconnect target so the client's
// next connection lands there.
func (s *codexRelayState) pinHandOff(reconnect *reconnectPendingErr) {
	conversationID := reconnect.conversationID
	if conversationID == "" {
		conversationID = s.activeConversationID
	}
	if conversationID == "" || reconnect.next == nil || s.h == nil || s.h.pool == nil {
		return
	}
	if err := s.h.pool.pinForUser(s.owner, conversationID, reconnect.next.ID); err != nil {
		logger.WarnContext(s.ctx, "handoff pin failed", "next_account", reconnect.next.ID, "error", err)
	}
}

// forwardCyberPolicy writes the upstream cyber_policy frame through to
// the client. Routed via clientWriter so it serializes against the
// heartbeat goroutine that may also be writing.
func (s *codexRelayState) forwardCyberPolicy(frame []byte) {
	if err := s.clientWriter.Write(s.ctx, websocket.MessageText, frame); err != nil {
		logger.WarnContext(s.ctx, "forward cyber_policy frame to client failed", "error", err)
	}
}

// relayContextPinger pings with its own context instead of the caller's, so
// a ping outlives the cancellation of the round that started it.
type relayContextPinger struct {
	pinger wslifecycle.Pinger
	ctx    context.Context
}

func (p relayContextPinger) Ping(context.Context) error { return p.pinger.Ping(p.ctx) }

// relayOnce runs one bidirectional round between the client and the
// current upstream, then returns. The reader goroutines (clientCh,
// upstreamCh) outlive the round so the client conn survives a swap.
func (s *codexRelayState) relayOnce() error {
	upstreamWriter := &webSocketWriter{conn: s.upstreamConn}

	roundCtx, roundCancel := context.WithCancel(s.ctx)
	defer roundCancel()

	// The round still stops the heartbeat, but each ping writes under the
	// relay context: cancelling roundCtx while a ping frame is being written
	// would close an upstream the relay keeps using after a failed swap.
	upstreamHeartbeatErr, stopUpstreamHeartbeat := wslifecycle.StartHeartbeat(roundCtx, relayContextPinger{pinger: upstreamWriter, ctx: s.ctx}, s.opts.DownstreamHeartbeatInterval, "upstream")
	defer stopUpstreamHeartbeat()

	upstreamErrCh := make(chan error, 1)
	clientErrCh := make(chan error, 1)
	activityCh := make(chan struct{}, 1)
	s.turnMu.Lock()
	s.activity = activityCh
	s.turnMu.Unlock()

	debug := s.h != nil && s.h.cfg != nil && s.h.cfg.debug.Load()
	go func() {
		// Client writes use the relay context: the client socket outlives
		// the round, and coder/websocket closes a socket whose write
		// context is cancelled mid-frame.
		upstreamErrCh <- pumpFrames(roundCtx, s.ctx, s.upstreamCh, s.clientWriter, s.opts.LogLabel, "upstream->client", debug, s.inspectUpstream, s.markUpstreamForwarded, activityCh)
	}()
	go func() {
		// Upstream writes use the relay context too: when a swap fails with
		// a context error the relay continues on this same upstream, and
		// cancelling roundCtx while a write is still finishing would close it.
		clientErrCh <- pumpFrames(roundCtx, s.ctx, s.clientCh, upstreamWriter, s.opts.LogLabel, "client->upstream", debug, func(data []byte) ([]byte, error) {
			if err := s.h.revalidatePoolCredential(s.credentialRequest, s.opts.UserID); err != nil {
				return nil, err
			}
			if err := s.h.checkAccountUse(s.opts.UserID, s.activeAccount); err != nil {
				return nil, err
			}
			return s.inspectClient(data)
		}, s.markClientForwarded, activityCh)
	}()

	var idleTimer *time.Timer
	var idleCh <-chan time.Time
	if s.opts.IdleTimeout > 0 {
		idleTimer = time.NewTimer(s.opts.IdleTimeout)
		idleCh = idleTimer.C
		defer idleTimer.Stop()
	}
	for {
		select {
		case err := <-upstreamErrCh:
			roundCancel()
			<-clientErrCh
			return err
		case err := <-clientErrCh:
			roundCancel()
			<-upstreamErrCh
			return err
		case err := <-s.clientHeartbeatErr:
			roundCancel()
			<-upstreamErrCh
			<-clientErrCh
			return err
		case err := <-upstreamHeartbeatErr:
			roundCancel()
			<-upstreamErrCh
			<-clientErrCh
			return err
		case <-activityCh:
			if idleTimer != nil {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(s.opts.IdleTimeout)
			}
		case <-idleCh:
			roundCancel()
			<-upstreamErrCh
			<-clientErrCh
			return fmt.Errorf("websocket idle timeout after %s", s.opts.IdleTimeout)
		}
	}
}

// pumpFrames forwards frames from src to dst, calling inspect on each
// frame before writing. inspect may rewrite the frame (returned []byte)
// and/or return a sentinel error (e.g. *swapPendingErr) to abort the
// relay without writing the frame. ctx bounds the pump; writeCtx bounds
// each write to dst.
func pumpFrames(
	ctx, writeCtx context.Context,
	src <-chan wsFrame,
	dst *webSocketWriter,
	logLabel, label string,
	debug bool,
	inspect func([]byte) ([]byte, error),
	afterForward func([]byte),
	activity chan<- struct{},
) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case frame, ok := <-src:
			if !ok {
				return fmt.Errorf("%s read: source closed", label)
			}
			if frame.err != nil {
				return fmt.Errorf("%s read: %w", label, frame.err)
			}
			select {
			case activity <- struct{}{}:
			default:
			}
			data := frame.data
			if inspect != nil {
				rewritten, err := inspect(data)
				if err != nil {
					return err
				}
				if rewritten != nil {
					if len(rewritten) == 0 {
						continue
					}
					data = rewritten
				}
			}
			if debug {
				logRelayFrame(ctx, logLabel, label, frame.msgType, data)
			}
			if err := dst.Write(writeCtx, frame.msgType, data); err != nil {
				return fmt.Errorf("%s write: %w", label, err)
			}
			if afterForward != nil {
				afterForward(data)
			}
		}
	}
}

func (s *codexRelayState) markClientForwarded(data []byte) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.session != nil && isCodexResponseCreate(data) {
		s.session.SetActive(len(s.turns) != 0)
	}
}

func (s *codexRelayState) markUpstreamForwarded(data []byte) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.session != nil && (isTerminalCodexWebSocketEvent(data) || isCodexWebSocketErrorEvent(data)) {
		s.session.SetActive(len(s.turns) != 0)
	}
}

func isTerminalCodexWebSocketEvent(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	var event struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &event) != nil {
		return false
	}
	return event.Type == "response.completed" || event.Type == "response.failed" || event.Type == "response.incomplete"
}

// isCodexWebSocketErrorEvent reports a bare error event, which upstream
// sends instead of a response when it rejects a response.create.
func isCodexWebSocketErrorEvent(data []byte) bool {
	if len(data) == 0 || data[0] != '{' || !bytes.Contains(data, []byte(`"error"`)) {
		return false
	}
	var event struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(data, &event) == nil && event.Type == "error"
}

func (s *codexRelayState) inspectUpstream(data []byte) ([]byte, error) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	turn := s.responseTurn(data)
	if turn == nil && len(s.turns) == 1 {
		turn = s.turns[0]
	}
	s.recordCompletedUsage(data, turn)
	if turn != nil {
		text := extractAssistantTextFromResponseSample(data)
		if text != "" && (!isTerminalCodexWebSocketEvent(data) || turn.assistantText.Len() == 0) {
			if turn.assistantText.Len()+len(text) <= maxContextBytes {
				turn.assistantText.WriteString(text)
			}
		}
		if isTerminalCodexWebSocketEvent(data) && turn.conversationID != "" && s.h != nil {
			// Retention is best-effort; a retention failure must never
			// kill the live relay.
			_ = s.h.contextHandoff.RecordAssistantText(conversationScopedKey(s.owner, turn.conversationID), AccountTypeCodex, turn.assistantText.String())
		}
	}
	filtered, _, drop, changed := hostedmcp.FilterResponseJSON(data)
	if drop {
		return []byte{}, nil
	}
	if changed {
		data = filtered
	}
	if turn != nil && len(s.turns) == 1 && turn == s.turns[0] && isCodexQuotaExhaustedError(data) {
		// Authoritative upstream signal: the account's quota is done.
		// Record it so routing skips the account, then move the turn to
		// any other eligible account by replaying the buffered request.
		s.h.markQuotaExhausted(s.activeAccount)
		cand := s.pickQuotaSwapCandidate(turn.model)
		switch {
		case cand == nil:
			logger.WarnContext(s.ctx, "quota exhausted and no replacement available; forwarding upstream error", "account", s.activeAccount.ID)
		case turn.replayable() && !turn.outputForwarded:
			logger.InfoContext(s.ctx, "quota exhausted; swapping account and replaying turn", "account", s.activeAccount.ID, "next_account", cand.ID)
			return nil, &swapPendingErr{next: cand, frame: data, conversationID: turn.conversationID, quota: true}
		default:
			// A replay would lose the chain or duplicate output the client
			// already has. Codex treats usage_limit_reached as final, but
			// resends the turn after a dropped connection.
			logger.InfoContext(s.ctx, "quota exhausted and the turn cannot be replayed; asking the client to reconnect", "account", s.activeAccount.ID, "next_account", cand.ID)
			return nil, &reconnectPendingErr{next: cand, conversationID: turn.conversationID, reason: "account quota exhausted"}
		}
	}
	if turn != nil && len(s.turns) == 1 && turn == s.turns[0] && isCodexCapacityError(data) {
		// The model has no capacity on this account right now. Upstream
		// asks the client to wait minutes before retrying, so the turn moves
		// to another account while nothing has reached the client yet, after
		// a pause: rapid hops of one conversation across accounts look like
		// account sharing upstream.
		turn.overloadedAccounts = append(turn.overloadedAccounts, s.activeAccount.ID)
		var cand *Account
		if len(turn.overloadedAccounts) <= maxCodexCapacitySwaps && turn.replayable() && !turn.outputForwarded {
			cand = s.pickCapacitySwapCandidate(turn.model, turn.overloadedAccounts)
		}
		if cand != nil {
			logger.InfoContext(s.ctx, "model at capacity; waiting, then replaying the turn on another account", "account", s.activeAccount.ID, "next_account", cand.ID, "model", turn.model, "attempt", len(turn.overloadedAccounts), "wait", codexCapacitySwapDelay)
			return nil, &swapPendingErr{next: cand, frame: data, conversationID: turn.conversationID, quota: true, delay: codexCapacitySwapDelay}
		}
		logger.WarnContext(s.ctx, "model at capacity and no retry available; forwarding upstream error", "account", s.activeAccount.ID, "model", turn.model, "attempts", len(turn.overloadedAccounts))
	}
	if !errclass.IsCyberPolicy(data) {
		s.observeTurnEvent(turn, data)
		// An error before response.created rejects the request outright: no
		// terminal event follows, and a turn left pending would block every
		// later swap on this socket.
		if isTerminalCodexWebSocketEvent(data) || (turn != nil && turn.responseID == "" && isCodexWebSocketErrorEvent(data)) {
			s.finishTurn(turn)
		}
		return data, nil
	}
	logger.InfoContext(s.ctx, "cyber_policy frame", "account", s.activeAccount.ID)
	if s.h != nil && s.h.metrics != nil {
		s.h.metrics.incCyberPolicy(s.activeAccount.ID, "suppressed_ws")
	}
	if turn == nil && len(s.turns) == 1 {
		turn = s.turns[0]
	}
	conversationID := ""
	if turn != nil {
		conversationID = turn.conversationID
	}
	// A swap cannot move other outstanding response chains to a new account.
	if !s.swapDone && len(s.turns) == 1 && turn == s.turns[0] {
		if cand := s.pickCyberAccessCandidate(); cand != nil {
			s.swapDone = true
			return data, &swapPendingErr{next: cand, frame: data, conversationID: conversationID}
		}
	}
	s.swapDone = true
	if s.h != nil && s.h.metrics != nil {
		s.h.metrics.incCyberPolicy(s.activeAccount.ID, "swap_no_candidate")
	}
	return data, &swapPendingErr{frame: data, conversationID: conversationID}
}

func (s *codexRelayState) contextEnabled() bool {
	return codexrequest.IsResponsesPath(s.opts.RequestPath)
}

func (s *codexRelayState) writeContextError(err error) error {
	if s.clientWriter == nil {
		return nil
	}
	return s.clientWriter.Write(s.ctx, websocket.MessageText, contextErrorBody(err))
}

func (s *codexRelayState) inspectClient(data []byte) ([]byte, error) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if !isCodexResponseCreate(data) {
		return data, nil
	}

	data = applyModelAliasToJSONFrame(s.h, s.opts.ReqID, data)
	data = applyEffortCapToJSONFrame(s.h, s.opts.ReqID, s.opts.UserID, s.opts.ClientIP, data)
	filtered, changed, err := hostedmcp.FilterRequestJSON(data)
	if err != nil {
		return nil, err
	}
	if changed {
		data = filtered
	}
	conversationID := requestjson.ConversationID(data)
	if conversationID == "" {
		conversationID = s.activeConversationID
	}
	s.turnsStarted++
	if model := extractCodexWebSocketRequestedModel(data); s.h != nil && webSocketModelUsesProviderBridge(model) {
		// Another provider owns this model: serve the turn through the HTTP
		// model routing instead of the ChatGPT websocket upstream.
		turn := &codexRelayTurn{request: append([]byte(nil), data...), model: model, conversationID: conversationID, account: s.activeAccount}
		s.bindTurnInput(turn)
		s.turns = append(s.turns, turn)
		if conversationID != "" {
			s.activeConversationID = conversationID
		}
		s.startProviderBridge(turn)
		return []byte{}, nil
	}
	if s.h != nil && conversationID != "" {
		rewritten, result, err := s.h.contextHandoff.Prepare(
			conversationScopedKey(s.owner, conversationID),
			AccountTypeCodex,
			s.opts.RequestPath,
			data,
		)
		if err != nil {
			return nil, fmt.Errorf("websocket context handoff: %w", err)
		}
		data = rewritten
		if s.h.cfg != nil && s.h.cfg.debug.Load() && (result.Switched || result.Compacted || len(result.Warnings) > 0) {
			logger.InfoContext(s.ctx, "websocket context handoff",
				"switched", result.Switched, "compacted", result.Compacted, "warnings", fmt.Sprint(result.Warnings))
		}
	}
	if refused := s.chargeTurn(); refused != nil {
		go s.writeBridgeFrame(refused)
		return []byte{}, nil
	}
	model := extractCodexWebSocketRequestedModel(data)
	var grantAdmission *policyAdmission
	if s.h != nil && s.activeAccount != nil {
		grantAdmission, err = s.h.reserveWebSocketGrant(s.opts.UserID, s.activeAccount, model)
		if err != nil {
			return nil, err
		}
	}
	turn := &codexRelayTurn{request: append([]byte(nil), data...), model: model, conversationID: conversationID, account: s.activeAccount}
	turn.grantAdmission = grantAdmission
	s.bindTurnInput(turn)
	s.turns = append(s.turns, turn)
	if _, bridged := s.bridgedResponses[turn.continues]; bridged && turn.continues != "" {
		// The chain head came from another provider, so the Codex upstream
		// gets the complete input instead of a response ID it never minted.
		replay, err := swapReplayFrame(turn)
		if err != nil {
			s.finishTurn(turn)
			payload, _ := json.Marshal(map[string]any{"type": "error", "status": 400, "error": map[string]any{
				"type": "invalid_request_error", "code": "previous_response_not_found",
				"message": fmt.Sprintf("Previous response with id '%s' not found.", turn.continues),
			}})
			go s.writeBridgeFrame(payload)
			return []byte{}, nil
		}
		data, turn.request, turn.continues = replay, replay, ""
	}
	if s.h != nil && s.h.pool != nil && s.h.pool.discoveredModelRequiresEntitlement(AccountTypeCodex, model) && !accountSupportsDiscoveredModel(s.activeAccount, model) {
		if len(s.turns) > 1 {
			s.finishTurn(turn)
			return nil, fmt.Errorf("cannot change websocket account while responses are pending")
		}
		exclude := map[string]bool{s.activeAccount.ID: true}
		next := s.h.pool.selectRoute(routing.Request{
			UserID: s.opts.UserID, ConversationID: conversationID, Exclude: exclude,
			Provider: string(AccountTypeCodex), RequiredPlan: s.opts.RequiredPlan, ClientIP: s.opts.ClientIP,
			Model: model, Profile: string(s.opts.RoutingProfile),
		}).Account
		if next == nil {
			s.finishTurn(turn)
			return nil, fmt.Errorf("no Codex account is entitled to websocket model %q", model)
		}
		return nil, &swapPendingErr{next: next}
	}
	if s.activeAccountUsageBlocksRouting() && len(s.turns) == 1 && turn == s.turns[0] {
		if !turn.replayable() {
			// The threshold sits below a hard rejection, so the account can
			// still serve this turn; a swap would strand the chain.
			logger.InfoContext(s.ctx, "account at the usage threshold, keeping it for a chain the pool cannot replay", "account", s.activeAccount.ID)
		} else if cand := s.pickQuotaSwapCandidate(model); cand != nil {
			logger.InfoContext(s.ctx, "account at the usage threshold before turn; swapping", "account", s.activeAccount.ID, "next_account", cand.ID)
			return nil, &swapPendingErr{next: cand, quota: true}
		}
	}
	if s.contextEnabled() {
		data, err = s.h.prepareContextFrame(s.opts.UserID, s.opts.ClientIP, data, s.contextAccount)
		if err != nil {
			s.finishTurn(turn)
			return []byte{}, s.writeContextError(err)
		}
	}
	if s.activeAccount != nil {
		s.swapDone = s.activeAccount.codex.CyberAccess
	}

	if conversationID == "" {
		return data, nil
	}
	s.activeConversationID = conversationID
	if s.h == nil || s.h.pool == nil || s.activeAccount == nil {
		return data, nil
	}

	// Response IDs are scoped to the upstream account that minted them. A
	// downstream websocket may carry multiple logical conversations, but every
	// one of those conversations must remain on this socket's active account so
	// previous_response_id continues to resolve.
	if err := s.h.pool.pinForUser(s.owner, conversationID, s.activeAccount.ID); err != nil {
		return nil, err
	}
	return data, nil
}

// responseTurn binds server-assigned IDs in acceptance order. Subsequent
// events may complete out of order without changing request attribution.
// The caller holds turnMu.
// chargeTurn counts a turn bound for the Codex upstream against the request
// limits of the socket's principal, credential and sponsor. The upgrade
// request already counted the first turn, and turns served by another
// provider are counted by the HTTP path they take. It returns the error frame
// to send in place of a refused turn, or nil when the turn may proceed.
func (s *codexRelayState) chargeTurn() []byte {
	if s.turnsStarted <= 1 || s.policyAdmission == nil {
		return nil
	}
	err := s.policyAdmission.chargeRequest(time.Now())
	if err == nil {
		return nil
	}
	if s.h != nil {
		s.h.auditPolicyDecision(s.policyAdmission, "policy.request_blocked", err)
	}
	var blocked *policyError
	if !errors.As(err, &blocked) {
		blocked = &policyError{Status: http.StatusInternalServerError, Code: "policy_unavailable", Message: "client policy could not be evaluated"}
	}
	errorType := "invalid_request_error"
	if blocked.Status == http.StatusTooManyRequests {
		errorType = "rate_limit_error"
	}
	payload, _ := json.Marshal(map[string]any{"type": "error", "status": blocked.Status, "error": map[string]any{
		"type": errorType, "code": blocked.Code, "message": blocked.Message,
	}})
	return payload
}

func (s *codexRelayState) responseTurn(data []byte) *codexRelayTurn {
	var event struct {
		Type       string `json:"type"`
		ResponseID string `json:"response_id"`
		Response   struct {
			ID string `json:"id"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &event) != nil {
		return nil
	}
	id := event.Response.ID
	if id == "" {
		id = event.ResponseID
	}
	if id != "" {
		for _, turn := range s.turns {
			if turn.responseID == id {
				return turn
			}
		}
		if _, recorded := s.recordedResponses[id]; recorded {
			return nil
		}
	}
	if event.Type != "response.created" && !isTerminalCodexWebSocketEvent(data) {
		return nil
	}
	for _, turn := range s.turns {
		if turn.responseID == "" {
			turn.responseID = id
			return turn
		}
	}
	return nil
}

func (s *codexRelayState) finishTurn(done *codexRelayTurn) {
	for i, turn := range s.turns {
		if turn == done {
			turn.grantAdmission.Release()
			if turn.responseID != "" {
				if s.recordedResponses == nil {
					s.recordedResponses = make(map[string]struct{})
				}
				s.recordedResponses[turn.responseID] = struct{}{}
			}
			copy(s.turns[i:], s.turns[i+1:])
			s.turns[len(s.turns)-1] = nil
			s.turns = s.turns[:len(s.turns)-1]
			return
		}
	}
}

// recordCompletedUsage sends terminal Codex websocket usage through the same
// accounting path as HTTP/SSE, using the originating request snapshot.
// The caller holds turnMu.
func (s *codexRelayState) recordCompletedUsage(data []byte, turn *codexRelayTurn) {
	if s.h == nil || s.opts.Provider == nil || s.activeAccount == nil || len(data) == 0 {
		return
	}

	var event map[string]any
	if err := json.Unmarshal(data, &event); err != nil || event["type"] != "response.completed" {
		return
	}

	responseID := ""
	if response, ok := event["response"].(map[string]any); ok {
		responseID, _ = response["id"].(string)
	}
	if responseID == "" {
		responseID, _ = event["id"].(string)
	}
	if responseID != "" {
		if s.recordedResponses == nil {
			s.recordedResponses = make(map[string]struct{})
		}
		if _, recorded := s.recordedResponses[responseID]; recorded {
			return
		}
	}

	ru := s.opts.Provider.ParseUsage(event)
	if ru == nil {
		return
	}
	if responseID != "" {
		s.recordedResponses[responseID] = struct{}{}
		ru.RequestID = responseID
	}

	account := s.activeAccount
	if turn != nil {
		account = turn.account
	}
	ru.AccountID = account.ID
	ru.AccountType = account.Type
	ru.UserID = s.opts.UserID
	ru.OriginID = s.opts.OriginID
	account.mu.Lock()
	ru.PlanType = account.PlanType
	account.mu.Unlock()
	if ru.Model == "" && turn != nil {
		ru.Model = turn.model
	}
	s.h.recordUsage(account, *ru)
}

// applyModelAliasToJSONFrame rewrites a top-level JSON "model" field when a
// configured/built-in alias matches (e.g. gpt-5.6 -> gpt-5.6-sol).
func applyModelAliasToJSONFrame(h *proxyHandler, reqID string, data []byte) []byte {
	if h == nil || h.aliases == nil || len(data) == 0 {
		return data
	}
	model := requestjson.RequestedModel(data)
	if model == "" {
		return data
	}
	resolved, ok := h.aliases.Resolve(model)
	if !ok || resolved == model {
		return data
	}
	if rewritten := requestjson.RewriteModel(data, resolved); rewritten != nil {
		if h.cfg != nil && h.cfg.debug.Load() {
			logger.Info("websocket model alias", "request_id", reqID, "from", model, "to", resolved)
		}
		return rewritten
	}
	return data
}

// applyEffortCapToJSONFrame clamps reasoning effort on a websocket
// response.create frame for capped principals/origins. Codex Desktop sends
// effort inside the nested "response" envelope, which effortcap.CapBody
// handles alongside the flat shape.
func applyEffortCapToJSONFrame(h *proxyHandler, reqID, userID, clientIP string, data []byte) []byte {
	if h == nil || len(data) == 0 {
		return data
	}
	limit := h.effortCap.LimitFor(userID, clientIP)
	if limit == "" {
		return data
	}
	capped, previous, changed := effortcap.CapBody(data, limit)
	if !changed {
		return data
	}
	logger.Info("websocket effort cap applied", "request_id", reqID, "from", previous, "to", limit, "user_id", userID, "client_ip", clientIP)
	return capped
}

func (s *codexRelayState) doSwap(cand *Account) error {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	// A client frame may arrive while the other pump is stopping. Never
	// replay that later turn in place of the one that triggered the swap.
	if len(s.turns) != 1 {
		return fmt.Errorf("cannot swap websocket account with %d pending responses", len(s.turns))
	}
	turn := s.turns[0]
	// Response IDs are scoped to the connection that minted them, so the
	// target gets the turn's complete input instead of a previous_response_id
	// it cannot resolve.
	replay, err := swapReplayFrame(turn)
	if err != nil {
		return err
	}
	finish := func(bool) {}
	if s.opts.PrepareAccount != nil {
		finish, err = s.opts.PrepareAccount(cand)
		if err != nil {
			return err
		}
	}
	defer finish(false)
	grantAdmission, err := s.h.reserveWebSocketGrant(s.opts.UserID, cand, turn.model)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			grantAdmission.Release()
		}
	}()
	s.activeConversationID = turn.conversationID
	newConn, newResp, authAccount, err := s.h.dialSwappedUpstream(s.ctx, s.opts, cand, s.subprotocols)
	if err != nil {
		if newResp != nil {
			if newResp.Body != nil {
				newResp.Body.Close()
			}
			s.h.applyWebSocketStatusEffects(s.opts.ReqID, cand, s.opts.UserID, "", false, false, newResp.StatusCode)
		}
		return err
	}
	captureCodexResponseState(s.h.pool.antigravity, cand, newResp, s.opts.ReqID)
	s.h.noteCodexTurnState(s.opts.UserID, s.activeConversationID, cand, newResp.Header.Get(codexTurnStateHeader))
	newConn.SetReadLimit(s.opts.ReadLimit)
	if s.contextEnabled() {
		replay, err = s.h.prepareContextFrame(s.opts.UserID, s.opts.ClientIP, replay, authAccount)
		if err != nil {
			newConn.CloseNow()
			s.finishTurn(turn)
			return err
		}
	}
	if err := newConn.Write(s.ctx, websocket.MessageText, replay); err != nil {
		newConn.CloseNow()
		return fmt.Errorf("replay client request to swap upstream: %w", err)
	}
	logger.InfoContext(s.ctx, "silently swapping codex upstream", "account", s.activeAccount.ID, "next_account", cand.ID)
	if s.h != nil && s.h.metrics != nil {
		s.h.metrics.incCyberPolicy(cand.ID, "swap_succeeded")
	}

	if s.activeConversationID != "" {
		_ = s.h.pool.pinForUser(s.opts.UserID, s.activeConversationID, cand.ID)
	}

	s.upstreamConn.CloseNow()
	finish(true)
	s.upstreamConn = newConn
	s.upstreamCh = startWebSocketReader(s.ctx, newConn)
	s.activeAccount = cand
	s.contextAccount = authAccount
	turn.account = cand
	turn.grantAdmission.Release()
	turn.grantAdmission = grantAdmission
	committed = true
	turn.responseID = ""
	turn.output, turn.outputBytes, turn.outputUnknown, turn.outputForwarded = nil, 0, false, false
	return nil
}

func (s *codexRelayState) pickCyberAccessCandidate() *Account {
	exclude := map[string]bool{}
	if s.opts.InitialAccount != nil {
		exclude[s.opts.InitialAccount.ID] = true
	}
	if s.activeAccount != nil {
		exclude[s.activeAccount.ID] = true
	}
	return s.h.pool.selectRoute(routing.Request{
		Mode: routing.MatchCyberAccess, UserID: s.opts.UserID, Exclude: exclude,
		Provider: string(AccountTypeCodex), RequiredPlan: s.opts.RequiredPlan, ClientIP: s.opts.ClientIP,
	}).Account
}

// pickQuotaSwapCandidate returns any other routing-eligible Codex account
// for a usage-threshold swap. Unlike the cyber swap this may run any
// number of times over the life of the socket: each exhausted account is
// skipped by availability, so long sessions can roll across the pool.
func (s *codexRelayState) pickQuotaSwapCandidate(model string) *Account {
	if s.h == nil || s.h.pool == nil {
		return nil
	}
	exclude := map[string]bool{}
	if s.activeAccount != nil {
		exclude[s.activeAccount.ID] = true
	}
	return s.h.pool.selectRoute(routing.Request{
		UserID: s.opts.UserID, ConversationID: s.activeConversationID, Exclude: exclude,
		Provider: string(AccountTypeCodex), RequiredPlan: s.opts.RequiredPlan, ClientIP: s.opts.ClientIP,
		Model: model, Profile: string(s.opts.RoutingProfile),
	}).Account
}

// activeAccountUsageBlocksRouting reports whether the account currently
// relaying this socket has hit the same usage thresholds the HTTP router
// uses to disqualify accounts (95% primary / 99% secondary).
func (s *codexRelayState) activeAccountUsageBlocksRouting() bool {
	a := s.activeAccount
	if a == nil {
		return false
	}
	a.mu.Lock()
	primary := a.Usage.PrimaryUsedPercent
	if primary == 0 {
		primary = a.Usage.PrimaryUsed
	}
	secondary := a.Usage.SecondaryUsedPercent
	if secondary == 0 {
		secondary = a.Usage.SecondaryUsed
	}
	a.mu.Unlock()
	return primary >= primaryHardExcludeThreshold || secondary >= secondaryHardExcludeThreshold
}

// markQuotaExhausted records an authoritative quota rejection from the
// upstream on the account: immediate rate-limit cooldown plus clamping
// the primary usage snapshot to the routing exclusion threshold so
// candidate selection and future turns skip the account until the next
// quota refresh reports real numbers again.
func (h *proxyHandler) markQuotaExhausted(a *Account) {
	if a == nil || h == nil {
		return
	}
	a.applyRateLimit(nil, h.cfg.debug.Load())
	a.mu.Lock()
	primary := a.Usage.PrimaryUsedPercent
	if primary == 0 {
		primary = a.Usage.PrimaryUsed
	}
	if primary < primaryHardExcludeThreshold {
		a.Usage.PrimaryUsedPercent = primaryHardExcludeThreshold
		a.Usage.PrimaryUsed = primaryHardExcludeThreshold
	}
	a.mu.Unlock()
}

// isCodexQuotaExhaustedError matches upstream Codex websocket error
// frames that mean the account's quota is gone (usage limit, credits,
// billing hard limit). Only the structured error envelope is inspected,
// so assistant text quoting these phrases never triggers a swap.
func isCodexQuotaExhaustedError(data []byte) bool {
	if len(data) == 0 || data[0] != '{' || !bytes.Contains(data, []byte(`"error"`)) {
		return false
	}
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Response struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return false
	}
	code := env.Error.Code
	message := strings.ToLower(env.Error.Message)
	if code == "" && message == "" {
		code = env.Response.Error.Code
		message = strings.ToLower(env.Response.Error.Message)
	}
	switch code {
	case "usage_limit_reached", "usage_exhausted", "insufficient_quota",
		"billing_hard_limit_reached", "quota_exceeded":
		return true
	}
	return strings.Contains(message, "out of credits") ||
		strings.Contains(message, "usage limit")
}

// maxCodexCapacitySwaps bounds how many accounts one turn may try after
// upstream reports the model at capacity.
const maxCodexCapacitySwaps = 3

// codexCapacitySwapDelay is how long a turn refused for lack of model
// capacity waits before it is replayed on another account.
var codexCapacitySwapDelay = 2 * time.Minute

// isCodexCapacityError matches the upstream error frame sent when the
// requested model has no capacity ("Our servers are currently
// overloaded"). Like the quota matcher, only the structured error envelope
// is inspected.
func isCodexCapacityError(data []byte) bool {
	if len(data) == 0 || data[0] != '{' || !bytes.Contains(data, []byte(`"error"`)) {
		return false
	}
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Response struct {
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return false
	}
	if env.Type != "error" && env.Type != "response.failed" {
		return false
	}
	detail := env.Error
	if detail.Code == "" && detail.Message == "" {
		detail = env.Response.Error
	}
	if detail.Code == "server_is_overloaded" {
		return true
	}
	message := strings.ToLower(detail.Message)
	return detail.Type == "service_unavailable_error" && strings.Contains(message, "overloaded")
}

// pickCapacitySwapCandidate returns another routing-eligible Codex account
// for a turn refused for lack of model capacity, skipping every account
// that already refused it.
func (s *codexRelayState) pickCapacitySwapCandidate(model string, refused []string) *Account {
	if s.h == nil || s.h.pool == nil {
		return nil
	}
	exclude := map[string]bool{}
	for _, id := range refused {
		exclude[id] = true
	}
	if s.activeAccount != nil {
		exclude[s.activeAccount.ID] = true
	}
	return s.h.pool.selectRoute(routing.Request{
		UserID: s.opts.UserID, ConversationID: s.activeConversationID, Exclude: exclude,
		Provider: string(AccountTypeCodex), RequiredPlan: s.opts.RequiredPlan, ClientIP: s.opts.ClientIP,
		Model: model, Profile: string(s.opts.RoutingProfile),
	}).Account
}

func (s *codexRelayState) legacyPin(conversationID string) {
	if conversationID == "" {
		return
	}
	s.h.pinConversationToCyberAccess(s.opts.UserID, conversationID, AccountTypeCodex, s.opts.RequiredPlan, s.opts.ClientIP, s.activeAccount.ID, s.opts.ReqID)
}

// cyberPolicyHTTPSuppressor wires sse.InterceptWriter.OnEvent so the
// HTTP/SSE Codex code path can pin the conversation to a cyber_access
// account on cyber_policy. The event itself is forwarded to the client
// unchanged — we don't fabricate fake assistant text. The conversation
// pin steers the next turn through a cyber account so the user just
// retries and it works.
type cyberPolicyHTTPSuppressor struct {
	h              *proxyHandler
	owner          string
	reqID          string
	conversationID string
	requiredPlan   string
	clientIP       string
	accountID      string
	pinned         *bool
}

func (c *cyberPolicyHTTPSuppressor) onEvent(eventData []byte) (drop bool, terminate bool) {
	if !errclass.IsCyberPolicy(eventData) {
		return false, false
	}
	logger.Info("cyber_policy SSE event; pinning conversation, forwarding error", "request_id", c.reqID, "account", c.accountID)
	if c.h != nil && c.h.metrics != nil {
		c.h.metrics.incCyberPolicy(c.accountID, "suppressed_sse")
	}
	if c.h != nil && c.conversationID != "" {
		if c.h.pinConversationToCyberAccess(c.owner, c.conversationID, AccountTypeCodex, c.requiredPlan, c.clientIP, c.accountID, c.reqID) {
			if c.pinned != nil {
				*c.pinned = true
			}
		}
	}
	// drop=false: pass the upstream's real cyber_policy frame through.
	// terminate=false: let the upstream complete normally — it usually
	// emits response.failed/response.completed right after the error,
	// and forwarding those keeps the client's parser happy.
	return false, false
}

func (s *codexRelayState) closeAll() {
	s.turnMu.Lock()
	for _, turn := range s.turns {
		turn.grantAdmission.Release()
	}
	s.turns = nil
	s.turnMu.Unlock()
	if !s.clientClosing {
		s.clientConn.CloseNow()
	}
	if !s.upstreamClosing {
		s.upstreamConn.CloseNow()
	}
}

func (s *codexRelayState) closePeer(term wslifecycle.Termination) {
	code, reason := term.WireCloseCode(), term.WireReason()
	switch term.Side {
	case "upstream":
		s.upstreamConn.CloseNow()
		s.upstreamClosing = true
		s.clientClosing = true
		wslifecycle.BeginClose(s.clientConn, code, reason)
	case "client":
		s.clientConn.CloseNow()
		s.clientClosing = true
		s.upstreamClosing = true
		wslifecycle.BeginClose(s.upstreamConn, code, reason)
	default:
		s.clientClosing = true
		s.upstreamClosing = true
		wslifecycle.BeginClose(s.clientConn, code, reason)
		wslifecycle.BeginClose(s.upstreamConn, code, reason)
	}
}

func (s *codexRelayState) result(statusCode int, relayErr error, termination wslifecycle.Termination) codexCyberSwapResult {
	// swapped reflects whether the active upstream actually changed.
	// run() always returns nil error on the cyber_policy passthrough
	// path, so caller bookkeeping (cyberPinned -> skip pin) sees an
	// honest swapped=false there.
	swapped := s.activeAccount != s.opts.InitialAccount
	if relayErr != nil && !termination.AccountFailure() {
		relayErr = nil
	}
	return codexCyberSwapResult{statusCode: statusCode, err: relayErr, termination: termination, swapped: swapped, handedOff: s.handedOff, finalAccount: s.activeAccount}
}

func (h *proxyHandler) dialSwappedUpstream(
	ctx context.Context,
	opts codexCyberSwapOptions,
	acc *Account,
	subprotocols []string,
) (*websocket.Conn, *http.Response, *Account, error) {
	if err := h.checkAccountUse(opts.UserID, acc); err != nil {
		return nil, nil, nil, err
	}
	if !h.cfg.disableRefresh && accountNeedsRefresh(acc) {
		if err := h.refresher().refresh(ctx, acc); err != nil {
			if h.cfg.debug.Load() {
				logger.WarnContext(ctx, "swap account refresh failed", "account", acc.ID, "error", err)
			}
		}
	}

	acc.mu.Lock()
	access := acc.AccessToken
	acc.mu.Unlock()
	if access == "" {
		return nil, nil, nil, fmt.Errorf("swap account %s has empty access token", acc.ID)
	}

	headers := httpwire.CloneHeader(opts.InitialUpstreamHeaders)
	headers.Del("Authorization")
	headers.Del("ChatGPT-Account-ID")
	headers.Del("X-Api-Key")
	headers.Del("x-goog-api-key")
	headers.Del("Cookie")
	if opts.Provider != nil && opts.Provider.Type() == AccountTypeCodex {
		sanitizeCodexUpstreamHeaders(headers, opts.RequestPath, true)
		if !opts.ClientSentTurnMetadata {
			deleteHeaderFold(headers, "x-codex-turn-metadata")
		}
	}
	tmpReq := &http.Request{Method: http.MethodGet, URL: opts.InitialOutURL, Header: headers}
	if opts.Provider != nil && opts.Provider.Type() == AccountTypeCodex && opts.InitialOutURL != nil {
		if model := strings.TrimSpace(opts.InitialOutURL.Query().Get("model")); model != "" {
			tmpReq = withCodexRequestedModel(tmpReq, model)
		}
	}
	authAccount := contextAuthSnapshot(acc)
	if codexProvider, ok := opts.Provider.(*CodexProvider); ok {
		codexProvider.SetWebSocketAuthHeaders(tmpReq, authAccount)
	} else {
		opts.Provider.SetAuthHeaders(tmpReq, authAccount)
	}
	if opts.Provider != nil && opts.Provider.WireFormat() == WireResponses && isCodexRealtimePath(opts.RequestPath) {
		tmpReq.Header.Del("OpenAI-Beta")
	}
	// The swap target must not see the previous account's turn-state echo:
	// the replayed response.create would otherwise carry a blob this account
	// did not mint, a contradiction real Codex never produces.
	h.guardCodexTurnStateEcho(opts.UserID, opts.ConversationID, acc, tmpReq.Header)

	conn, resp, _, err := dialUpstreamWebSocketWithSubprotocolsClient(ctx, opts.InitialOutURL, tmpReq.Header, subprotocols, opts.ReadLimit, opts.upstreamCompressionEnabled(), h.codexWebSocketClient(acc))
	if err != nil {
		return nil, resp, nil, err
	}
	return conn, resp, authAccount, nil
}

// dialUpstreamWebSocket dials the upstream as a websocket. It scrubs
// hop-by-hop and Sec-WebSocket-* headers, mirrors subprotocols off the
// client request, and applies the configured read limit.
func dialUpstreamWebSocket(
	ctx context.Context,
	upstreamURL *url.URL,
	upstreamHeaders http.Header,
	clientHeaders http.Header,
	readLimit int64,
	compressionEnabled bool,
) (*websocket.Conn, *http.Response, []string, error) {
	return dialUpstreamWebSocketWithClient(ctx, upstreamURL, upstreamHeaders, clientHeaders, readLimit, compressionEnabled, nil)
}

func dialUpstreamWebSocketWithClient(
	ctx context.Context,
	upstreamURL *url.URL,
	upstreamHeaders http.Header,
	clientHeaders http.Header,
	readLimit int64,
	compressionEnabled bool,
	httpClient *http.Client,
) (*websocket.Conn, *http.Response, []string, error) {
	subprotocols := extractWebSocketSubprotocols(clientHeaders)
	conn, resp, _, err := dialUpstreamWebSocketWithSubprotocolsClient(ctx, upstreamURL, upstreamHeaders, subprotocols, readLimit, compressionEnabled, httpClient)
	return conn, resp, subprotocols, err
}

func dialUpstreamWebSocketWithSubprotocols(
	ctx context.Context,
	upstreamURL *url.URL,
	upstreamHeaders http.Header,
	subprotocols []string,
	readLimit int64,
	compressionEnabled bool,
) (*websocket.Conn, *http.Response, []string, error) {
	return dialUpstreamWebSocketWithSubprotocolsClient(ctx, upstreamURL, upstreamHeaders, subprotocols, readLimit, compressionEnabled, nil)
}

func dialUpstreamWebSocketWithSubprotocolsClient(
	ctx context.Context,
	upstreamURL *url.URL,
	upstreamHeaders http.Header,
	subprotocols []string,
	readLimit int64,
	compressionEnabled bool,
	httpClient *http.Client,
) (*websocket.Conn, *http.Response, []string, error) {
	wsURL := *upstreamURL
	switch wsURL.Scheme {
	case "https":
		wsURL.Scheme = "wss"
	case "http":
		wsURL.Scheme = "ws"
	}

	dialHeaders := httpwire.CloneHeader(upstreamHeaders)
	httpwire.RemoveHopByHopHeaders(dialHeaders)
	for _, key := range []string{
		"Sec-WebSocket-Key",
		"Sec-WebSocket-Version",
		"Sec-WebSocket-Extensions",
		"Sec-WebSocket-Protocol",
		"Sec-WebSocket-Accept",
	} {
		dialHeaders.Del(key)
	}

	dialOpts := &websocket.DialOptions{
		HTTPClient:   httpClient,
		HTTPHeader:   dialHeaders,
		Subprotocols: subprotocols,
	}
	if compressionEnabled {
		dialOpts.CompressionMode = websocket.CompressionNoContextTakeover
	}
	conn, resp, err := websocket.Dial(ctx, wsURL.String(), dialOpts)
	if err != nil {
		return nil, resp, subprotocols, fmt.Errorf("dial upstream WS %s: %w", wsURL.Host, err)
	}
	conn.SetReadLimit(readLimit)
	return conn, resp, subprotocols, nil
}

func extractWebSocketSubprotocols(h http.Header) []string {
	var out []string
	for _, raw := range h.Values("Sec-WebSocket-Protocol") {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// startWebSocketReader pumps frames from conn into a channel. The
// channel is closed when the goroutine exits, so callers can detect
// end-of-stream via channel close. The reader's lifetime is bound to
// ctx, NOT to a per-round context — that's the whole reason this
// function exists: it lets the per-round pump get cancelled (via
// roundCtx) without affecting the underlying conn.
func startWebSocketReader(ctx context.Context, conn *websocket.Conn) <-chan wsFrame {
	ch := make(chan wsFrame, 64)
	go func() {
		defer close(ch)
		for {
			mt, data, err := conn.Read(ctx)
			frame := wsFrame{msgType: mt, data: data, err: err}
			select {
			case ch <- frame:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

func isCodexResponseCreate(data []byte) bool {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return false
	}
	if !bytes.Contains(data, []byte(`"response.create"`)) && !bytes.Contains(data, []byte(`\`)) {
		return false
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return false
	}
	return head.Type == "response.create"
}

// extractCodexWebSocketRequestedModel reads model from either the flat HTTP
// Responses shape or the nested Codex websocket response.create envelope.
func extractCodexWebSocketRequestedModel(data []byte) string {
	if model := requestjson.RequestedModel(data); model != "" {
		return model
	}
	var nested struct {
		Response struct {
			Model string `json:"model"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &nested); err != nil {
		return ""
	}
	return strings.TrimSpace(nested.Response.Model)
}

// writeWebSocketRejection owns only failed handshake bodies. Successful
// upgrades belong to websocket.Conn and must not be closed here.
func writeWebSocketRejection(w http.ResponseWriter, resp *http.Response) int {
	if resp.Body != nil {
		defer resp.Body.Close()
	}
	status := resp.StatusCode
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusBadGateway
	}
	if retry := resp.Header.Get("Retry-After"); retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	http.Error(w, http.StatusText(status), status)
	return status
}
