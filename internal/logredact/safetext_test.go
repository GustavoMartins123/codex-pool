package logredact

import (
	"strings"
	"testing"
)

func TestSafeTextRedactsSecrets(t *testing.T) {
	body := []byte(`{"model":"gpt-5","api_key":"sk-abcdef1234567890abcdef"}`)
	got := SafeText(body)
	if strings.Contains(got, "sk-abcdef") {
		t.Fatalf("SafeText leaked secret: %s", got)
	}
	if !strings.Contains(got, "gpt-5") {
		t.Fatalf("SafeText dropped benign content: %s", got)
	}
}

func TestSafeTextKeepsOneLogLine(t *testing.T) {
	got := SafeText([]byte("first\r\nsecond\nthird"))
	if want := `first\r\nsecond\nthird`; got != want {
		t.Fatalf("SafeText = %q, want %q", got, want)
	}
}
