package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/envfile"
)

func TestStartupEnvFlags(t *testing.T) {
	t.Chdir(t.TempDir())
	var help bytes.Buffer
	if err := prepareStartupEnvironment([]string{"-help"}, &help); !errors.Is(err, flag.ErrHelp) || !strings.Contains(help.String(), "-env-file") {
		t.Fatalf("help = %v, %s", err, help.String())
	}
	for _, args := range [][]string{{"-env-file=", "unexpected"}, {"-listen", "-env-file="}, {"-unknown"}, {"-env-file"}, {"-env-file=", "-check-credentials=bad"}} {
		if err := prepareStartupEnvironment(args, io.Discard); err == nil {
			t.Fatalf("invalid args accepted: %v", args)
		}
	}
	if err := prepareStartupEnvironment([]string{"-env-file=", "-listen", "127.0.0.1:1234", "-check-credentials"}, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestStartupEnvNativeProcess(t *testing.T) {
	if os.Getenv("CODEX_POOL_ENV_TEST_HELPER") == "1" {
		var args []string
		if err := json.Unmarshal([]byte(os.Getenv("CODEX_POOL_ENV_TEST_ARGS")), &args); err != nil {
			t.Fatal(err)
		}
		os.Args = append([]string{os.Args[0]}, args...)
		flag.CommandLine = flag.NewFlagSet("codex-pool", flag.ExitOnError)
		main()
		os.Exit(0)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	secret := hex.EncodeToString(key)
	valid := "POOL_DIR=pool\nPROXY_DB_PATH=data/proxy.db\nDUCKDB_PATH=data/usage.duckdb\n" +
		"PROXY_LISTEN_ADDR=127.0.0.1:8989\nCODEX_FINGERPRINT_AUTO_UPDATE=0\nPOOL_CREDENTIAL_KEY=" + secret +
		"\nADMIN_TOKEN=" + secret + "\nPOOL_JWT_SECRET=" + secret + "\nPOOL_AUTH_ENCRYPTION_KEY=" + secret + "\n"
	for _, tc := range []struct {
		name, file, content string
		args, env           []string
		want                string
		fail                bool
	}{
		{"default", ".env", valid, []string{"-check-credentials"}, nil, "0 file(s) decode", false},
		{"custom", "custom file.env", valid, []string{"-env-file", "custom file.env", "-check-credentials"}, nil, "0 file(s) decode", false},
		{"process precedence", ".env", strings.ReplaceAll(valid, "POOL_CREDENTIAL_KEY="+secret, "POOL_CREDENTIAL_KEY=invalid"), []string{"-check-credentials"}, []string{"POOL_CREDENTIAL_KEY=" + secret}, "0 file(s) decode", false},
		{"empty precedence", ".env", valid, []string{"-check-credentials"}, []string{"POOL_CREDENTIAL_KEY="}, "POOL_CREDENTIAL_KEY", true},
		{"disabled", ".env", "BROKEN", []string{"-env-file=", "-check-credentials"}, strings.Split(strings.TrimSpace(valid), "\n"), "0 file(s) decode", false},
		{"missing", "", "", []string{"-check-credentials"}, nil, "environment file", true},
		{"invalid", ".env", valid + "BROKEN\n", []string{"-check-credentials"}, nil, "invalid assignment", true},
		{"help", "", "", []string{"-help"}, nil, "-env-file", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "pool"), 0700); err != nil {
				t.Fatal(err)
			}
			if tc.file != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			args, _ := json.Marshal(tc.args)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStartupEnvNativeProcess$")
			cmd.Dir = dir
			for _, entry := range os.Environ() {
				name, _, _ := strings.Cut(entry, "=")
				upper := strings.ToUpper(name)
				if strings.HasPrefix(upper, "POOL_") || strings.HasPrefix(upper, "PROXY_") || strings.HasPrefix(upper, "CODEX_") || strings.HasPrefix(upper, "UPSTREAM_") || upper == "ADMIN_TOKEN" || upper == "CONFIG_PATH" || upper == "DUCKDB_PATH" || upper == "DEBUG" {
					continue
				}
				cmd.Env = append(cmd.Env, entry)
			}
			cmd.Env = append(cmd.Env, "CODEX_POOL_ENV_TEST_HELPER=1", "CODEX_POOL_ENV_TEST_ARGS="+string(args))
			cmd.Env = append(cmd.Env, tc.env...)
			output, err := cmd.CombinedOutput()
			if (err != nil) != tc.fail || !strings.Contains(string(output), tc.want) {
				t.Fatalf("startup = %v, output:\n%s", err, output)
			}
			if strings.Contains(string(output), secret) {
				t.Fatal("startup exposed secret")
			}
			if _, err := os.Stat(filepath.Join(dir, "data")); !os.IsNotExist(err) {
				t.Fatal("offline startup unexpectedly created storage")
			}
		})
	}
}

func TestStartupEnvTemplateParses(t *testing.T) {
	template, err := os.ReadFile(repositoryPath(t, ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := envfile.Parse(template, true); err != nil {
		t.Fatalf("setup template rejected: %v", err)
	}
}
