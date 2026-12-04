package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"codex-pool-proxy/internal/httpwire"

	"go.etcd.io/bbolt"
)

// bucketWorkspaceLabels maps a ChatGPT workspace ID (the chatgpt_account_id
// every member of one Team workspace shares) to the name and colour an
// operator gave it, so accounts of the same workspace read as one group.
const bucketWorkspaceLabels = "workspace_labels"

const maxWorkspaceLabelName = 40

// workspaceLabelColors is the fixed palette the UI knows how to draw; a
// free-form colour would let a label vanish against the dark theme.
var workspaceLabelColors = map[string]bool{
	"amber":  true,
	"coral":  true,
	"rose":   true,
	"violet": true,
	"blue":   true,
	"cyan":   true,
	"teal":   true,
	"lime":   true,
}

type workspaceLabel struct {
	Name      string    `json:"name,omitempty"`
	Color     string    `json:"color,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

func validWorkspaceID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// normalizeWorkspaceLabel trims the name and rejects anything the UI could
// not show safely: control characters, an overlong name, or an unknown colour.
func normalizeWorkspaceLabel(name, color string) (string, string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if utf8.RuneCountInString(name) > maxWorkspaceLabelName {
		return "", "", fmt.Errorf("name must be at most %d characters", maxWorkspaceLabelName)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", "", errors.New("name contains control characters")
		}
	}
	color = strings.ToLower(strings.TrimSpace(color))
	if color != "" && !workspaceLabelColors[color] {
		return "", "", errors.New("unknown color")
	}
	return name, color, nil
}

func (p *PassportStore) workspaceLabels() (map[string]workspaceLabel, error) {
	labels := map[string]workspaceLabel{}
	if p == nil {
		return labels, nil
	}
	err := p.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucketWorkspaceLabels))
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var label workspaceLabel
			if err := json.Unmarshal(v, &label); err != nil {
				return fmt.Errorf("workspace label %s: %w", k, err)
			}
			labels[string(k)] = label
			return nil
		})
	})
	return labels, err
}

// setWorkspaceLabel stores the label, or removes it when both fields are
// empty, and audits the change in the same transaction.
func (p *PassportStore) setWorkspaceLabel(actor, workspaceID, name, color string, now time.Time) error {
	return p.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(bucketWorkspaceLabels))
		if err != nil {
			return err
		}
		if name == "" && color == "" {
			if err := b.Delete([]byte(workspaceID)); err != nil {
				return err
			}
			return p.audit(tx, actor, "workspace.label_cleared", workspaceID, "")
		}
		label := workspaceLabel{Name: name, Color: color, UpdatedAt: now.UTC(), UpdatedBy: actor}
		if err := putJSON(b, workspaceID, label); err != nil {
			return err
		}
		return p.audit(tx, actor, "workspace.label_updated", workspaceID, fmt.Sprintf("name=%q color=%s", name, color))
	})
}

// workspaceVisibleTo reports whether the actor can read at least one Codex
// account of the workspace, so labels only exist for workspaces in the pool.
func (h *proxyHandler) workspaceVisibleTo(actor, workspaceID string) bool {
	for _, a := range h.pool.allAccounts() {
		if a.Type != AccountTypeCodex {
			continue
		}
		a.mu.Lock()
		accountID := a.codex.AccountID
		a.mu.Unlock()
		if accountID == workspaceID && h.passport.authorizeAccount(actor, a, "read") == nil {
			return true
		}
	}
	return false
}

func (h *proxyHandler) handleWorkspaceLabel(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if h.passport == nil || h.pool == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "account authority unavailable")
		return
	}
	workspaceID := r.PathValue("id")
	actor := providerContributionActor(r)
	if !validWorkspaceID(workspaceID) || !h.workspaceVisibleTo(actor, workspaceID) {
		httpwire.RespondJSONError(w, http.StatusNotFound, "workspace not found")
		return
	}
	var body struct {
		Name  string `json:"name"`
		Color string `json:"color"`
	}
	if err := decodeGovernanceJSON(w, r, &body); err != nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid workspace label")
		return
	}
	name, color, err := normalizeWorkspaceLabel(body.Name, body.Color)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.passport.setWorkspaceLabel(actor, workspaceID, name, color, time.Now()); err != nil {
		log.Printf("save workspace label %s: %v", workspaceID, err)
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "failed to save workspace label")
		return
	}
	httpwire.RespondJSON(w, map[string]string{"workspace_id": workspaceID, "name": name, "color": color})
}
