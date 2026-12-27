package arch

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSingletonLoops_AreExactlyTheLeaderRoles pins the runner's doc claim:
// `grep scheduler.Run(` is the authoritative list of leader-gated loops,
// and every one passes a leader.Role constant (never an ad-hoc string).
func TestSingletonLoops_AreExactlyTheLeaderRoles(t *testing.T) {
	root := repoRoot(t)
	call := regexp.MustCompile(`scheduler\.Run\(ctx, leader\.(Role\w+),`)
	seen := map[string]int{}
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range call.FindAllStringSubmatch(string(src), -1) {
			seen[m[1]]++
		}
		if strings.Contains(string(src), "scheduler.Run(") && !call.Match(src) && !strings.HasSuffix(p, "runner.go") {
			t.Errorf("%s: scheduler.Run called without a leader.Role constant", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"RoleBilling", "RoleWebhookOutbox", "RoleEmailOutbox", "RoleWebhookDelivery", "RoleCreditWarning"}
	for _, r := range want {
		if seen[r] != 1 {
			t.Errorf("leader.%s: %d scheduler.Run sites, want exactly 1", r, seen[r])
		}
	}
	if len(seen) != len(want) {
		t.Errorf("roles with a loop: %v — update leader.Role and this list together", seen)
	}
}

// repoRoot walks up from the test's cwd to the directory holding go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above " + dir)
		}
		dir = parent
	}
}
