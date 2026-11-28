package atomicfile

import (
	"os"
	"path/filepath"
	"time"
)

// RenameRetryDelays bounds how long an atomic replace waits for transient
// destination locks. Windows is the only platform with such locks (see
// rename_error_windows.go); the total budget stays small because writers run
// inside request paths (token refresh, admin saves).
var RenameRetryDelays = []time.Duration{
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	400 * time.Millisecond,
	800 * time.Millisecond,
}

type Writer struct {
	// RetryHook, when non-nil, fires after each failed rename attempt. Tests
	// use it to coordinate releasing a simulated lock exactly after the writer
	// has observed it.
	RetryHook func()
}

// renameWithRetry replaces oldPath with newPath, retrying transient
// destination locks (Windows only) with a bounded backoff. Permanent locks
// still fail, after at most the total retry budget.
func (w Writer) renameWithRetry(oldPath, newPath string) error {
	var err error
	for attempt := 0; ; attempt++ {
		err = Replace(oldPath, newPath)
		if err == nil || !IsTransientRenameError(err) || attempt >= len(RenameRetryDelays) {
			return err
		}
		if w.RetryHook != nil {
			w.RetryHook()
		}
		time.Sleep(RenameRetryDelays[attempt])
	}
}

// WriteFile replaces path with payload via a temp file in the same
// directory plus rename, so a crash mid-write can never truncate an existing
// credential file. The payload is written verbatim (already at-rest form).
func (w Writer) WriteFile(path string, payload []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return w.renameWithRetry(tmpName, path)
}
