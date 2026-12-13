package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNormalizeWorkspaceLabel(t *testing.T) {
	name, color, err := normalizeWorkspaceLabel("  Team   Alpha  ", " Amber ")
	if err != nil || name != "Team Alpha" || color != "amber" {
		t.Fatalf("normalize = %q %q %v, want \"Team Alpha\" amber", name, color, err)
	}
	for _, tc := range []struct{ name, color string }{
		{strings.Repeat("x", maxWorkspaceLabelName+1), ""},
		{"bad\u0007name", ""},
		{"ok", "#ff0000"},
		{"ok", "magenta"},
	} {
		if _, _, err := normalizeWorkspaceLabel(tc.name, tc.color); err == nil {
			t.Fatalf("normalize(%q, %q) accepted invalid input", tc.name, tc.color)
		}
	}
	if !validWorkspaceID("2f6c1c2e-0b4e-4a51-9d1f-6c3a1a9e7b10") || validWorkspaceID("../x") || validWorkspaceID("") {
		t.Fatal("validWorkspaceID mis-classified an ID")
	}
}

type workspaceLabelFixture struct {
	h       *proxyHandler
	session string
	csrf    string
}

func newWorkspaceLabelFixture(t *testing.T) workspaceLabelFixture {
	t.Helper()
	teamA := &Account{ID: "team-a", Type: AccountTypeCodex, PlanType: "team"}
	teamA.codex.AccountID = "ws-team"
	teamB := &Account{ID: "team-b", Type: AccountTypeCodex, PlanType: "team"}
	teamB.codex.AccountID = "ws-team"
	plus := &Account{ID: "plus", Type: AccountTypeCodex, PlanType: "plus"}
	plus.codex.AccountID = "ws-plus"
	claude := &Account{ID: "claude", Type: AccountTypeClaude, PlanType: "pro"}
	p := newPoolState([]*Account{teamA, teamB, plus, claude}, false)
	h := &proxyHandler{cfg: &config{}, pool: p}
	if err := ensureTestPassport(t, h); err != nil {
		t.Fatal(err)
	}
	session, csrf := addTestPassportOperator(t, h.passport, "operator")
	if err := h.passport.initializeAccountAuthority(p.allAccounts()); err != nil {
		t.Fatal(err)
	}
	return workspaceLabelFixture{h: h, session: session, csrf: csrf}
}

func (f workspaceLabelFixture) put(t *testing.T, workspaceID, body string, withCSRF bool) *httptest.ResponseRecorder {
	t.Helper()
	csrf := ""
	if withCSRF {
		csrf = f.csrf
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, passportContributionRequest(http.MethodPut, "/admin/workspaces/"+workspaceID, f.session, csrf, []byte(body)))
	return rec
}

func (f workspaceLabelFixture) accounts(t *testing.T) map[string]map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.serveAccounts(rec, contributionRequestActor(httptest.NewRequest(http.MethodGet, "/admin/accounts", nil), "operator"))
	var rows []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("bad accounts response: %v (%s)", err, rec.Body.String())
	}
	return billingRowsByID(rows)
}

func TestWorkspaceLabelLabelsEveryMemberAccount(t *testing.T) {
	f := newWorkspaceLabelFixture(t)
	if rec := f.put(t, "ws-team", `{"name":" Team Alpha ","color":"teal"}`, true); rec.Code != http.StatusOK {
		t.Fatalf("put status = %d body=%s", rec.Code, rec.Body.String())
	}
	rows := f.accounts(t)
	for _, id := range []string{"team-a", "team-b"} {
		if rows[id]["workspace_id"] != "ws-team" || rows[id]["workspace_name"] != "Team Alpha" || rows[id]["workspace_color"] != "teal" {
			t.Fatalf("%s workspace = %v/%v/%v", id, rows[id]["workspace_id"], rows[id]["workspace_name"], rows[id]["workspace_color"])
		}
	}
	if rows["plus"]["workspace_id"] != "ws-plus" || rows["plus"]["workspace_name"] != nil {
		t.Fatalf("plus row picked up another workspace's label: %v", rows["plus"])
	}
	if _, ok := rows["claude"]["workspace_id"]; ok {
		t.Fatal("non-Codex account exposes a workspace_id")
	}

	if rec := f.put(t, "ws-team", `{"name":"","color":""}`, true); rec.Code != http.StatusOK {
		t.Fatalf("clear status = %d body=%s", rec.Code, rec.Body.String())
	}
	labels, err := f.h.passport.workspaceLabels()
	if err != nil || len(labels) != 0 {
		t.Fatalf("labels after clear = %v, %v; want none", labels, err)
	}
	if _, ok := f.accounts(t)["team-a"]["workspace_name"]; ok {
		t.Fatal("cleared label still shown")
	}
}

func TestWorkspaceLabelRejectsInvalidRequests(t *testing.T) {
	f := newWorkspaceLabelFixture(t)
	for _, tc := range []struct {
		name        string
		workspaceID string
		body        string
		csrf        bool
		want        int
	}{
		{"missing CSRF", "ws-team", `{"name":"x"}`, false, http.StatusForbidden},
		{"unknown workspace", "ws-missing", `{"name":"x"}`, true, http.StatusNotFound},
		{"unknown color", "ws-team", `{"color":"#fff"}`, true, http.StatusBadRequest},
		{"unknown field", "ws-team", `{"name":"x","owner":"y"}`, true, http.StatusBadRequest},
	} {
		if rec := f.put(t, tc.workspaceID, tc.body, tc.csrf); rec.Code != tc.want {
			t.Fatalf("%s: status = %d, want %d (body=%s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
	if labels, _ := f.h.passport.workspaceLabels(); len(labels) != 0 {
		t.Fatalf("rejected requests stored labels: %v", labels)
	}
}
