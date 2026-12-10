package relay

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestFindSession(t *testing.T) {
	agents := []agent{
		{SessionID: "aaaa1111-x", ID: "aaaa1111"},
		{SessionID: "aaaa1111-x", ID: "aaaa1111"},
		{SessionID: "bbbb2222-x", ID: "dup"},
		{SessionID: "cccc3333-x", ID: "dup"},
		{SessionID: "dddd4444-x", ID: "dddd4444", Name: "fix bug"},
		{SessionID: "eeee5555-x", ID: "eeee5555", Name: "fix bug in relay"},
		{SessionID: "ffff6666-x", ID: "ffff6666", Name: "Review relay"},
		{SessionID: "gggg7777-x", ID: "gggg7777", Name: "aaaa1111"},
	}

	for _, s := range []string{"aaaa1111", "aaaa1111-x"} {
		if a, err := findSession(agents, s); err != nil || a.SessionID != "aaaa1111-x" {
			t.Fatalf("findSession(%q) = %+v, %v", s, a, err)
		}
	}
	for s, want := range map[string]string{
		"fix bug":  "dddd4444-x",
		"in relay": "eeee5555-x",
		"review":   "ffff6666-x",
		"aaaa1111": "aaaa1111-x",
		"gggg7777": "gggg7777-x",
	} {
		if a, err := findSession(agents, s); err != nil || a.SessionID != want {
			t.Errorf("findSession(%q) = %+v, %v, want %s", s, a, err, want)
		}
	}
	if _, err := findSession(agents, "relay"); err == nil {
		t.Fatal("ambiguous partial name matched")
	}
	if _, err := findSession(agents, "dup"); err == nil {
		t.Fatal("ambiguous short id matched")
	}
	if _, err := findSession(agents, "zzz"); err == nil {
		t.Fatal("unknown session matched")
	}
}

func TestClaudeLogsStderrOnce(t *testing.T) {
	fakeClaude(t, "echo SENT\necho 'Warning: sign-in expires soon' >&2\necho 'Warning: MCP blocked' >&2\n")

	var buf bytes.Buffer
	c := Claude{Log: log.New(&buf, "", 0)}
	for range 2 {
		out, _, err := c.claude(context.Background(), "", nil, "-p")
		if err != nil || string(out) != "SENT\n" {
			t.Fatalf("claude = %q, %v", out, err)
		}
	}
	if got, want := buf.String(), "claude -p: Warning: sign-in expires soon\nclaude -p: Warning: MCP blocked\n"; got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
}

func fakeClaude(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestClaudeErrorQuotesStderr(t *testing.T) {
	fakeClaude(t, "echo 'bad flag' >&2\nexit 2\n")
	_, _, err := Claude{}.claude(context.Background(), "", nil, "-p")
	if err == nil || err.Error() != "claude -p: bad flag" {
		t.Fatalf("err = %v", err)
	}
}

func TestClaudeErrorQuotesStderrAndStdout(t *testing.T) {
	fakeClaude(t, "echo 'Refused: no safety check for Bash'\necho 'Warning: sign-in expires soon' >&2\nexit 1\n")
	_, _, err := Claude{}.claude(context.Background(), "", nil, "-p")
	if err == nil || err.Error() != "claude -p: Warning: sign-in expires soon; stdout: Refused: no safety check for Bash" {
		t.Fatalf("err = %v", err)
	}
}

func TestClaudeErrorKeepsStdoutTailWithStderr(t *testing.T) {
	fakeClaude(t, "printf 'HEAD%0400dEND!'\necho 'Warning' >&2\nexit 1\n")
	_, _, err := Claude{}.claude(context.Background(), "", nil, "-p")
	if err == nil {
		t.Fatal("no error")
	}
	msg, ok := strings.CutPrefix(err.Error(), "claude -p: Warning; stdout: ...")
	if !ok || !strings.HasSuffix(msg, "0END!") || len(msg) != maxStdoutInError {
		t.Errorf("err = %q, want the tail of stdout after stderr", err)
	}
}

func TestClaudeErrorQuotesStdout(t *testing.T) {
	fakeClaude(t, "echo\necho 'Refused: no safety check for Bash'\necho\nexit 1\n")
	_, _, err := Claude{}.claude(context.Background(), "", nil, "-p")
	if err == nil || err.Error() != "claude -p: exit status 1: Refused: no safety check for Bash" {
		t.Fatalf("err = %v", err)
	}
}

func TestClaudeErrorKeepsStdoutTail(t *testing.T) {
	// "あ" is 3 bytes, so the cut falls inside a rune and has to move forward.
	stdout := "HEAD" + strings.Repeat("あ", 200) + "END!"
	fakeClaude(t, "printf '"+stdout+"'\nexit 1\n")
	_, _, err := Claude{}.claude(context.Background(), "", nil, "-p")
	if err == nil {
		t.Fatal("no error")
	}
	msg := strings.TrimPrefix(err.Error(), "claude -p: exit status 1: ")
	if !strings.HasPrefix(msg, "...") || !strings.HasSuffix(msg, "ああEND!") || strings.Contains(msg, "HEAD") {
		t.Errorf("err = %q, want the tail of stdout", err)
	}
	if body := strings.TrimPrefix(msg, "..."); len(body) != maxStdoutInError-2 || !utf8.ValidString(body) {
		t.Errorf("tail = %q, want %d bytes of valid UTF-8", body, maxStdoutInError-2)
	}
}

func TestClaudeErrorWithoutOutput(t *testing.T) {
	fakeClaude(t, "exit 3\n")
	_, _, err := Claude{}.claude(context.Background(), "", nil, "agents")
	if err == nil || err.Error() != "claude agents: exit status 3" {
		t.Fatalf("err = %v", err)
	}
}

func TestDeliver(t *testing.T) {
	// $3 is the plugin dir and the last argument is the command. A session
	// takes messages once its file exists in $STATE.
	state := t.TempDir()
	t.Setenv("STATE", state)
	t.Setenv("LONG", strings.Repeat("x", maxStdoutInError))
	wakeTimeout, wakePoll = 50*time.Millisecond, 10*time.Millisecond
	fakeClaude(t, `printf "%s\n" "$*" | head -1 >> "$STATE/calls"
case $1 in
agents) echo '[{"sessionId":"sid-wake","id":"w","cwd":"'"$STATE"'"}]'; exit ;;
--bg)
	test "$#" = 3 || exit 7
	case $3 in
	sid-copy) touch "$STATE/sid-copy"; echo "note: session sid-copy is already running in the background, so this started a copy as c0py. ..." >&2 ;;
	*) echo "cwd $PWD" >> "$STATE/calls"; touch "$STATE/$3" ;;
	esac
	echo "backgrounded · $3"; exit ;;
stop|rm) exit ;;
esac
test -f "$3/.claude-plugin/plugin.json" && test -f "$3/hooks/register.ts" || exit 9
test "$4" = --no-session-persistence || exit 8
for a; do last=$a; done
set -- $last
if [ "$2" = sid-other ]; then echo "I cannot run that command."; exit; fi
if [ "$2" = sid-ok ] || [ -f "$STATE/$2" ]; then echo "cc-monitors-relay: sent to $2"; exit; fi
if [ "$2" = sid-warn ]; then echo "Warning: sign-in expires soon" >&2; fi
echo "cc-monitors-relay: not sent: no live session on this machine has id $2 ($LONG)"; exit 1
`)
	calls := func() string {
		b, _ := os.ReadFile(filepath.Join(state, "calls"))
		_ = os.Remove(filepath.Join(state, "calls"))
		var cmds []string
		for line := range strings.Lines(string(b)) {
			if f := strings.Fields(line); f[0] != "-p" {
				cmds = append(cmds, strings.TrimSpace(line))
			} else {
				cmds = append(cmds, "send")
			}
		}
		return strings.Join(cmds, "; ")
	}
	c := Claude{}

	if err := c.Deliver(context.Background(), Session{ID: "sid-ok"}, "hello\nworld"); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	if got := calls(); got != "send" {
		t.Errorf("calls = %q", got)
	}

	if err := c.Deliver(context.Background(), Session{ID: "sid-wake"}, "hello"); err != nil {
		t.Fatalf("Deliver to a stopped session = %v", err)
	}
	if got, want := calls(), "send; agents --json --all; --bg --resume sid-wake; cwd "+state+"; send"; got != want {
		t.Errorf("calls = %q, want %q", got, want)
	}

	if err := c.Deliver(context.Background(), Session{ID: "sid-warn"}, "hello"); err != nil {
		t.Fatalf("Deliver to a stopped session with a warning on stderr = %v", err)
	}
	if got := calls(); !strings.HasPrefix(got, "send; agents --json --all; --bg --resume sid-warn; cwd ") || !strings.HasSuffix(got, "; send") {
		t.Errorf("calls = %q, want a resume and a second send", got)
	}

	if err := c.Deliver(context.Background(), Session{ID: "sid-copy"}, "hello"); err != nil {
		t.Fatalf("Deliver when resume starts a copy = %v", err)
	}
	if got, want := calls(), "send; agents --json --all; --bg --resume sid-copy; stop c0py; rm c0py; send"; got != want {
		t.Errorf("calls = %q, want %q", got, want)
	}

	if err := c.Deliver(context.Background(), Session{ID: "sid-gone/x"}, "hello"); !isNotLive(err) {
		t.Errorf("Deliver to a session that does not wake = %v", err)
	}
	if got := calls(); !strings.HasPrefix(got, "send; agents --json --all; --bg --resume sid-gone/x; cwd ") || strings.Count(got, "--bg") != 1 {
		t.Errorf("calls = %q, want one resume", got)
	}

	if err := c.Deliver(context.Background(), Session{ID: "sid-other"}, "hello"); err == nil || !strings.Contains(err.Error(), "I cannot run that command.") {
		t.Errorf("Deliver without the plugin = %v", err)
	}
	if got := calls(); got != "send" {
		t.Errorf("calls = %q", got)
	}
}
