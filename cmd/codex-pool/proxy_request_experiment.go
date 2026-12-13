package main

import (
	"net/http"
	"time"

	"codex-pool-proxy/internal/requestjson"
	"codex-pool-proxy/internal/requestlog"
)

// assignRequestExperiment places the request in the experiment configured
// for its model, keyed by its conversation or, without one, by its caller,
// and rewrites the model when the assignment names another one. The pool's
// own traffic shadows skip experiments, and so do operators and admins who
// send X-Pool-Canary-Bypass.
func (h *proxyHandler) assignRequestExperiment(r *http.Request, requestedModel string, bodyBytes []byte, internalShadow bool, conversationID, userID, originID, reqID string) (*experimentAssignment, string, []byte) {
	canaryBypass := internalShadow
	if r.Header.Get("X-Pool-Canary-Bypass") != "" {
		if h.isOperatorOrAdmin(r) {
			canaryBypass = true
		}
	}
	var experiment *experimentAssignment
	if h.experiments != nil && !canaryBypass {
		experimentKey := conversationID
		if experimentKey == "" {
			experimentKey = firstNonEmpty(userID, originID, reqID)
		}
		experiment = h.experiments.Assign(requestedModel, experimentKey)
		if experiment != nil && experiment.Model != requestedModel {
			requestedModel = experiment.Model
			if rewritten := requestjson.RewriteModel(bodyBytes, requestedModel); rewritten != nil {
				bodyBytes = rewritten
			}
		}
	}
	return experiment, requestedModel, bodyBytes
}

// observeRequestExperiment starts the experiment's shadow when the client's
// policy allows its candidate, labels the response with the experiment and
// variant, and returns the writer that measures the response. finish records
// the observation and must run once the response is done.
func (h *proxyHandler) observeRequestExperiment(w http.ResponseWriter, r *http.Request, bodyBytes []byte, experiment *experimentAssignment, admission *policyAdmission, userID, reqID string, rt requestlog.Runtime) (http.ResponseWriter, func()) {
	shadowAllowed := admission == nil || admission.CheckModel(experiment.Rule.Candidate) == nil
	if shadowAllowed {
		h.maybeStartShadow(r, bodyBytes, experiment, userID, reqID, rt)
	}
	experimentStarted := time.Now()
	experimentWriter := &experimentResponseWriter{ResponseWriter: w}
	w = experimentWriter
	w.Header().Set("X-Pool-Experiment", experiment.Name)
	w.Header().Set("X-Pool-Variant", experiment.Variant)
	toolRequest := requestUsesTools(bodyBytes)
	return w, func() {
		status := experimentWriter.status
		if status == 0 {
			status = http.StatusServiceUnavailable
		}
		ttft := time.Duration(0)
		if !experimentWriter.firstWrite.IsZero() {
			ttft = experimentWriter.firstWrite.Sub(experimentStarted)
		}
		h.experiments.Record(experiment.Name, experiment.Variant, ExperimentObservation{
			Status: status, Duration: time.Since(experimentStarted), TTFT: ttft,
			ResponseBytes: experimentWriter.bytes, StreamError: status >= 500,
			ToolRequest: toolRequest,
		})
	}
}
