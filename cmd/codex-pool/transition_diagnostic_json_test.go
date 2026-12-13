package main

import (
	"encoding/json"
	"testing"

	"codex-pool-proxy/internal/errclass"
)

func TestTransitionDiagnosticErrorClassJSON(t *testing.T) {
	encoded, err := json.Marshal(TransitionDiagnostic{ErrorClass: errclass.ProviderQuota})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["error_class"] != "quota" {
		t.Fatalf("error_class = %#v in %s", fields["error_class"], encoded)
	}

	var decoded TransitionDiagnostic
	if err := json.Unmarshal([]byte(`{"error_class":"context"}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ErrorClass != errclass.ProviderContext {
		t.Fatalf("decoded error class = %q", decoded.ErrorClass)
	}
}
