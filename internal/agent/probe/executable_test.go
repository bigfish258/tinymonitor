package probe

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindExecutableSelectsOnlyAnExecutableAllowlistCandidate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	notExecutable := filepath.Join(dir, "not-executable")
	executable := filepath.Join(dir, "ping")
	if err := os.WriteFile(notExecutable, []byte("fixture"), 0o600); err != nil {
		t.Fatalf("write non-executable fixture: %v", err)
	}
	if err := os.WriteFile(executable, []byte("fixture"), 0o700); err != nil {
		t.Fatalf("write executable fixture: %v", err)
	}

	selected, err := FindExecutable([]string{notExecutable, executable})
	if err != nil {
		t.Fatalf("FindExecutable returned error: %v", err)
	}
	if selected != executable {
		t.Fatalf("selected executable = %q, want %q", selected, executable)
	}
}
