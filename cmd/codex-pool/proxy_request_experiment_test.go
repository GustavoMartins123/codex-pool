package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"codex-pool-proxy/internal/requestlog"
)

const experimentTestName = "gpt-5.6-sol->gpt-5.4"

// experimentKeys returns a key the half canary puts in the canary variant and
// one it keeps in the control variant.
func experimentKeys(t *testing.T) (canary, control string) {
	t.Helper()
	for i := 0; canary == "" || control == ""; i++ {
		key := fmt.Sprintf("key-%d", i)
		if stableExperimentBucket(key+"|"+experimentTestName) < 50 {
			canary = firstNonEmpty(canary, key)
		} else {
			control = firstNonEmpty(control, key)
		}
	}
	return canary, control
}

func experimentTestHandler(t *testing.T, percent float64) *proxyHandler {
	t.Helper()
	tracker, err := newExperimentTracker(testUsageStore(t).db, ExperimentsConfig{Canary: map[string]CanaryConfig{
		"gpt-5.6-sol": {Candidate: "gpt-5.4", Percent: percent},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return &proxyHandler{cfg: &config{adminToken: "admin-secret"}, experiments: tracker}
}

func TestAssignRequestExperimentRewritesTheModel(t *testing.T) {
	h := experimentTestHandler(t, 100)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	experiment, model, body := h.assignRequestExperiment(r, "gpt-5.6-sol", []byte(`{"model":"gpt-5.6-sol"}`), false, "conv", "user", "origin", "req")
	if experiment == nil || experiment.Name != experimentTestName || experiment.Variant != "canary" {
		t.Fatalf("experiment = %+v", experiment)
	}
	if model != "gpt-5.4" || bodyModel(t, body) != "gpt-5.4" {
		t.Fatalf("model = %q body = %s", model, body)
	}

	experiment, model, body = h.assignRequestExperiment(r, "gpt-5.5", []byte(`{"model":"gpt-5.5"}`), false, "conv", "user", "origin", "req")
	if experiment != nil || model != "gpt-5.5" || bodyModel(t, body) != "gpt-5.5" {
		t.Fatalf("model without an experiment: %+v %q %s", experiment, model, body)
	}
}

func TestAssignRequestExperimentControlKeepsTheModel(t *testing.T) {
	h := experimentTestHandler(t, 0)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	experiment, model, body := h.assignRequestExperiment(r, "gpt-5.6-sol", []byte(`{"model":"gpt-5.6-sol"}`), false, "conv", "user", "origin", "req")
	if experiment == nil || experiment.Variant != "control" || model != "gpt-5.6-sol" || bodyModel(t, body) != "gpt-5.6-sol" {
		t.Fatalf("experiment = %+v model = %q body = %s", experiment, model, body)
	}
}

func TestAssignRequestExperimentKey(t *testing.T) {
	h := experimentTestHandler(t, 50)
	canary, control := experimentKeys(t)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	for _, tc := range []struct {
		name                              string
		conversation, user, origin, reqID string
		wantVariant                       string
	}{
		{"conversation first", canary, control, control, control, "canary"},
		{"conversation first, control", control, canary, canary, canary, "control"},
		{"then the user", "", canary, control, control, "canary"},
		{"then the user, control", "", control, canary, canary, "control"},
		{"then the origin", "", "", canary, control, "canary"},
		{"then the request", "", "", "", canary, "canary"},
		{"then the request, control", "", "", "", control, "control"},
	} {
		experiment, _, _ := h.assignRequestExperiment(r, "gpt-5.6-sol", []byte(`{"model":"gpt-5.6-sol"}`), false, tc.conversation, tc.user, tc.origin, tc.reqID)
		if experiment == nil || experiment.Variant != tc.wantVariant {
			t.Fatalf("%s: experiment = %+v, want variant %s", tc.name, experiment, tc.wantVariant)
		}
	}
}

func TestAssignRequestExperimentBypass(t *testing.T) {
	h := experimentTestHandler(t, 100)
	body := []byte(`{"model":"gpt-5.6-sol"}`)
	for _, tc := range []struct {
		name           string
		header         map[string]string
		internalShadow bool
		wantAssigned   bool
	}{
		{"traffic shadow", nil, true, false},
		{"operator bypass", map[string]string{"X-Pool-Canary-Bypass": "1", "X-Admin-Token": "admin-secret"}, false, false},
		{"bypass without operator rights", map[string]string{"X-Pool-Canary-Bypass": "1"}, false, true},
		{"admin token without bypass", map[string]string{"X-Admin-Token": "admin-secret"}, false, true},
	} {
		r := modelRouteRequest(tc.header)
		experiment, model, _ := h.assignRequestExperiment(r, "gpt-5.6-sol", body, tc.internalShadow, "conv", "user", "origin", "req")
		if (experiment != nil) != tc.wantAssigned {
			t.Fatalf("%s: experiment = %+v", tc.name, experiment)
		}
		if !tc.wantAssigned && model != "gpt-5.6-sol" {
			t.Fatalf("%s: model = %q", tc.name, model)
		}
	}

	h.experiments = nil
	if experiment, model, _ := h.assignRequestExperiment(modelRouteRequest(nil), "gpt-5.6-sol", body, false, "conv", "user", "origin", "req"); experiment != nil || model != "gpt-5.6-sol" {
		t.Fatalf("without experiments: %+v %q", experiment, model)
	}
}

func TestObserveRequestExperimentRecordsTheResponse(t *testing.T) {
	h := experimentTestHandler(t, 100)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	experiment, _, body := h.assignRequestExperiment(r, "gpt-5.6-sol", []byte(`{"model":"gpt-5.6-sol","tools":[{"type":"function","name":"read"}]}`), false, "conv", "user", "origin", "req")
	recorder := httptest.NewRecorder()
	w, finish := h.observeRequestExperiment(recorder, r, body, experiment, nil, "user", "req", requestlog.System())
	if recorder.Header().Get("X-Pool-Experiment") != experimentTestName || recorder.Header().Get("X-Pool-Variant") != "canary" {
		t.Fatalf("headers = %v", recorder.Header())
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("0123456789abcdef"))
	finish()
	if recorder.Code != http.StatusOK || recorder.Body.String() != "0123456789abcdef" {
		t.Fatalf("response = %d %q", recorder.Code, recorder.Body.String())
	}
	metrics, err := h.experiments.Metrics()
	if err != nil {
		t.Fatal(err)
	}
	if len(metrics) != 1 {
		t.Fatalf("metrics = %+v", metrics)
	}
	got := metrics[0]
	if got.Experiment != experimentTestName || got.Variant != "canary" || got.Requests != 1 || got.Successes != 1 ||
		got.ToolRequests != 1 || got.ResponseBytes != 16 || got.LastStatus != http.StatusOK {
		t.Fatalf("metrics = %+v", got)
	}
}

func TestObserveRequestExperimentWithoutAnswerCountsAFailure(t *testing.T) {
	h := experimentTestHandler(t, 100)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	experiment, _, body := h.assignRequestExperiment(r, "gpt-5.6-sol", []byte(`{"model":"gpt-5.6-sol"}`), false, "conv", "user", "origin", "req")
	_, finish := h.observeRequestExperiment(httptest.NewRecorder(), r, body, experiment, nil, "user", "req", requestlog.System())
	finish()
	metrics, err := h.experiments.Metrics()
	if err != nil {
		t.Fatal(err)
	}
	if len(metrics) != 1 || metrics[0].Failures != 1 || metrics[0].StreamErrors != 1 || metrics[0].LastStatus != http.StatusServiceUnavailable {
		t.Fatalf("metrics = %+v", metrics)
	}
}
