package httpwire

import (
	"encoding/json"
	"net/http"
)

// RespondJSON writes v as a JSON body with the current status (200 unless
// the caller already wrote a header).
func RespondJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	_ = enc.Encode(v)
}

// RespondJSONError writes {"error": msg} with the given status code.
func RespondJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
