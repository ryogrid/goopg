package testport

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// GOOPG_SCRIPT_RESTART lets the scripts that are compared with PostgreSQL's output
// restart goopg after each change of the catalog, before the next statement that is no
// DDL. The output must be the same. Its values:
//
//	fast       the server is stopped as by pg_ctl -m fast
//	immediate  it is stopped without a checkpoint and recovers
//	reconnect  psql only connects again: what fails here too is due to the session
//	*-all      also before the next DDL
//
// SET is repeated for the new session. A script that makes other session state, as a
// temporary table or a prepared statement, runs without restarts from there on.
func restartMode(t testing.TB) string {
	mode := os.Getenv("GOOPG_SCRIPT_RESTART")
	switch strings.TrimSuffix(mode, "-all") {
	case "", "fast", "immediate", "reconnect":
		return mode
	}
	t.Fatalf("GOOPG_SCRIPT_RESTART=%s", mode)
	return ""
}

var restartNoise = regexp.MustCompile(`(?ms)^(\\echo )?@@B$.*?^@@E\n`)

// withRestarts runs the script text with psql, whose arguments before the script are in
// cmd, and restarts n where scriptWithRestarts says so. echo is psql -a.
func withRestarts(t *testing.T, n *tapnode.Node, cmd *exec.Cmd, text string, echo bool) string {
	t.Helper()
	dir := t.TempDir()
	ask, answer := filepath.Join(dir, "ask"), filepath.Join(dir, "answer")
	for _, f := range []string{ask, answer} {
		if err := syscall.Mkfifo(f, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mode := restartMode(t)
	script, restarts, held := scriptWithRestarts(text, echo, strings.HasSuffix(mode, "-all"), dir, ask, answer)
	file := filepath.Join(dir, "script.sql")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d restarts; %s", restarts, held)
	cmd.Args = append(cmd.Args, "-f", file)
	done := make(chan []byte, 1)
	go func() {
		out, _ := cmd.CombinedOutput()
		done <- out
		_ = os.WriteFile(ask, []byte("end\n"), 0)
	}()
	for {
		wish, err := os.ReadFile(ask) // until psql or its end writes
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(string(wish), "end") {
			break
		}
		switch strings.TrimSuffix(mode, "-all") {
		case "fast":
			n.Restart()
		case "immediate":
			n.Stop(tapnode.StopImmediate)
			n.Start()
		}
		if err := os.WriteFile(answer, []byte("go\n"), 0); err != nil {
			t.Fatal(err)
		}
	}
	return restartNoise.ReplaceAllString(string(<-done), "")
}

// scriptStatement is a statement or backslash command of a script, text[start:end].
type scriptStatement struct {
	start, end int
	text       string
	backslash  bool
}

// scriptStatements splits a script as psql does. quoted[i] says that line i begins
// within a string, a comment or data of COPY, copied that it is such data.
func scriptStatements(text string) (stmts []scriptStatement, quoted, copied map[int]bool) {
	quoted, copied = map[int]bool{}, map[int]bool{}
	start, parens, atomic := -1, 0, 0
	add := func(end int, backslash bool) {
		if start >= 0 {
			stmts = append(stmts, scriptStatement{start, end, text[start:end], backslash})
		}
		start, parens, atomic = -1, 0, 0
	}
	skip := func(from, to int) int { // text[from:to] is quoted
		for i := from; i < to; i++ {
			if text[i] == '\n' {
				quoted[i+1] = true
			}
		}
		return to
	}
	until := func(from int, end string) int {
		if at := strings.Index(text[from:], end); at >= 0 {
			return from + at + len(end)
		}
		return len(text)
	}
	lineEnd := func(from int) int {
		if at := strings.IndexByte(text[from:], '\n'); at >= 0 {
			return from + at
		}
		return len(text)
	}
	word := func(from int) string {
		to := from
		for to < len(text) && isWordByte(text[to]) {
			to++
		}
		return text[from:to]
	}
	dollar := regexp.MustCompile(`^\$([A-Za-z_][A-Za-z_0-9]*)?\$`)
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '-' && strings.HasPrefix(text[i:], "--"):
			i = lineEnd(i)
			continue
		case c == '/' && strings.HasPrefix(text[i:], "/*"):
			depth, j := 1, i+2
			for j < len(text) && depth > 0 {
				switch {
				case strings.HasPrefix(text[j:], "/*"):
					depth, j = depth+1, j+2
				case strings.HasPrefix(text[j:], "*/"):
					depth, j = depth-1, j+2
				default:
					j++
				}
			}
			i = skip(i, j)
			continue
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
			continue
		}
		if c == '\\' && !strings.HasPrefix(text[i:], `\;`) {
			end := lineEnd(i)
			cmd := word(i + 1)
			switch cmd {
			case "g", "gx", "gset", "gexec", "gdesc", "crosstabview", "watch", "r", "reset", "parse", "sendpipeline":
				if start < 0 {
					start = i
				}
				add(end, false)
			default:
				if start < 0 {
					start = i
					add(end, true)
				}
			}
			i = end
			continue
		}
		if start < 0 {
			start = i
		}
		switch {
		case strings.HasPrefix(text[i:], `\;`):
			i += 2
		case c == '\'' || c == '"':
			escapes := c == '\'' && i > 0 && (text[i-1] == 'E' || text[i-1] == 'e') && (i < 2 || !isWordByte(text[i-2]))
			j := i + 1
			for j < len(text) && text[j] != c {
				if escapes && text[j] == '\\' {
					j++
				}
				j++
			}
			i = skip(i, min(j+1, len(text)))
		case c == '$' && dollar.MatchString(text[i:]):
			tag := dollar.FindString(text[i:])
			i = skip(i, until(i+len(tag), tag))
		case c == '(':
			parens++
			i++
		case c == ')':
			parens--
			i++
		case c == ';' && parens <= 0 && atomic == 0:
			i++
			stmt := text[start:i]
			add(i, false)
			if copyFromStdin.MatchString(stmt) {
				from := lineEnd(i)
				i = skip(from, until(from, "\n\\.\n")-1)
				for at := from; at < i; at++ {
					if text[at] == '\n' {
						copied[at+1] = true
					}
				}
			}
		case isWordByte(c):
			w := word(i)
			i += len(w)
			switch strings.ToLower(w) {
			case "atomic":
				if beginAtomic.MatchString(text[start:i]) {
					atomic++
				}
			case "case":
				if atomic > 0 {
					atomic++
				}
			case "end":
				if atomic > 0 {
					atomic--
				}
			}
		default:
			i++
		}
	}
	add(len(text), false)
	return stmts, quoted, copied
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

var (
	copyFromStdin = regexp.MustCompile(`(?is)^copy\b.*\bfrom\s+stdin\b`)
	beginAtomic   = regexp.MustCompile(`(?is)\bbegin\s+atomic$`)

	changesCatalog = regexp.MustCompile(`(?is)^(create|alter|drop|comment|grant|revoke|reindex|cluster|refresh|truncate|vacuum|analyze|security|import|reassign)\b`)
	isDDL          = regexp.MustCompile(`(?is)^(create|alter|drop|comment|grant|revoke|security|import|reassign)\b`)
	runsDDL        = regexp.MustCompile(`(?is)^(do|call|select|with|execute|values)\b.*(\b(create|alter|drop|into)\b|\\gexec)`)

	setsSession    = regexp.MustCompile(`(?is)^(set|reset)\b|^select\s+(pg_catalog\.)?set_config\(.*,\s*('f'|'false'|false)\s*\);$`)
	setsLocal      = regexp.MustCompile(`(?is)^set\s+(local|transaction|constraints)\b`)
	keepsInSession = regexp.MustCompile(`(?is)^(create|select)\b[^;]*\b(temp|temporary)\b|\bpg_temp\b|^prepare\s+[^t]|^prepare\s+t[^r]|` +
		`\bwith\s+hold\b|^listen\b|^load\b|pg_(try_)?advisory_lock|\b(currval|lastval)\b|` +
		`^alter\s+(role|user|database|system)\b.*\b(set|reset)\b|^\\(bind|parse|startpipeline)`)
	quietCommand = regexp.MustCompile(`^\\(echo|qecho|warn|set|unset|pset|a|t|x|f|H|C|timing|o|out|if|elif|else|endif|getenv|setenv|cd|prompt|p|print|w|!)\b|^\\!`)
	reconnects   = regexp.MustCompile(`^\\c(onnect)?\b`)
	begins       = regexp.MustCompile(`(?i)^(begin|start\s+transaction)\b`)
	ends         = regexp.MustCompile(`(?i)^(commit|end|rollback|abort)\b`)
	staysInXact  = regexp.MustCompile(`(?i)^rollback\s+(work\s+|transaction\s+)?to\b|\band\s+chain\b`)
	aborts       = regexp.MustCompile(`(?i)^(rollback|abort)\b`)
	endsPrepared = regexp.MustCompile(`(?i)^prepare\s+transaction\b`)
)

// scriptWithRestarts puts the restarts into a script. held says from where on session
// state forbids them.
func scriptWithRestarts(text string, echo, beforeDDL bool, dir, ask, answer string) (script string, restarts int, held string) {
	stmts, quoted, copied := scriptStatements(text)
	var settings, inXact []string
	dirty, xact, conditional := false, false, 0
	before := map[int]string{} // the position of a statement: what restarts before it
	for _, s := range stmts {
		if s.backslash {
			switch {
			case reconnects.MatchString(s.text):
				settings = nil
			case strings.HasPrefix(s.text, `\encoding `):
				settings = append(settings, s.text)
			case strings.HasPrefix(s.text, `\if`):
				conditional++
			case strings.HasPrefix(s.text, `\endif`):
				conditional--
			}
		}
		lineStart := strings.LastIndexByte(text[:s.start], '\n') + 1
		possible := dirty && !xact && conditional == 0 && held == "" && !quoted[lineStart] &&
			!(s.backslash && (quietCommand.MatchString(s.text) || reconnects.MatchString(s.text)))
		if keepsInSession.MatchString(s.text) && held == "" {
			held = fmt.Sprintf("none after line %d, %.60q", strings.Count(text[:s.start], "\n")+1, s.text)
		}
		if possible && (beforeDDL || !isDDL.MatchString(s.text)) {
			var b strings.Builder
			fmt.Fprintf(&b, "\\! echo restart > %s; read x < %s\n\\c\n", ask, answer)
			for _, set := range settings {
				b.WriteString(set + "\n")
			}
			before[s.start] = b.String()
			dirty = false
			restarts++
		}
		if s.backslash {
			continue
		}
		earlier := len(settings)
		for _, part := range strings.Split(s.text, `\;`) {
			part = strings.TrimSpace(part)
			if changesCatalog.MatchString(part) || runsDDL.MatchString(part) {
				dirty = true
			}
			switch {
			case begins.MatchString(part):
				xact, inXact = true, nil
			case endsPrepared.MatchString(part), ends.MatchString(part) && !staysInXact.MatchString(part):
				if xact && !aborts.MatchString(part) {
					settings = append(settings, inXact...)
				}
				if !xact && aborts.MatchString(part) { // the implicit transaction of \;
					settings = settings[:earlier]
				}
				xact, inXact = false, nil
			case setsSession.MatchString(part) && !setsLocal.MatchString(part):
				part = strings.TrimSuffix(part, ";") + ";"
				if xact {
					inXact = append(inXact, part)
				} else {
					settings = append(settings, part)
				}
			}
		}
		if strings.HasPrefix(strings.ToLower(s.text), "discard all") {
			settings = nil
		}
	}
	if held == "" {
		held = "to the end"
	}

	// A restart within a line: psql -a shows the line before it runs its statements, so
	// it is shown first and its parts are not.
	block := func(b *strings.Builder, echo bool, commands string) {
		if echo {
			commands = "\\set ECHO none\n" + commands + "\\set ECHO all\n"
		}
		b.WriteString("\\echo @@B\n" + commands + "\\echo @@E\n")
	}
	var out strings.Builder
	for start, files := 0, 0; start < len(text); {
		end := len(text)
		if at := strings.IndexByte(text[start:], '\n'); at >= 0 {
			end = start + at + 1
		}
		line := text[start:end]
		first := start + len(line) - len(strings.TrimLeft(line, " \t"))
		split := false
		for i := first + 1; i < end; i++ {
			split = split || before[i] != ""
		}
		if b := before[first]; b != "" {
			block(&out, echo, b)
		}
		// Not if the line ends within a string: the rest is to be shown. psql does not
		// show the data of COPY.
		if split && quoted[end] && !copied[end] {
			for i := first + 1; i < end; i++ {
				if before[i] != "" {
					before[i] = ""
					restarts--
				}
			}
			split = false
		}
		if !split {
			out.WriteString(line)
			start = end
			continue
		}
		if echo {
			files++
			file := filepath.Join(dir, fmt.Sprintf("line%d", files))
			_ = os.WriteFile(file, []byte(line), 0o600)
			out.WriteString("\\echo @@B\n\\set ECHO none\n\\echo @@E\n\\! cat " + file + "\n")
		}
		for i := start; i < end; i++ {
			if b := before[i]; b != "" && i > first {
				out.WriteString("\n")
				block(&out, false, b)
			}
			out.WriteByte(text[i])
		}
		for start = end; copied[start]; start = end {
			end = start + strings.IndexByte(text[start:]+"\n", '\n') + 1
			out.WriteString(text[start:min(end, len(text))])
		}
		if echo {
			out.WriteString("\\echo @@B\n\\set ECHO all\n\\echo @@E\n")
		}
	}
	return out.String(), restarts, held
}

func TestScriptWithRestarts(t *testing.T) {
	for _, c := range []struct {
		script   string
		restarts int
	}{
		{"create table t (a int);\ninsert into t values (1);\nselect * from t;\n", 1},
		{"create table t (a int); insert into t values (1); alter table t add b int; select ';' from t;\n", 2},
		{"begin; create table t (a int); select 1;\nselect 2; commit; select 3;\n", 1},
		{"create function f() returns int language sql begin atomic select case when true then 1 end; end; select f();\n", 1},
		{"create table t (a text); copy t from stdin;\nselect 1;\n\\.\nselect 2;\n", 1},
		{"create function f() returns int language sql as $$ select 1;\nselect 2 $$;\nselect f();\n", 1},
		{"create temp table t (a int);\nselect * from t;\ncreate table u (a int);\nselect 1;\n", 0},
		{"create table t (a int);\n\\set x 1\n\\d t\n", 1},
	} {
		if _, n, _ := scriptWithRestarts(c.script, true, false, t.TempDir(), "ask", "answer"); n != c.restarts {
			t.Errorf("%d restarts in\n%s", n, c.script)
		}
	}
	script, _, _ := scriptWithRestarts("create table t (a int);\nset x = 1\\; create table u();\nselect 1;\n", false, false, "", "ask", "answer")
	if !strings.Contains(script, "\\c\nset x = 1;\n\\echo @@E\nselect 1;\n") {
		t.Errorf("SET is not repeated in\n%s", script)
	}
}
