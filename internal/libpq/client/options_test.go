package client

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func repoFile(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, name)
		}
		if parent := filepath.Dir(dir); parent != dir {
			dir = parent
			continue
		}
		t.Fatal("no go.mod above the test directory")
	}
}

// The table must stay the one of fe-connect.c, since option.c validates user
// input against it.
func TestOptionTableMatchesUpstream(t *testing.T) {
	src, err := os.ReadFile(repoFile(t, "postgres/src/interfaces/libpq/fe-connect.c"))
	if err != nil {
		t.Skipf("no upstream source: %v", err)
	}
	text := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	_, text, _ = strings.Cut(text, "PQconninfoOptions[] = {")
	text, _, _ = strings.Cut(text, "{NULL, NULL")
	consts := map[string]string{
		"DefaultChannelBinding": `"prefer"`, "DEF_PGPORT_STR": `"5432"`, "DefaultOption": `""`,
		"DefaultSSLMode": `"prefer"`, "DefaultSSLNegotiation": `"postgres"`, "DefaultGSSMode": `"disable"`,
		"PG_KRB_SRVNAM": `"postgres"`, "DefaultTargetSessionAttrs": `"any"`, "DefaultLoadBalanceHosts": `"disable"`,
	}
	unquote := func(s string) string { return strings.Trim(s, `"`) }
	var want []string
	for _, m := range regexp.MustCompile(`(?s)\{([^{}]*?)offsetof`).FindAllStringSubmatch(text, -1) {
		f := strings.Split(m[1], ",")
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		if v, ok := consts[f[2]]; ok {
			f[2] = v
		}
		env, compiled := unquote(f[1]), "none"
		if env == "NULL" {
			env = ""
		}
		if f[2] != "NULL" {
			compiled = f[2]
		}
		size := strings.ReplaceAll(f[6], "SCRAM_MAX_KEY_LEN * 2", "64")
		want = append(want, fmt.Sprint(unquote(f[0]), "|", env, "|", compiled, "|", unquote(f[4]), "|", unquote(f[5]), "|", size))
	}
	if len(want) < 40 {
		t.Fatalf("only %d options found in the C source", len(want))
	}
	var got []string
	for _, o := range conninfoOptions {
		compiled := "none"
		if o.HasCompiled {
			compiled = `"` + o.Compiled + `"`
		}
		got = append(got, fmt.Sprint(o.Keyword, "|", o.EnvVar, "|", compiled, "|", o.Label, "|", o.DispChar, "|", o.DispSize))
	}
	if g, w := strings.Join(got, "\n"), strings.Join(want, "\n"); g != w {
		t.Errorf("option table:\n%s\nupstream:\n%s", g, w)
	}
}

func merge(t *testing.T, params []KV) (optionValues, string) {
	t.Helper()
	var msg errBuf
	v, _ := parseParams(params, &msg)
	return v, msg.text
}

func TestParamMerge(t *testing.T) {
	t.Setenv("PGHOST", "envhost")
	t.Setenv("PGPORT", "")
	t.Setenv("PGUSER", "envuser")
	v, errText := merge(t, kvs("host=a", "host=b", "host=", "user=u", "dbname="))
	if errText != "" {
		t.Fatal(errText)
	}
	if v["host"] != "b" || v["user"] != "u" {
		t.Errorf("host=%q user=%q: the last non-empty value must win over the environment", v["host"], v["user"])
	}
	if p, ok := v["port"]; !ok || p != "" {
		t.Errorf("port=%q,%v: an empty variable hides the compiled default", p, ok)
	}
	if _, ok := v["dbname"]; ok {
		t.Error("dbname must stay unset")
	}
	if v["sslmode"] != "prefer" || v["channel_binding"] != "prefer" || v["gssencmode"] != "disable" {
		t.Errorf("compiled defaults: %v", v)
	}

	if _, errText := merge(t, kvs("nosuch=1")); errText != "invalid connection option \"nosuch\"\n" {
		t.Errorf("unknown option: %q", errText)
	}
	if _, errText := merge(t, kvs("user=a\x00options\x00-c")); !strings.Contains(errText, "null byte") {
		t.Errorf("a NUL byte must be rejected, got %q", errText)
	}
}

func TestSSLModeDefaults(t *testing.T) {
	v, _ := merge(t, kvs("sslrootcert=system"))
	if v["sslmode"] != "verify-full" {
		t.Errorf("sslrootcert=system gives sslmode=%s", v["sslmode"])
	}
	t.Setenv("PGREQUIRESSL", "1")
	if v, _ = merge(t, nil); v["sslmode"] != "require" {
		t.Errorf("PGREQUIRESSL=1 gives sslmode=%s", v["sslmode"])
	}
	t.Setenv("PGSSLMODE", "disable")
	if v, _ = merge(t, nil); v["sslmode"] != "disable" {
		t.Errorf("PGSSLMODE must win over PGREQUIRESSL, got %s", v["sslmode"])
	}
}

func TestServiceFile(t *testing.T) {
	dir := t.TempDir()
	user := writeFile(t, filepath.Join(dir, "user.conf"), `
# comment
[other]
host=wrong
[mine]
  host=svchost
port=99
[mine]
port=100
[bad]
nonsense
[unknown]
foo=1
[nested]
service=mine
`, 0o600)
	writeFile(t, filepath.Join(dir, "pg_service.conf"), "[system]\nhost=syshost\n", 0o600)
	t.Setenv("PGSERVICEFILE", user)
	t.Setenv("PGSYSCONFDIR", dir)
	t.Setenv("PGHOST", "envhost")

	v, errText := merge(t, kvs("service=mine", "user=u"))
	if errText != "" || v["host"] != "svchost" || v["port"] != "99" {
		t.Errorf("service: host=%q port=%q %s", v["host"], v["port"], errText)
	}
	if v, _ = merge(t, kvs("service=mine", "host=explicit")); v["host"] != "explicit" {
		t.Errorf("a parameter must win over the service, got %q", v["host"])
	}
	if v, errText = merge(t, kvs("service=system")); v["host"] != "syshost" {
		t.Errorf("system-wide file: host=%q %s", v["host"], errText)
	}
	for service, want := range map[string]string{
		"nope":    `definition of service "nope" not found`,
		"bad":     fmt.Sprintf(`syntax error in service file "%s", line 11`, user),
		"unknown": fmt.Sprintf(`syntax error in service file "%s", line 13`, user),
		"nested":  fmt.Sprintf(`nested service specifications not supported in service file "%s", line 15`, user),
	} {
		if _, errText := merge(t, kvs("service="+service)); errText != want+"\n" {
			t.Errorf("service %s: %q, want %q", service, errText, want)
		}
	}
	t.Setenv("PGSERVICEFILE", dir+"/none")
	if _, errText := merge(t, kvs("service=mine")); errText != `service file "`+dir+"/none\" not found\n" {
		t.Errorf("missing file: %q", errText)
	}
}

func TestPasswordFile(t *testing.T) {
	dir := t.TempDir()
	file := writeFile(t, filepath.Join(dir, "pass"),
		"# comment:5432:db:u:no\nh:5432:db:u:first\\:pw\\\\\nh:*:db:*:second\nlocalhost:5432:*:u:local\nh\\:1:5432:db:u:colon\n*:1:d:u:cut:rest\r\n", 0o600)
	for _, c := range []struct{ host, port, db, user, want string }{
		{"h", "", "db", "u", `first:pw\`},
		{"h", "5433", "db", "x", "second"},
		{"", "", "any", "u", "local"},
		{defaultSocketDir, "5432", "any", "u", "local"},
		{"h:1", "5432", "db", "u", "colon"},
		{"zz", "1", "d", "u", "cut"},
		{"# comment", "5432", "db", "u", ""},
		{"h", "5432", "nodb", "u", ""},
	} {
		got, ok := passwordFromFile(c.host, c.port, c.db, c.user, file)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%+v: got %q, %v", c, got, ok)
		}
	}
	if err := os.Chmod(file, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, ok := passwordFromFile("h", "", "db", "u", file); ok {
		t.Error("a file the group can read must be ignored")
	}
}

func TestConnDefaults(t *testing.T) {
	t.Setenv("PGOPTIONS", "-c x")
	seen := map[string]*string{}
	for _, o := range ConnDefaults() {
		seen[o.Keyword] = o.Val
	}
	if v := seen["options"]; v == nil || *v != "-c x" {
		t.Error("the environment is not reflected")
	}
	if v := seen["port"]; v == nil || *v != "5432" {
		t.Error("the compiled default is missing")
	}
	if seen["hostaddr"] != nil {
		t.Error("hostaddr has no default")
	}
	if v := seen["user"]; v == nil || *v == "" {
		t.Error("user defaults to the OS user")
	}
}

func TestSecretsAreNotPrinted(t *testing.T) {
	params := kvs("host=h", "password=hunter2", "sslpassword=hunter2", "scram_client_key=hunter2")
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if s := fmt.Sprintf(verb, params); strings.Contains(s, "hunter2") {
			t.Errorf("%s prints %s", verb, s)
		}
	}
}
