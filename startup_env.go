package main

import (
	"errors"
	"flag"
	"io"

	"codex-pool-proxy/internal/envfile"
)

func registerStartupFlags(fs *flag.FlagSet, cfg *config) *string {
	envPath := fs.String("env-file", ".env", "environment file (empty uses only the process environment)")
	fs.StringVar(&cfg.listenAddr, "listen", cfg.listenAddr, "listen address")
	fs.StringVar(&cfg.backupDir, "backup-dir", "", "create an offline paired Bolt/DuckDB backup in this directory, then exit")
	fs.StringVar(&cfg.restoreManifest, "restore-manifest", "", "restore Bolt/DuckDB from a paired backup manifest, then exit")
	fs.BoolVar(&cfg.decryptCredentials, "decrypt-credentials", false, "decrypt every encrypted credential file back to plaintext (requires POOL_CREDENTIAL_KEY), then exit")
	fs.BoolVar(&cfg.checkCredentials, "check-credentials", false, "verify every credential file decodes with POOL_CREDENTIAL_KEY (offline integrity check), then exit")
	fs.BoolVar(&cfg.rotatePassportKey, "rotate-passport-key", false, "rotate sealed client tokens in the offline Bolt database using POOL_AUTH_ENCRYPTION_KEY_OLD and POOL_AUTH_ENCRYPTION_KEY, then exit")
	return envPath
}

func prepareStartupEnvironment(args []string, output io.Writer) error {
	fs := flag.NewFlagSet("codex-pool", flag.ContinueOnError)
	fs.SetOutput(output)
	path := registerStartupFlags(fs, &config{listenAddr: "127.0.0.1:8989"})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	return envfile.Load(*path)
}
