package main

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const capacityRequest = `{"type":"response.create","model":"gpt-5.5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"say hi"}]}]}`

// overloadedResponse is the frame sequence upstream sends when the model has
// no capacity: the response is created, then rejected with a retry-after of
// several minutes.
var overloadedResponse = []string{
	`{"type":"response.created","response":{"id":"resp_busy","status":"in_progress"}}`,
	`{"type":"response.metadata","sequence_number":2,"response_id":"resp_busy","metadata":{}}`,
	`{"type":"error","error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","param":null,"code":"server_is_overloaded","headers":{"retry-after":"311"}}}`,
	`{"type":"response.failed","response":{"id":"resp_busy","status":"failed","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}}`,
}

// setCapacitySwapDelay replaces the wait before a capacity retry for one test.
func setCapacitySwapDelay(t *testing.T, delay time.Duration) {
	t.Helper()
	previous := codexCapacitySwapDelay
	codexCapacitySwapDelay = delay
	t.Cleanup(func() { codexCapacitySwapDelay = previous })
}

func overloadedScript(ctx context.Context, conn *websocket.Conn) {
	if _, _, err := conn.Read(ctx); err != nil {
		return
	}
	writeFrames(ctx, conn, overloadedResponse)
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func TestIsCodexCapacityError(t *testing.T) {
	cases := []struct {
		name string
		data string
		want bool
	}{
		{"overloaded error frame", overloadedResponse[2], true},
		{"overloaded response.failed", overloadedResponse[3], true},
		{"service unavailable without code", `{"type":"error","error":{"type":"service_unavailable_error","message":"Servers are overloaded"}}`, true},
		{"usage limit", `{"type":"error","error":{"type":"rate_limit_error","code":"usage_limit_reached","message":"You've hit your usage limit"}}`, false},
		{"other service error", `{"type":"error","error":{"type":"service_unavailable_error","message":"maintenance"}}`, false},
		{"assistant text quoting it", `{"type":"response.output_text.delta","delta":"server_is_overloaded \"error\""}`, false},
		{"not json", `server_is_overloaded "error"`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCodexCapacityError([]byte(tc.data)); got != tc.want {
				t.Fatalf("isCodexCapacityError(%s) = %v, want %v", tc.data, got, tc.want)
			}
		})
	}
}

func TestCapacityErrorSwapsAccountAndReplaysTurn(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	// The wait before the replay must have passed when the replacement
	// account receives the turn.
	const wait = 300 * time.Millisecond
	setCapacitySwapDelay(t, wait)

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_busy", overloadedScript)
	var mu sync.Mutex
	var replay []byte
	var replayedAt time.Time
	upstream.on("acct_free", func(ctx context.Context, conn *websocket.Conn) {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		mu.Lock()
		replay = data
		replayedAt = time.Now()
		mu.Unlock()
		writeFrames(ctx, conn, []string{
			`{"type":"response.created","response":{"id":"resp_free","status":"in_progress"}}`,
			`{"type":"response.completed","response":{"id":"resp_free","status":"completed"}}`,
		})
		_, _, _ = conn.Read(ctx)
	})

	upURL, _ := url.Parse(upstream.server.URL)
	busy := &Account{Type: AccountTypeCodex, ID: "busy", AccessToken: "busy-token", codex: codexAccountState{AccountID: "acct_busy"}, PlanType: "pro"}
	free := &Account{Type: AccountTypeCodex, ID: "free", AccessToken: "free-token", codex: codexAccountState{AccountID: "acct_free"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{busy, free})
	fx.handler.pool.pin("conv-capacity", "busy")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "capacity-user")},
		"session_id":    []string{"conv-capacity"},
	})
	sent := time.Now()
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(capacityRequest)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	frames := mustReadUntil(t, conn, `"resp_free"`+`,"status":"completed"`, 5*time.Second)
	joined := strings.Join(frames, "\n")
	if !strings.Contains(joined, `"response.completed"`) || !strings.Contains(joined, "resp_free") {
		t.Fatalf("client never got the replacement completion; frames: %s", joined)
	}
	if strings.Contains(joined, "server_is_overloaded") {
		t.Fatalf("capacity error leaked to client: %s", joined)
	}
	mu.Lock()
	got := string(replay)
	mu.Unlock()
	if got != capacityRequest {
		t.Fatalf("replacement got %q, want the original request", got)
	}
	mu.Lock()
	waited := replayedAt.Sub(sent)
	mu.Unlock()
	if waited < wait {
		t.Fatalf("turn replayed after %v, want at least %v", waited, wait)
	}
	if hits := upstream.hitCount("acct_busy"); hits != 1 {
		t.Fatalf("overloaded account dialed %d times, want 1", hits)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	waitForZeroInflight(t, fx.handler, []*Account{busy, free})
}

func TestCapacityErrorWithoutAlternativeForwardsError(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	setCapacitySwapDelay(t, 0)

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_busy_a", overloadedScript)
	upstream.on("acct_busy_b", overloadedScript)

	upURL, _ := url.Parse(upstream.server.URL)
	busyA := &Account{Type: AccountTypeCodex, ID: "busy-a", AccessToken: "a-token", codex: codexAccountState{AccountID: "acct_busy_a"}, PlanType: "pro"}
	busyB := &Account{Type: AccountTypeCodex, ID: "busy-b", AccessToken: "b-token", codex: codexAccountState{AccountID: "acct_busy_b"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{busyA, busyB})
	fx.handler.pool.pin("conv-all-busy", "busy-a")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "capacity-user")},
		"session_id":    []string{"conv-all-busy"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(capacityRequest)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	frames := mustReadUntil(t, conn, "server_is_overloaded", 5*time.Second)
	joined := strings.Join(frames, "\n")
	if !strings.Contains(joined, "server_is_overloaded") {
		t.Fatalf("client never saw the capacity error once every account refused; frames: %s", joined)
	}
	if a, b := upstream.hitCount("acct_busy_a"), upstream.hitCount("acct_busy_b"); a != 1 || b != 1 {
		t.Fatalf("dials = %d/%d, want each refusing account tried once", a, b)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	waitForZeroInflight(t, fx.handler, []*Account{busyA, busyB})
}
