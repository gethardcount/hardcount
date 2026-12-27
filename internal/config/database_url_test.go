package config

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// connTarget is what the database driver reads out of a connection URL.
type connTarget struct {
	Host            string
	Port            uint16
	User            string
	Password        string
	Database        string
	TLS             bool
	ChannelBinding  string
	ApplicationName string
}

// TestDatabaseURLForms pins how the driver reads each database URL form the
// docs show, and each URL rule that docs/settings.md and the CHANGELOG state.
// The server opens the URL with sql.Open("pgx", url), and the driver parses
// it with pgx.ParseConfig when it connects, so a driver upgrade that reads a
// form differently fails here, not at an operator's start-up.
func TestDatabaseURLForms(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want connTarget
	}{
		{
			name: "local development",
			env:  map[string]string{"DATABASE_URL": "postgres://hardcount:hardcount@localhost:5432/hardcount?sslmode=disable"},
			want: connTarget{Host: "localhost", Port: 5432, User: "hardcount", Password: "hardcount", Database: "hardcount", TLS: false, ChannelBinding: "prefer"},
		},
		{
			name: "Compose stack with a hex password",
			env:  map[string]string{"DATABASE_URL": "postgres://hardcount:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822c@postgres:5432/hardcount?sslmode=disable"},
			want: connTarget{Host: "postgres", Port: 5432, User: "hardcount", Password: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822c", Database: "hardcount", TLS: false, ChannelBinding: "prefer"},
		},
		{
			name: "managed Postgres over TLS",
			env:  map[string]string{"DATABASE_URL": "postgres://hardcount:PASSWORD@db-host:5432/hardcount?sslmode=require"},
			want: connTarget{Host: "db-host", Port: 5432, User: "hardcount", Password: "PASSWORD", Database: "hardcount", TLS: true, ChannelBinding: "prefer"},
		},
		{
			name: "TLS with channel binding required and no port",
			env:  map[string]string{"DATABASE_URL": "postgres://hardcount:PASSWORD@db.example.com/hardcount?sslmode=require&channel_binding=require"},
			want: connTarget{Host: "db.example.com", Port: 5432, User: "hardcount", Password: "PASSWORD", Database: "hardcount", TLS: true, ChannelBinding: "require"},
		},
		{
			name: "percent-encoded special characters in the password",
			env:  map[string]string{"DATABASE_URL": "postgres://hardcount:p%40ss%3Aw%2Frd%3F%23%25%2B%20x@db-host:5432/hardcount?sslmode=require"},
			want: connTarget{Host: "db-host", Port: 5432, User: "hardcount", Password: "p@ss:w/rd?#%+ x", Database: "hardcount", TLS: true, ChannelBinding: "prefer"},
		},
		{
			// The second sslmode wins, so this URL connects without TLS.
			name: "a repeated parameter takes its last value",
			env:  map[string]string{"DATABASE_URL": "postgres://hardcount:PASSWORD@db-host:5432/hardcount?sslmode=require&sslmode=disable"},
			want: connTarget{Host: "db-host", Port: 5432, User: "hardcount", Password: "PASSWORD", Database: "hardcount", TLS: false, ChannelBinding: "prefer"},
		},
		{
			name: "a + in a parameter stays a +",
			env:  map[string]string{"DATABASE_URL": "postgres://hardcount:PASSWORD@db-host:5432/hardcount?sslmode=disable&application_name=a+b"},
			want: connTarget{Host: "db-host", Port: 5432, User: "hardcount", Password: "PASSWORD", Database: "hardcount", TLS: false, ChannelBinding: "prefer", ApplicationName: "a+b"},
		},
		{
			name: "an IPv6 host in brackets",
			env:  map[string]string{"DATABASE_URL": "postgres://hardcount:PASSWORD@[::1]:5432/hardcount?sslmode=disable"},
			want: connTarget{Host: "::1", Port: 5432, User: "hardcount", Password: "PASSWORD", Database: "hardcount", TLS: false, ChannelBinding: "prefer"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", tc.env["DATABASE_URL"])
			cfg, err := LoadDBOnly()
			if err != nil {
				t.Fatalf("LoadDBOnly() error = %v", err)
			}
			parsed, err := pgx.ParseConfig(cfg.URL)
			if err != nil {
				t.Fatalf("pgx.ParseConfig(%q) error = %v", cfg.URL, err)
			}
			got := connTarget{
				Host:            parsed.Host,
				Port:            parsed.Port,
				User:            parsed.User,
				Password:        parsed.Password,
				Database:        parsed.Database,
				TLS:             parsed.TLSConfig != nil,
				ChannelBinding:  parsed.ChannelBinding,
				ApplicationName: parsed.RuntimeParams["application_name"],
			}
			if got != tc.want {
				t.Errorf("pgx.ParseConfig(%q) = %+v, want %+v", cfg.URL, got, tc.want)
			}
		})
	}
}

// TestLoad_AddressErrorsNameTheSettingOnly starts up as the server does, on
// database URLs whose password (pwone, then pwtwo) has special characters in
// it. The error names the setting and holds no part of the URL's password.
// Nothing listens on port 1.
func TestLoad_AddressErrorsNameTheSettingOnly(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		want      string // in our error, after the setting's name
	}{
		{"@ in the password", "postgres://u:pwone@pwtwo@127.0.0.1:1/db", "%40"},
		{"@ and / in the password", "postgres://u:pwone@pw/pwtwo@127.0.0.1:1/db", "%40"},
		{"/ and @ in the password", "postgres://u:pwone/pw@pwtwo@127.0.0.1:1/db", "%2F"},
		{"/ after digits, read as the port", "postgres://u:12/pwtwo@127.0.0.1:1/db", "%2F"},
		{"/ in the password", "postgres://u:pwone/pwtwo@127.0.0.1:1/db", "%2F"},
		{"broken percent-encoding", "postgres://u:pwone%ZZpwtwo@127.0.0.1:1/db", "cannot be read"},
		{"space in a keyword/value password", "host=127.0.0.1 port=1 user=u password=pwone pwtwo dbname=db", "cannot be read"},
		{"port that is no number", "postgres://u:pwone@127.0.0.1:x/db", "cannot be read"},
		// The driver reads these two passwords whole, so start-up goes on to
		// connect.
		{"? in the password", "postgres://u:pwone?pwtwo@127.0.0.1:1/db", ""},
		{"# in the password", "postgres://u:pwone#pwtwo@127.0.0.1:1/db", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, setting := range []string{"DATABASE_URL", "APP_DATABASE_URL"} {
				t.Setenv("APP_ENV", "local")
				t.Setenv("DATABASE_URL", "postgres://hardcount:hardcount@127.0.0.1:1/hardcount")
				t.Setenv("APP_DATABASE_URL", "")
				t.Setenv(setting, tc.url)
				cfg, err := Load()
				if err == nil {
					dbCfg := cfg.DB
					if setting == "APP_DATABASE_URL" {
						dbCfg.URL = cfg.DB.AppURL
					}
					_, err = OpenPostgres(dbCfg)
				}
				if err == nil {
					t.Fatalf("%s: start-up error = nil, want one", setting)
				}
				msg := err.Error()
				if strings.Contains(msg, "pwone") || strings.Contains(msg, "pwtwo") {
					t.Errorf("%s: the start-up error must name the setting only: %s", setting, msg)
				}
				if tc.want != "" && (!strings.HasPrefix(msg, setting+" ") || !strings.Contains(msg, tc.want)) {
					t.Errorf("start-up error = %s; want it to name %s and say %q", msg, setting, tc.want)
				}
			}
		})
	}
}

// TestCheckDatabaseURL covers the URL shapes CheckDatabaseURL tells apart.
// It refuses exactly the URLs the driver cannot read, or in which it reads an
// @ as part of the host or the database name: each row also checks the
// driver's own reading.
func TestCheckDatabaseURL(t *testing.T) {
	cases := []struct {
		name     string
		url      string
		database string // set when its name holds an @
		refused  bool
	}{
		{name: "plain password", url: "postgres://u:secret@db-host:5432/db?sslmode=require"},
		{name: "percent-encoded @", url: "postgres://u:p%40ss@db-host:5432/db"},
		{name: "postgresql scheme", url: "postgresql://u:p%40ss@db-host/db"},
		{name: "no user name or password", url: "postgres://db-host:5432/db"},
		{name: "@ in a parameter of a URL without a path", url: "postgres://u:p@db-host?application_name=a@b"},
		{name: "@ in a parameter after the path", url: "postgres://u:p@db-host/db?application_name=a@b"},
		{name: "keyword/value string", url: "host=db-host user=u password=p@ss@x dbname=db"},
		{name: "unencoded @ in the password", url: "postgres://u:p@ss@db-host:5432/db", refused: true},
		{name: "unencoded @ in the password, postgresql scheme", url: "postgresql://u:p@ss@db-host/db", refused: true},
		{name: "unencoded @ in the user name", url: "postgres://u@server:p@db-host:5432/db", refused: true},
		{name: "unencoded @ and : in the password", url: "postgres://u:p@ss:x@db-host:5432/db", refused: true},
		{name: "unencoded ? and @ in the password", url: "postgres://u:p?x@ss@db-host/db", refused: true},
		{name: "unencoded / in the password", url: "postgres://u:12/ss@db-host:5432/db", refused: true},
		{name: "unencoded @ in the database name", url: "postgres://u:p@db-host/d@b", refused: true},
		{name: "percent-encoded @ in the database name", url: "postgres://u:p@db-host/d%40b", database: "d@b"},
		{name: "socket, with everything in parameters", url: "postgres://?host=/tmp&user=u&password=a@b"},
		{name: "@ in a parameter of a URL with no user name", url: "postgres://db-host:5432/db?password=p@ss"},
		{name: "unencoded @ in a URL without a path", url: "postgres://u:p@ss@db-host?sslmode=require", refused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckDatabaseURL("DATABASE_URL", tc.url)
			if refused := err != nil; refused != tc.refused {
				t.Fatalf("CheckDatabaseURL(%q) error = %v; want refused = %v", tc.url, err, tc.refused)
			}
			parsed, perr := pgx.ParseConfig(tc.url)
			misread := perr != nil || strings.Contains(parsed.Host, "@") ||
				strings.Contains(parsed.Database, "@") && parsed.Database != tc.database
			if misread != tc.refused {
				t.Fatalf("pgx.ParseConfig(%q) error = %v; want a misread = %v", tc.url, perr, tc.refused)
			}
		})
	}
}
