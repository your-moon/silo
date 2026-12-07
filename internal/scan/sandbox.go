package scan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// SandboxFile is written by `silo apply` in the state dir on every run (also
// the no-op one) and attached to the next snapshot: the clean roots its unit
// cannot write. The file is removed when there is nothing to report.
const SandboxFile = "sandbox.json"

type sandboxFile struct {
	Time     time.Time `json:"time"`
	Problems []string  `json:"problems"`
}

// WriteSandbox replaces dir/sandbox.json, or removes it when problems is empty.
func WriteSandbox(dir string, problems []string, now time.Time) error {
	path := filepath.Join(dir, SandboxFile)
	if len(problems) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(sandboxFile{Time: now.UTC(), Problems: problems})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".sandbox-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadSandbox returns the recorded problems, nil when none.
func ReadSandbox(dir string) []string {
	b, err := os.ReadFile(filepath.Join(dir, SandboxFile))
	if err != nil {
		return nil
	}
	var f sandboxFile
	if json.Unmarshal(b, &f) != nil {
		return nil
	}
	return f.Problems
}
