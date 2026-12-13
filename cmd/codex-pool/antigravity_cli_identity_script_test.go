package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"codex-pool-proxy/internal/antigravityversion"
)

type identityRelease struct {
	version string
	binary  []byte
	sha512  string // empty: the archive's real digest
}

func identityArchive(t *testing.T, binary []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(gz)
	if err := archive.WriteHeader(&tar.Header{Name: "antigravity", Mode: 0o755, Size: int64(len(binary))}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func identityManifestServer(t *testing.T, release identityRelease) string {
	t.Helper()
	archive := identityArchive(t, release.binary)
	digest := release.sha512
	if digest == "" {
		sum := sha512.Sum512(archive)
		digest = hex.EncodeToString(sum[:])
	}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			fmt.Fprintf(w, `{"version":%q,"url":%q,"sha512":%q}`, release.version, server.URL+"/cli.tar.gz", digest)
		case "/cli.tar.gz":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL + "/manifest.json"
}

// identityCheckout copies the two files the script edits into a fresh git
// repository.
func identityCheckout(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := []struct {
		source string
		target string
	}{
		{source: repositoryPath(t, "internal", "antigravityversion", "version.go"), target: "internal/antigravityversion/version.go"},
		{source: repositoryPath(t, "cmd", "codex-pool", "admin_antigravity_test.go"), target: "cmd/codex-pool/admin_antigravity_test.go"},
	}
	for _, file := range files {
		content, err := os.ReadFile(file.source)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, file.target)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	identityGit(t, root, "init", "-q", "-b", "main")
	identityGit(t, root, "add", ".")
	identityGit(t, root, "commit", "-q", "-m", "fixture")
	return root
}

func identityGitEnv(t *testing.T) []string {
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+config, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.test",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.test",
	)
}

func identityGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	cmd.Env = identityGitEnv(t)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func runIdentityScript(t *testing.T, args ...string) (string, error) {
	t.Helper()
	script := repositoryPath(t, "scripts", "antigravity-cli-identity.sh")
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Env = identityGitEnv(t)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func TestAntigravityCLIIdentityScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash script")
	}
	for _, tool := range []string{"bash", "curl", "tar", "python3", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	stamped := func(cls ...string) []byte {
		binary := []byte("\x7fELF fixture")
		for _, cl := range cls {
			binary = append(binary, []byte("\x00changelist "+cl+" with baseline "+cl+"\x00")...)
		}
		return binary
	}

	t.Run("prints the verified pair", func(t *testing.T) {
		manifest := identityManifestServer(t, identityRelease{version: "9.9.9", binary: stamped("2000000001", "2000000001")})
		output, err := runIdentityScript(t, "--manifest", manifest)
		if err != nil || !strings.Contains(output, "version=9.9.9\ncl=2000000001\n") {
			t.Fatalf("err=%v output=%s", err, output)
		}
	})

	t.Run("rejects an archive that does not match the manifest digest", func(t *testing.T) {
		manifest := identityManifestServer(t, identityRelease{version: "9.9.9", binary: stamped("2000000001"), sha512: strings.Repeat("0", 128)})
		output, err := runIdentityScript(t, "--manifest", manifest)
		if err == nil || !strings.Contains(output, "SHA-512 mismatch") {
			t.Fatalf("err=%v output=%s", err, output)
		}
	})

	t.Run("rejects a binary with more than one changelist", func(t *testing.T) {
		manifest := identityManifestServer(t, identityRelease{version: "9.9.9", binary: stamped("2000000001", "2000000002")})
		output, err := runIdentityScript(t, "--manifest", manifest)
		if err == nil || !strings.Contains(output, "more than one changelist") {
			t.Fatalf("err=%v output=%s", err, output)
		}
	})

	t.Run("applies the pair and commits it on a new branch", func(t *testing.T) {
		root := identityCheckout(t)
		oldUA := fmt.Sprintf("antigravity/cli/%s (aidev_client; os_type=linux; arch=amd64; cl=%s;", antigravityversion.FallbackClientVersion, antigravityversion.FallbackClientCL)
		before, err := os.ReadFile(filepath.Join(root, "cmd", "codex-pool", "admin_antigravity_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		occurrences := strings.Count(string(before), oldUA)
		if occurrences == 0 {
			t.Fatal("fixture has no User-Agent assertion to update")
		}

		manifest := identityManifestServer(t, identityRelease{version: "9.9.9", binary: stamped("2000000001")})
		output, err := runIdentityScript(t, "--manifest", manifest, "--root", root, "--commit")
		if err != nil {
			t.Fatalf("err=%v output=%s", err, output)
		}
		version, _ := os.ReadFile(filepath.Join(root, "internal/antigravityversion/version.go"))
		if !strings.Contains(string(version), `FallbackClientVersion = "9.9.9"`) || !strings.Contains(string(version), `FallbackClientCL      = "2000000001"`) {
			t.Fatalf("version.go not updated:\n%s", version)
		}
		after, _ := os.ReadFile(filepath.Join(root, "cmd", "codex-pool", "admin_antigravity_test.go"))
		newUA := "antigravity/cli/9.9.9 (aidev_client; os_type=linux; arch=amd64; cl=2000000001;"
		if strings.Contains(string(after), oldUA) || strings.Count(string(after), newUA) != occurrences {
			t.Fatal("User-Agent assertions not updated")
		}
		if branch := identityGit(t, root, "branch", "--show-current"); branch != "chore/antigravity-cli-9.9.9" {
			t.Fatalf("branch = %q", branch)
		}
		if subject := identityGit(t, root, "log", "-1", "--format=%s"); subject != "Pin Antigravity CLI identity to 9.9.9 (cl 2000000001)" {
			t.Fatalf("commit = %q", subject)
		}
		if status := identityGit(t, root, "status", "--porcelain"); status != "" {
			t.Fatalf("uncommitted changes: %s", status)
		}

		output, err = runIdentityScript(t, "--manifest", manifest, "--root", root, "--apply")
		if err != nil || !strings.Contains(output, "already pins 9.9.9") {
			t.Fatalf("second run: err=%v output=%s", err, output)
		}
	})

	t.Run("refuses to commit over local changes", func(t *testing.T) {
		root := identityCheckout(t)
		path := filepath.Join(root, "cmd", "codex-pool", "admin_antigravity_test.go")
		if err := os.WriteFile(path, []byte("package main\n// local edit\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		manifest := identityManifestServer(t, identityRelease{version: "9.9.9", binary: stamped("2000000001")})
		output, err := runIdentityScript(t, "--manifest", manifest, "--root", root, "--commit")
		if err == nil || !strings.Contains(output, "commit or stash local changes") {
			t.Fatalf("err=%v output=%s", err, output)
		}
		if branch := identityGit(t, root, "branch", "--show-current"); branch != "main" {
			t.Fatalf("switched to %q despite local changes", branch)
		}
	})
}
