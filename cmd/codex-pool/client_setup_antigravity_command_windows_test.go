package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Setup page's Windows agy-pool one-liner, run as an operator would paste
// it, against a stand-in for the one-time JSON config.
func TestAntigravityCommandPowerShellInstallsAgyPool(t *testing.T) {
	snippet, err := os.ReadFile(repositoryPath(t, "web", "src", "pages", "setup-snippets", "antigravity-command.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	config := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_key":"AIzaSy-pool-v2.test","base_url":"http://pool.example","settings_file":"~/.gemini/antigravity-cli/settings.json","settings":{"modelProvider":"gemini"},"env":{"GEMINI_API_KEY":"AIzaSy-pool-v2.test","GOOGLE_GEMINI_BASE_URL":"http://pool.example"}}`))
	}))
	defer config.Close()

	home := t.TempDir()
	fakeBin := t.TempDir()
	fakeAgy := "@echo off\r\n> \"%~dp0call.txt\" echo key=%GEMINI_API_KEY%\r\n>> \"%~dp0call.txt\" echo url=%GOOGLE_GEMINI_BASE_URL%\r\n>> \"%~dp0call.txt\" echo args=%*\r\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "agy.cmd"), []byte(fakeAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "USERPROFILE="+home, "PATH="+fakeBin+";"+os.Getenv("PATH"))

	command := strings.Replace(strings.TrimSpace(string(snippet)), "__CONFIG_URL__", config.URL, 1)
	for run := 0; run < 2; run++ {
		install := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", command)
		install.Env = env
		output, err := install.CombinedOutput()
		if err != nil {
			t.Fatalf("install run %d: %v\n%s", run, err, output)
		}
		if !strings.Contains(string(output), "agy keeps its own settings and sign-in") {
			t.Fatalf("install run %d output:\n%s", run, output)
		}
	}

	configDir := filepath.Join(home, ".config", "codex-pool")
	if got := string(mustReadFile(t, filepath.Join(configDir, "agy.env"))); !strings.Contains(got, "GEMINI_API_KEY=AIzaSy-pool-v2.test") || !strings.Contains(got, "GOOGLE_GEMINI_BASE_URL=http://pool.example") {
		t.Fatalf("agy.env = %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini")); !os.IsNotExist(err) {
		t.Fatalf("the agy-pool setup touched agy's own settings: %v", err)
	}

	run := exec.Command("cmd.exe", "/c", filepath.Join(fakeBin, "agy-pool.cmd"), "-p", "hello")
	run.Env = env
	if output, err := run.CombinedOutput(); err != nil {
		t.Fatalf("agy-pool: %v\n%s", err, output)
	}
	call := string(mustReadFile(t, filepath.Join(fakeBin, "call.txt")))
	settings := filepath.Join(configDir, "agy-settings.json")
	for _, want := range []string{"key=AIzaSy-pool-v2.test", "url=http://pool.example", `args=--settings "` + settings + `" -p hello`} {
		if !strings.Contains(call, want) {
			t.Fatalf("agy-pool ran agy with %q, missing %q", call, want)
		}
	}
	if got := string(mustReadFile(t, settings)); !strings.Contains(got, "modelProvider") || !strings.Contains(got, "gemini") {
		t.Fatalf("agy-settings.json = %q", got)
	}
}
