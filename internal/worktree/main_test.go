package worktree

import (
	"os"
	"testing"
)

// TestMain pins the package to the git backend so tests that drive a real
// ExecRunner never lease slots from a Treehouse installed on the developer's
// machine. Treehouse tests opt back in with t.Setenv and a fake executable.
func TestMain(m *testing.M) {
	if err := os.Setenv(BackendEnv, BackendGit); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
