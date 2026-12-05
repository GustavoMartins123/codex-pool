package main

import (
	"encoding/json"
	"errors"
	"net/http"
)

// Limits for JSON request bodies of the pool's own endpoints. Proxied model
// requests are bounded elsewhere and never pass through decodeJSONBody.
const (
	// formJSONBodyLimit covers small forms: names, notes, IDs and API keys.
	formJSONBodyLimit = 64 << 10
	// credentialJSONBodyLimit covers pasted provider credential files.
	credentialJSONBodyLimit = 1 << 20
)

// decodeJSONBody decodes at most limit bytes of the request body into v.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v)
}

// jsonBodyStatus is the status for a failed decodeJSONBody: 413 when the body
// exceeded its limit, 400 otherwise.
func jsonBodyStatus(err error) int {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}
