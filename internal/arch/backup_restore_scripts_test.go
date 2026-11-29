package arch

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// scripts/backup.sh and scripts/restore.sh give DATABASE_URL whole to the
// Postgres tools and ask the connection for its database, host and port, so
// every URL form works and no message shows a part of the URL, which could be
// its password.
//
// The fake tools answer as a database at the URL would: psql gives its
// :DBNAME, :HOST and :PORT, the port 5432 when the URL has none. When the
// database is down, or refuses the login, they fail and print every argument
// they got, as libpq repeats a part of a URL it cannot parse. A port that is
// not a number gets no answer, as from the real pg_isready.
func TestBackupRestoreScripts_UseTheWholeURLAndNeverPrintIt(t *testing.T) {
	for _, tool := range []string{"bash", "file"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found; the scripts need it", tool)
		}
	}
	const password = "s3cret"
	bin := t.TempDir()
	writeFake(t, bin, "pg_isready", `
prev=""
for a in "$@"; do
  if [ "$prev" = -p ]; then case "$a" in ''|*[!0-9]*) exit 2 ;; esac; fi
  prev=$a
done
[ "$FAKE_DB" != down ] || { echo "pg_isready: error: $*" >&2; exit 2; }`)
	writeFake(t, bin, "psql", `
[ "$FAKE_DB" = up ] || { echo "psql: error: $*" >&2; exit 2; }
case "$*" in
  *'\echo :DBNAME'*)
    port=5432
    if [[ $1 =~ @[^:/?]+:([0-9]+) ]]; then port=${BASH_REMATCH[1]}; fi
    printf 'hardcount\t127.0.0.1\t%s\n' "$port" ;;
  *server_version*) echo 16.4 ;;
  *pg_roles*) echo 1 ;;
  *pg_default_acl*) echo f ;;
esac`)
	writeFake(t, bin, "pg_dump", `case "$1" in --version) echo "pg_dump (PostgreSQL) 16.4" ;; *) echo PGDMP ;; esac`)
	writeFake(t, bin, "pg_restore", `case "$1" in
  --version) echo "pg_restore (PostgreSQL) 16.4" ;;
  --list) echo "1; 1259 16385 TABLE public customers hardcount" ;;
esac`)

	urls := []struct{ name, url, port string }{
		{"port", "postgres://hardcount:" + password + "@127.0.0.1:5999/hardcount", "5999"},
		{"no port", "postgres://hardcount:" + password + "@127.0.0.1/hardcount", "5432"},
		{"query string", "postgres://hardcount:" + password + "@127.0.0.1:5999/hardcount?sslmode=disable", "5999"},
		{"no path", "postgres://hardcount:" + password + "@127.0.0.1:5999?dbname=hardcount&sslmode=disable", "5999"},
	}
	for _, script := range []string{"backup.sh", "restore.sh"} {
		for _, u := range urls {
			// "nologin": pg_isready gets an answer, psql cannot log in.
			for _, db := range []string{"up", "down", "nologin"} {
				t.Run(script+"/"+u.name+"/"+db, func(t *testing.T) {
					dir := t.TempDir()
					dump := filepath.Join(dir, "in.sql")
					if err := os.WriteFile(dump, []byte("SELECT 1;\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					// backup.sh ignores the argument. restore.sh is told "no" at
					// its prompt, so it stops before it would restore.
					cmd := exec.Command("bash", filepath.Join(repoRoot(t), "scripts", script), dump)
					cmd.Env = []string{
						"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
						"DATABASE_URL=" + u.url, "BACKUP_DIR=" + dir, "FAKE_DB=" + db,
					}
					cmd.Stdin = strings.NewReader("no\n")
					b, err := cmd.CombinedOutput()
					out := string(b)

					if strings.Contains(out, password) {
						t.Errorf("the output shows the URL's password:\n%s", out)
					}
					switch {
					case db == "down":
						if err == nil || !strings.Contains(out, "Database is not reachable.") {
							t.Errorf("want a failure saying the database is not reachable, got %v:\n%s", err, out)
						}
					case db == "nologin":
						if err == nil || !strings.Contains(out, "Cannot connect to the database.") {
							t.Errorf("want a failure saying psql cannot connect, got %v:\n%s", err, out)
						}
					case err != nil:
						t.Errorf("failed against a reachable database: %v\n%s", err, out)
					case script == "backup.sh":
						if dumps, _ := filepath.Glob(filepath.Join(dir, "hardcount_*.dump")); len(dumps) != 1 {
							t.Errorf("want one dump named after the database, got %v:\n%s", dumps, out)
						}
					default:
						if want := "Target:  hardcount @ 127.0.0.1:" + u.port; !strings.Contains(out, want) {
							t.Errorf("restore.sh's prompt must name the server, %q:\n%s", want, out)
						}
						if !strings.Contains(out, "Restore cancelled by operator.") {
							t.Errorf("restore.sh did not reach its prompt:\n%s", out)
						}
					}
				})
			}
		}
	}
}
