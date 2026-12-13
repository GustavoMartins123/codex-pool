package dispatch

// SelectionMode identifies the account-selection policy for one dispatch
// attempt. The proxy edge owns the account pool and executes the selected
// policy.
type SelectionMode uint8

const (
	SelectionRegular SelectionMode = iota
	SelectionImageFanout
	SelectionPreferredImage
	SelectionCyberAccess
)

// SelectionRequest contains the transport-independent facts that affect
// dispatch policy. Attempt numbers are one-based, as they are in the proxy
// dispatch loop.
type SelectionRequest struct {
	ImageGeneration  bool
	ImageFanout      bool
	Attempt          int
	CyberAccessRetry bool
}

// SelectionPlan describes the ordered policies the edge should execute for an
// attempt. The final policy is terminal, even when it finds no account.
type SelectionPlan struct {
	Modes []SelectionMode
}

// PlanSelection preserves the dispatch ordering used by the proxy. The first
// attempt of an image request has priority over a cyber-access retry.
func PlanSelection(req SelectionRequest) SelectionPlan {
	if req.ImageGeneration && req.Attempt == 1 {
		modes := []SelectionMode{SelectionPreferredImage}
		if req.ImageFanout {
			modes[0] = SelectionImageFanout
		}
		if req.CyberAccessRetry {
			return SelectionPlan{Modes: append(modes, SelectionCyberAccess)}
		}
		return SelectionPlan{Modes: append(modes, SelectionRegular)}
	}
	if req.CyberAccessRetry {
		return SelectionPlan{Modes: []SelectionMode{SelectionCyberAccess}}
	}
	return SelectionPlan{Modes: []SelectionMode{SelectionRegular}}
}

// AttemptBudget applies the proxy's configured, per-provider, and total-pool
// limits without consulting mutable pool state.
func AttemptBudget(configured, providerCount, poolCount int) int {
	if configured <= 0 {
		configured = 1
	}
	if providerCount > configured {
		configured = providerCount
	}
	if poolCount > 0 && configured > poolCount {
		configured = poolCount
	}
	return configured
}
