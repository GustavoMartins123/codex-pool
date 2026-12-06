package secretkey

import (
	"encoding/base64"
	"strings"
	"testing"
)

const randomHex = "3f9a1c7e5b2d8f4061a3c5e7092b4d6f8a1c3e5f7092b4d6e8f0a2c4e6f8b1d3"

func TestClassify(t *testing.T) {
	random := make([]byte, 32)
	for i := range random {
		random[i] = byte(i*37 + 11)
	}
	for raw, want := range map[string]Class{
		"":                         Empty,
		randomHex:                  Random256,
		strings.ToUpper(randomHex): Random256,
		base64.StdEncoding.EncodeToString(random):     Random256,
		base64.URLEncoding.EncodeToString(random):     Random256,
		base64.RawURLEncoding.EncodeToString(random):  Passphrase, // unpadded base64 is indistinguishable from a word
		"correct-horse-battery-staple-and-more-words": Passphrase,
		strings.Repeat("ab", 32):                      Passphrase, // hex of a uniform byte pattern
	} {
		if got := Classify(raw); got != want {
			t.Errorf("Classify(%.12q…) = %s, want %s", raw, got, want)
		}
	}
}

func TestCheckRejectsWeakSecretsWithoutEchoingThem(t *testing.T) {
	for name, raw := range map[string]string{
		"short":          "abc123",
		"placeholder":    "<generate-with-openssl-rand-hex-32-here-please>",
		"changeme":       "changeme-changeme-changeme-changeme",
		"repeated":       strings.Repeat("a", 64),
		"two characters": strings.Repeat("ab", 32),
		"whitespace":     randomHex[:40] + " " + randomHex[:20],
		"word secret":    "secret-0000000000000000000000000000000",
	} {
		err := Check("POOL_JWT_SECRET", raw, 32)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), raw) || (len(raw) > 8 && strings.Contains(err.Error(), raw[:8])) {
			t.Errorf("%s: error echoes the value: %v", name, err)
		}
		if !strings.Contains(err.Error(), "POOL_JWT_SECRET") {
			t.Errorf("%s: error does not name the setting: %v", name, err)
		}
	}
	for _, good := range []string{randomHex, "a-long-passphrase-with-plenty-of-different-letters"} {
		if err := Check("POOL_JWT_SECRET", good, 32); err != nil {
			t.Errorf("rejected a good secret: %v", err)
		}
	}
}

func TestDecode256(t *testing.T) {
	if b, ok := Decode256(randomHex); !ok || len(b) != 32 {
		t.Fatal("hex key not decoded")
	}
	for _, raw := range []string{randomHex[:62], randomHex + "00", "not-hex-at-all", base64.StdEncoding.EncodeToString(make([]byte, 31))} {
		if _, ok := Decode256(raw); ok {
			t.Errorf("%.12q… decoded as 256-bit material", raw)
		}
	}
}
