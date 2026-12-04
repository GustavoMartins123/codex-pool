package clientip

import (
	"net/http/httptest"
	"testing"
)

// resolveThroughProxy models Traefik on the pool's container network: it
// reaches us from a trusted peer and records, in X-Forwarded-For, the address
// that connected to it.
func resolveThroughProxy(t *testing.T, s Settings, forwardedFor, cfConnectingIP string) string {
	t.Helper()
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:443"
	if forwardedFor != "" {
		r.Header.Set("X-Forwarded-For", forwardedFor)
	}
	if cfConnectingIP != "" {
		r.Header.Set("CF-Connecting-IP", cfConnectingIP)
	}
	ip, err := s.ResolveClientIP(r)
	if err != nil {
		t.Fatal(err)
	}
	return ip
}

func trustingProxy(t *testing.T) Settings {
	t.Helper()
	s, err := ParseSettings(nil, nil, []string{"10.0.0.0/24"}, false)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCloudflareHeaderIgnoredWhenOriginIsReachedDirectly(t *testing.T) {
	s := trustingProxy(t)
	// An attacker connects to the origin IP; Traefik records the attacker as
	// the hop, and the forged header must not replace it.
	for _, forged := range []string{"192.0.2.10", "192.0.2.11", "127.0.0.1"} {
		if got := resolveThroughProxy(t, s, "203.0.113.50", forged); got != "203.0.113.50" {
			t.Fatalf("forged CF-Connecting-IP %s resolved to %s, want the direct hop", forged, got)
		}
	}
	// Even a malformed header from a non-Cloudflare hop is ignored, not an error.
	if got := resolveThroughProxy(t, s, "203.0.113.50", "not-an-ip"); got != "203.0.113.50" {
		t.Fatalf("malformed header from a direct hop resolved to %s", got)
	}
}

func TestCloudflareHeaderHonouredFromCloudflareEdges(t *testing.T) {
	s := trustingProxy(t)
	if got := resolveThroughProxy(t, s, "162.158.10.20", "198.51.100.7"); got != "198.51.100.7" {
		t.Fatalf("IPv4 Cloudflare edge: got %s", got)
	}
	if got := resolveThroughProxy(t, s, "2606:4700:10::6816:1", "2001:db8::7"); got != "2001:db8::7" {
		t.Fatalf("IPv6 Cloudflare edge: got %s", got)
	}
	// Without the header, the Cloudflare edge itself is the hop.
	if got := resolveThroughProxy(t, s, "162.158.10.20", ""); got != "162.158.10.20" {
		t.Fatalf("Cloudflare edge without header: got %s", got)
	}
}

func TestCloudflareRangesFollowTheEnvironment(t *testing.T) {
	t.Setenv(CloudflareEnv, "none")
	if got := resolveThroughProxy(t, trustingProxy(t), "162.158.10.20", "198.51.100.7"); got != "162.158.10.20" {
		t.Fatalf("with Cloudflare disabled the header was honoured: %s", got)
	}

	t.Setenv(CloudflareEnv, "203.0.113.0/24")
	if got := resolveThroughProxy(t, trustingProxy(t), "203.0.113.50", "198.51.100.7"); got != "198.51.100.7" {
		t.Fatalf("custom edge range was not honoured: %s", got)
	}
	if got := resolveThroughProxy(t, trustingProxy(t), "162.158.10.20", "198.51.100.7"); got != "162.158.10.20" {
		t.Fatalf("default ranges still applied after an override: %s", got)
	}

	t.Setenv(CloudflareEnv, "not-a-cidr")
	if _, err := ParseSettings(nil, nil, nil, false); err == nil {
		t.Fatal("a malformed Cloudflare range was accepted")
	}
}
