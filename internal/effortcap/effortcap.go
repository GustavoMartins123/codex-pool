package effortcap

import (
	"encoding/json"
	"strings"
	"sync"

	"codex-pool-proxy/internal/poolid"
)

// effortRank orders Codex reasoning efforts from cheapest to most
// expensive. Reasoning tokens bill as output, so an uncapped xhigh client
// burns subscription quota far faster than its request count suggests.
// Unranked values (unknown future efforts) are left untouched.
var effortRank = map[string]int{
	"none":    0,
	"minimal": 1,
	"low":     2,
	"medium":  3,
	"high":    4,
	"xhigh":   5,
	"max":     6,
}

// Cap clamps Codex reasoning effort for specific principals and
// origins. Matching is by pool user ID (with or without the "-c-" client
// suffix) and by raw client IP, so a single noisy machine can be capped
// without affecting the rest of that principal's clients.
type Cap struct {
	mu           sync.RWMutex
	users        map[string]string
	origins      map[string]string
	dynamicUsers map[string]string
	// parents maps a principal to the one whose caps it also inherits, such
	// as a guest to the member that issued its pass.
	parents map[string]string
}

func New(users, origins map[string]string) *Cap {
	c := &Cap{
		dynamicUsers: make(map[string]string),
	}
	c.Reload(users, origins)
	return c
}

func (c *Cap) Reload(users, origins map[string]string) {
	normalized := func(cfg map[string]string) map[string]string {
		out := make(map[string]string, len(cfg))
		for key, effort := range cfg {
			key = strings.ToLower(strings.TrimSpace(key))
			effort = strings.ToLower(strings.TrimSpace(effort))
			if key == "" || effort == "" {
				continue
			}
			if _, ok := effortRank[effort]; !ok {
				continue
			}
			out[key] = effort
		}
		return out
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.users = normalized(users)
	c.origins = normalized(origins)
}

func (c *Cap) SetDynamicUser(userID, effort string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dynamicUsers == nil {
		c.dynamicUsers = make(map[string]string)
	}
	userID = strings.ToLower(strings.TrimSpace(userID))
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" {
		delete(c.dynamicUsers, userID)
		return
	}
	if _, ok := effortRank[effort]; ok {
		c.dynamicUsers[userID] = effort
	}
}

// SetParent makes userID also honour every cap of parent. An empty parent
// removes the link.
func (c *Cap) SetParent(userID, parent string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	userID = strings.ToLower(strings.TrimSpace(userID))
	parent = strings.ToLower(strings.TrimSpace(parent))
	if userID == "" {
		return
	}
	if parent == "" || parent == userID {
		delete(c.parents, userID)
		return
	}
	if c.parents == nil {
		c.parents = make(map[string]string)
	}
	c.parents[userID] = parent
}

// LimitFor returns the strictest configured cap for this identity, or "" when
// the request is unrestricted. A principal-wide rule and a per-client or
// per-IP rule can both match; the cheaper effort wins.
func (c *Cap) LimitFor(userID, clientIP string) string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.users) == 0 && len(c.origins) == 0 && len(c.dynamicUsers) == 0 {
		// Parents only point at caps held in these maps.
		return ""
	}

	best := ""
	consider := func(candidate string) {
		if candidate == "" {
			return
		}
		if best == "" || effortRank[candidate] < effortRank[best] {
			best = candidate
		}
	}

	if userID = strings.ToLower(strings.TrimSpace(userID)); userID != "" {
		consider(c.users[userID])
		consider(c.dynamicUsers[userID])
		principalLower := userID
		// A credential-scoped ID ("principal-c-client") must also honor a rule
		// written against the bare principal.
		if principal, _ := poolid.Split(userID); principal != userID {
			principalLower = strings.ToLower(principal)
			consider(c.users[principalLower])
			consider(c.dynamicUsers[principalLower])
		}
		if parent := c.parents[principalLower]; parent != "" {
			consider(c.users[parent])
			consider(c.dynamicUsers[parent])
		}
	}
	if clientIP = strings.ToLower(strings.TrimSpace(clientIP)); clientIP != "" {
		consider(c.origins[clientIP])
	}
	return best
}

// capValue clamps obj["reasoning"]["effort"] to limit. It reports
// the effort that was replaced so callers can log the override, and whether
// the object changed.
func capValue(obj map[string]any, limit string) (previous string, changed bool) {
	if obj == nil || limit == "" {
		return "", false
	}
	ceiling, ok := effortRank[limit]
	if !ok {
		return "", false
	}
	reasoning, _ := obj["reasoning"].(map[string]any)
	if reasoning == nil {
		return "", false
	}
	current, _ := reasoning["effort"].(string)
	current = strings.ToLower(strings.TrimSpace(current))
	if current == "" {
		return "", false
	}
	rank, known := effortRank[current]
	if !known || rank <= ceiling {
		return "", false
	}
	reasoning["effort"] = limit
	obj["reasoning"] = reasoning
	return current, true
}

// CapBody clamps reasoning effort in a flat Responses body or a
// nested websocket "response.create" envelope. The body is returned unchanged
// when no cap applies, so non-matching traffic pays no re-encoding cost.
func CapBody(body []byte, limit string) (out []byte, previous string, changed bool) {
	if len(body) == 0 || limit == "" {
		return body, "", false
	}
	// Avoid decoding large agent transcripts that carry no effort field.
	if !strings.Contains(string(body), `"effort"`) {
		return body, "", false
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, "", false
	}

	previous, changed = capValue(obj, limit)
	if response, ok := obj["response"].(map[string]any); ok {
		nestedPrev, nestedChanged := capValue(response, limit)
		if nestedChanged {
			obj["response"] = response
			changed = true
			if previous == "" {
				previous = nestedPrev
			}
		}
	}
	if !changed {
		return body, "", false
	}

	encoded, err := json.Marshal(obj)
	if err != nil {
		return body, "", false
	}
	return encoded, previous, true
}

// Known reports whether effort is a ranked reasoning effort.
func Known(effort string) bool {
	_, ok := effortRank[effort]
	return ok
}

// Exceeds reports whether effort ranks above limit. Unranked values rank as
// the cheapest effort.
func Exceeds(effort, limit string) bool {
	return effortRank[effort] > effortRank[limit]
}
