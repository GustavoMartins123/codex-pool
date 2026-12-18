package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAntigravityCommandSetupKeepsAgyAndInstallsAgyPool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash script semantics are verified on Linux and CI")
	}
	t.Setenv("POOL_JWT_SECRET", "test-secret-key-12345678901234567890")
	t.Setenv("PUBLIC_URL", "")
	h, nonce := newSetupScriptHandler(t)
	rr := httptest.NewRecorder()
	h.serveAntigravitySetupScript(rr, httptest.NewRequest(http.MethodGet, "http://example.com/setup/antigravity/"+nonce+"?mode=command", nil))
	if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/x-shellscript") || rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v", rr.Code, rr.Header())
	}
	script := rr.Body.String()

	home := t.TempDir()
	profiles := map[string]string{".zshrc": "export EDITOR=vim\n", ".bashrc": "export PAGER=less\n"}
	for name, content := range profiles {
		if err := os.WriteFile(filepath.Join(home, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	agySettings := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(agySettings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agySettings, []byte("{\n  \"theme\": \"dark\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	record := filepath.Join(t.TempDir(), "agy-call")
	fakeAgy := "#!/bin/bash\nprintf 'key=%s\\nurl=%s\\nheaders=%s\\nlegacy_key=%s\\nargs=%s\\n' \"$AGY_LLM_GATEWAY_API_KEY\" \"$AGY_LLM_GATEWAY_URL\" \"$AGY_LLM_GATEWAY_HEADERS\" \"$GEMINI_API_KEY\" \"$*\" > " + record + "\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "agy"), []byte(fakeAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, "PATH=" + fakeBin + ":/usr/bin:/bin", "SHELL=/bin/bash"}

	for run := 0; run < 2; run++ {
		cmd := exec.Command("bash")
		cmd.Stdin = strings.NewReader(script)
		cmd.Env = env
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("run %d: %v\n%s", run, err, output)
		}
		if !strings.Contains(string(output), "Add "+filepath.Join(home, ".local", "bin")+" to your PATH") || strings.Contains(string(output), "Plain agy still uses the pool") {
			t.Fatalf("run %d output:\n%s", run, output)
		}
	}

	for name, content := range profiles {
		if got := string(mustReadFile(t, filepath.Join(home, name))); got != content {
			t.Fatalf("%s changed:\n%s", name, got)
		}
	}
	if got := string(mustReadFile(t, agySettings)); got != "{\n  \"theme\": \"dark\"\n}\n" {
		t.Fatalf("agy settings.json changed:\n%s", got)
	}
	envFile := filepath.Join(home, ".config", "codex-pool", "agy.env")
	info, err := os.Stat(envFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("agy.env mode = %v err=%v, want 0600", info, err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(home, ".config", "codex-pool", ".*")); len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}

	wrapper := filepath.Join(home, ".local", "bin", "agy-pool")
	cmd := exec.Command(wrapper, "-p", "hello")
	cmd.Env = env
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("agy-pool: %v\n%s", err, output)
	}
	call := string(mustReadFile(t, record))
	settingsFile := filepath.Join(home, ".config", "codex-pool", "agy-settings.json")
	// Gateway mode: the wrapper passes the pool key, the pool address and the
	// request marker, and never the API key mode variables.
	if !strings.Contains(call, "key=AIzaSy-pool-v2.") || !strings.Contains(call, "url=http://example.com\n") || !strings.Contains(call, "headers=X-Pool-Client: antigravity\n") || !strings.Contains(call, "legacy_key=\n") || !strings.Contains(call, "args=--settings "+settingsFile+" -p hello\n") {
		t.Fatalf("agy-pool ran agy with:\n%s", call)
	}
	// --settings merges over agy's own settings.json, so null undoes the API
	// key mode an earlier pool setup may have selected there.
	if got := string(mustReadFile(t, settingsFile)); !strings.Contains(got, `"modelProvider": null`) {
		t.Fatalf("agy-settings.json = %s", got)
	}
}

func TestAntigravityCommandSetupWarnsWhenAgyStillUsesThePool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash script semantics are verified on Linux and CI")
	}
	t.Setenv("POOL_JWT_SECRET", "test-secret-key-12345678901234567890")
	h, nonce := newSetupScriptHandler(t)
	rr := httptest.NewRecorder()
	h.serveAntigravitySetupScript(rr, httptest.NewRequest(http.MethodGet, "http://example.com/setup/antigravity/"+nonce+"?mode=command", nil))
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".bashrc"), []byte("# >>> Antigravity Pool Configuration >>>\nexport GEMINI_API_KEY=x\n# <<< Antigravity Pool Configuration <<<\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash")
	cmd.Stdin = strings.NewReader(rr.Body.String())
	cmd.Env = []string{"HOME=" + home, "PATH=" + filepath.Join(home, ".local", "bin") + ":/usr/bin:/bin"}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	text := string(output)
	if !strings.Contains(text, "Plain agy still uses the pool: an earlier setup configured it in "+filepath.Join(home, ".bashrc")) || strings.Contains(text, "to your PATH") || !strings.Contains(text, "Antigravity CLI is not installed") {
		t.Fatalf("output:\n%s", text)
	}
}

func TestAntigravityCommandSetupRefusesPowerShellWithoutSpendingTheLink(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret-key-12345678901234567890")
	h, nonce := newSetupScriptHandler(t)
	rr := httptest.NewRecorder()
	h.serveAntigravitySetupScript(rr, httptest.NewRequest(http.MethodGet, "http://example.com/setup/antigravity/"+nonce+"?mode=command&shell=powershell", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
	rr = httptest.NewRecorder()
	h.serveAntigravitySetupScript(rr, httptest.NewRequest(http.MethodGet, "http://example.com/setup/antigravity/"+nonce+"?mode=command", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("the refused request spent the link: status %d", rr.Code)
	}
}
