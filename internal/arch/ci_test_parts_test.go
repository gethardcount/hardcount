package arch

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// CI runs the database tests in parts (scripts/ci/test-part.sh). The parts
// the workflow runs must together be every package, each once: a package in
// none would never be tested on Postgres.
func TestCIDatabaseTestParts_CoverEveryPackageOnce(t *testing.T) {
	root := repoRoot(t)
	lines := func(name string, args ...string) []string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = root
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s %v: %v", name, args, err)
		}
		return strings.Fields(string(out))
	}

	workflow, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	// Both jobs state their parts, and must state the same ones.
	matrices := regexp.MustCompile(`(?m)^\s+part: \[(.*)\]$`).FindAllStringSubmatch(string(workflow), -1)
	if len(matrices) != 2 || matrices[0][1] != matrices[1][1] {
		t.Fatalf("ci.yml's lists of parts are %q, want the same list in test-parts and test-pgbouncer-parts", matrices)
	}

	var got []string
	for _, part := range strings.Split(matrices[0][1], ", ") {
		got = append(got, lines(filepath.Join("scripts", "ci", "test-part.sh"), part)...)
	}
	want := lines("go", "list", "./...")
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the parts are not every package once.\nparts:  %v\nmodule: %v", got, want)
	}
}
