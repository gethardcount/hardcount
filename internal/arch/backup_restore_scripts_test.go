package arch

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// scripts/backup.sh and scripts/restore.sh give DATABASE_URL whole to the
// Postgres tools and ask the database its own name, so every URL form works
// and no message shows a part of the URL, which could be its password.
//
// The fake tools answer as a database at the URL would. When it is down they
// fail and print every argument they got, as libpq repeats a part of a URL it
// cannot parse. A port that is not a number gets no answer, as from the real
// pg_isready.
func TestBackupRestoreScripts_UseTheWholeURLAndNeverPrintIt(t *testing.T) {
	for _, tool := range []string{"bash", "file"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found; the scripts need it", tool)
		}
	}
	const password = "s3cret"
	bin := t.TempDir()
	down := `[ "$FAKE_DB_UP" = 1 ] || { echo "$(basename "$0"): error: $*" >&2; exit 2; }`
	writeFake(t, bin, "pg_isready", `
prev=""
for a in "$@"; do
  if [ "$prev" = -p ]; then case "$a" in ''|*[!0-9]*) exit 2 ;; esac; fi
  prev=$a
done
`+down)
	writeFake(t, bin, "psql", down+`
case "$*" in
  *current_database*) echo hardcount ;;
  *server_version*) echo 16.4 ;;
  *pg_roles*) echo 1 ;;
  *pg_default_acl*) echo f ;;
esac`)
	writeFake(t, bin, "pg_dump", `case "$1" in --version) echo "pg_dump (PostgreSQL) 16.4" ;; *) echo PGDMP ;; esac`)
	writeFake(t, bin, "pg_restore", `case "$1" in
  --version) echo "pg_restore (PostgreSQL) 16.4" ;;
  --list) echo "1; 1259 16385 TABLE public customers hardcount" ;;
esac`)

	urls := []struct{ name, url string }{
		{"port", "postgres://hardcount:" + password + "@127.0.0.1:5999/hardcount"},
		{"no port", "postgres://hardcount:" + password + "@127.0.0.1/hardcount"},
		{"query string", "postgres://hardcount:" + password + "@127.0.0.1:5999/hardcount?sslmode=disable"},
		{"no path", "postgres://hardcount:" + password + "@127.0.0.1:5999?dbname=hardcount&sslmode=disable"},
	}
	for _, script := range []string{"backup.sh", "restore.sh"} {
		for _, u := range urls {
			for _, up := range []bool{true, false} {
				name := script + "/" + u.name + "/down"
				if up {
					name = script + "/" + u.name + "/up"
				}
				t.Run(name, func(t *testing.T) {
					dir := t.TempDir()
					dump := filepath.Join(dir, "in.sql")
					if err := os.WriteFile(dump, []byte("SELECT 1;\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					flag := "0"
					if up {
						flag = "1"
					}
					// backup.sh ignores the argument. restore.sh is told "no" at
					// its prompt, so it stops before it would restore.
					cmd := exec.Command("bash", filepath.Join(repoRoot(t), "scripts", script), dump)
					cmd.Env = []string{
						"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
						"DATABASE_URL=" + u.url, "BACKUP_DIR=" + dir, "FAKE_DB_UP=" + flag,
					}
					cmd.Stdin = strings.NewReader("no\n")
					b, err := cmd.CombinedOutput()
					out := string(b)

					if strings.Contains(out, password) {
						t.Errorf("the output shows the URL's password:\n%s", out)
					}
					switch {
					case !up:
						if err == nil || !strings.Contains(out, "Database is not reachable.") {
							t.Errorf("want a failure saying the database is not reachable, got %v:\n%s", err, out)
						}
					case err != nil:
						t.Errorf("failed against a reachable database: %v\n%s", err, out)
					case script == "backup.sh":
						if dumps, _ := filepath.Glob(filepath.Join(dir, "hardcount_*.dump")); len(dumps) != 1 {
							t.Errorf("want one dump named after the database, got %v:\n%s", dumps, out)
						}
					default:
						if !strings.Contains(out, "Restore cancelled by operator.") {
							t.Errorf("restore.sh did not reach its prompt:\n%s", out)
						}
					}
				})
			}
		}
	}
}
