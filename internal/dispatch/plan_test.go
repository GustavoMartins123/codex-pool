package dispatch

import "testing"

func TestAttemptBudget(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		configured, provider, pool int
		want                       int
	}{
		{name: "minimum configured", configured: 0, want: 1},
		{name: "provider count expands", configured: 2, provider: 4, want: 4},
		{name: "pool count caps", configured: 8, provider: 4, pool: 3, want: 3},
		{name: "empty pool does not cap", configured: 4, pool: 0, want: 4},
		{name: "provider count remains capped", configured: 2, provider: 4, pool: 3, want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AttemptBudget(tc.configured, tc.provider, tc.pool); got != tc.want {
				t.Fatalf("AttemptBudget(%d, %d, %d) = %d, want %d", tc.configured, tc.provider, tc.pool, got, tc.want)
			}
		})
	}
}

func TestPlanSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		request   SelectionRequest
		wantModes []SelectionMode
	}{
		{name: "regular", wantModes: []SelectionMode{SelectionRegular}},
		{name: "image fanout then regular", request: SelectionRequest{ImageGeneration: true, ImageFanout: true, Attempt: 1}, wantModes: []SelectionMode{SelectionImageFanout, SelectionRegular}},
		{name: "image fanout then cyber", request: SelectionRequest{ImageGeneration: true, ImageFanout: true, Attempt: 1, CyberAccessRetry: true}, wantModes: []SelectionMode{SelectionImageFanout, SelectionCyberAccess}},
		{name: "preferred image then cyber", request: SelectionRequest{ImageGeneration: true, Attempt: 1, CyberAccessRetry: true}, wantModes: []SelectionMode{SelectionPreferredImage, SelectionCyberAccess}},
		{name: "preferred image then regular", request: SelectionRequest{ImageGeneration: true, Attempt: 1}, wantModes: []SelectionMode{SelectionPreferredImage, SelectionRegular}},
		{name: "cyber retry after image attempt", request: SelectionRequest{ImageGeneration: true, Attempt: 2, CyberAccessRetry: true}, wantModes: []SelectionMode{SelectionCyberAccess}},
		{name: "cyber retry", request: SelectionRequest{CyberAccessRetry: true}, wantModes: []SelectionMode{SelectionCyberAccess}},
		{name: "later image attempt regular", request: SelectionRequest{ImageGeneration: true, Attempt: 2}, wantModes: []SelectionMode{SelectionRegular}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PlanSelection(tc.request)
			if len(got.Modes) != len(tc.wantModes) {
				t.Fatalf("PlanSelection(%+v) = %+v, want modes=%v", tc.request, got, tc.wantModes)
			}
			for i, mode := range got.Modes {
				if mode != tc.wantModes[i] {
					t.Fatalf("PlanSelection(%+v) = %+v, want modes=%v", tc.request, got, tc.wantModes)
				}
			}
		})
	}
}
