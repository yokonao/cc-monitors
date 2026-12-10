package relay

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const deliveryTimeout = 5 * time.Minute

// wakeTimeout bounds how long Deliver keeps sending to a session it woke until
// the session takes messages.
var (
	wakeTimeout = 30 * time.Second
	wakePoll    = 2 * time.Second
)

// notLive is what the plugin replies for a session with no running process.
const notLive = "cc-monitors-relay: not sent: no live session "

var errNotLive = errors.New("no running process")

// copyNote is how `claude --bg --resume` reports that it started a copy
// instead of continuing the session, with the copy's short id.
var copyNote = regexp.MustCompile(`started a (?:\S+ )?copy as ([0-9A-Za-z_-]+)`)

//go:embed all:plugin
var pluginFS embed.FS

// maxStdoutInError caps the stdout a failed call quotes in its error.
const maxStdoutInError = 300

// Claude implements Sessions with the claude CLI. Messaging a running session
// relies on a headless session running a plugin on relay's behalf.
type Claude struct {
	// Dir is the cwd of the headless sender, which names it to the receiver.
	Dir string
	// Log receives each distinct stderr line of successful calls once per process.
	Log *log.Logger
}

var loggedStderr sync.Map

// agent mirrors one entry of `claude agents --json`.
type agent struct {
	SessionID string `json:"sessionId"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Cwd       string `json:"cwd"`
}

func (c Claude) Resolve(ctx context.Context, session string) (Session, error) {
	agents, err := c.listAgents(ctx, true)
	if err != nil {
		return Session{}, err
	}
	a, err := findSession(agents, session)
	if err != nil {
		return Session{}, err
	}
	return Session{ID: a.SessionID, ShortID: a.ID}, nil
}

// Deliver sends text to session s through the slash command of the embedded
// plugin, which calls $.session.send without a model call. A session with no
// running process, such as an idle background session Claude Code retired, is
// woken first.
func (c Claude) Deliver(ctx context.Context, s Session, text string) error {
	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()

	err := c.send(ctx, s.ID, text)
	if !isNotLive(err) {
		return err
	}
	if err := c.wake(ctx, s.ID); err != nil {
		return fmt.Errorf("wake %s: %w", s.ID, err)
	}
	deadline := time.Now().Add(wakeTimeout)
	for {
		err = c.send(ctx, s.ID, text)
		if !isNotLive(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wakePoll):
		}
	}
}

func (c Claude) send(ctx context.Context, id, text string) error {
	dir, err := os.MkdirTemp("", "cc-monitors-relay-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	sub, err := fs.Sub(pluginFS, "plugin")
	if err != nil {
		return err
	}
	if err := os.CopyFS(dir, sub); err != nil {
		return err
	}

	// Without the plugin the command reaches the model as a prompt, so it is a
	// cheap model with no settings, MCP servers or permissions, and the reply
	// tells whether the plugin ran. No transcript is kept, so deliveries stay
	// out of --resume.
	out, _, err := c.claude(ctx, c.Dir, []string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1"},
		"-p", "--plugin-dir", dir, "--no-session-persistence", "--setting-sources", "",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--model", "haiku", "--permission-mode", "dontAsk",
		"--", "/send-message "+id+" "+text)
	reply := strings.TrimSpace(string(out))
	// Checked before err, which quotes only the tail of stdout.
	if strings.HasPrefix(reply, notLive) {
		return fmt.Errorf("send to %s: %w: %s", id, errNotLive, tail(reply))
	}
	if err != nil {
		return err
	}
	if !strings.HasPrefix(reply, "cc-monitors-relay: sent to ") {
		return fmt.Errorf("send to %s: %s", id, tail(reply))
	}
	return nil
}

func isNotLive(err error) bool {
	return errors.Is(err, errNotLive)
}

// wake continues session id in the background under its own ID. It passes no
// prompt: if the session turns out to be running, Claude Code starts an idle
// copy instead, which is stopped and removed before it does anything. Any flag
// besides the prompt would also start a copy.
func (c Claude) wake(ctx context.Context, id string) error {
	// --bg refuses an untrusted cwd. The session's own cwd is trusted, and a
	// background session wakes in its saved cwd wherever it is resumed from.
	dir := c.Dir
	if agents, err := c.listAgents(ctx, true); err == nil {
		if i := slices.IndexFunc(agents, func(a agent) bool { return a.SessionID == id && a.Cwd != "" }); i >= 0 {
			dir = agents[i].Cwd
		}
	}
	_, stderr, err := c.claude(ctx, dir, nil, "--bg", "--resume", id)
	if err != nil {
		return err
	}
	m := copyNote.FindStringSubmatch(stderr)
	if m == nil {
		return nil
	}
	// The session is live after all; the copy may have exited already, so only
	// rm decides.
	_, _, _ = c.claude(ctx, "", nil, "stop", m[1])
	if _, _, err := c.claude(ctx, "", nil, "rm", m[1]); err != nil {
		return fmt.Errorf("remove copy %s: %w", m[1], err)
	}
	return nil
}

// findSession matches a session ID or short id, then an exact session name,
// then part of a session name, like `claude attach`.
func findSession(agents []agent, session string) (agent, error) {
	lower := strings.ToLower(session)
	for _, match := range []func(agent) bool{
		func(a agent) bool { return a.SessionID == session || a.ID == session },
		func(a agent) bool { return a.Name == session },
		func(a agent) bool { return a.Name != "" && strings.Contains(strings.ToLower(a.Name), lower) },
	} {
		var found []agent
		for _, a := range agents {
			if match(a) && !slices.ContainsFunc(found, func(f agent) bool { return f.SessionID == a.SessionID }) {
				found = append(found, a)
			}
		}
		switch len(found) {
		case 0:
			continue
		case 1:
			return found[0], nil
		default:
			return agent{}, fmt.Errorf("session %q matches more than one session", session)
		}
	}
	return agent{}, fmt.Errorf("session %q not found in claude agents", session)
}

func (c Claude) listAgents(ctx context.Context, all bool) ([]agent, error) {
	args := []string{"agents", "--json"}
	if all {
		args = append(args, "--all")
	}
	out, _, err := c.claude(ctx, "", nil, args...)
	if err != nil {
		return nil, err
	}
	var agents []agent
	if err := json.Unmarshal(out, &agents); err != nil {
		return nil, fmt.Errorf("unparseable claude agents output: %w", err)
	}
	return agents, nil
}

// claude returns stdout even when the command fails.
func (c Claude) claude(ctx context.Context, dir string, env []string, args ...string) ([]byte, string, error) {
	var out, errBuf strings.Builder
	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	// Without it, a process claude spawned (an MCP server, say) that still
	// holds the output pipes keeps Run blocked after ctx is done.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		stderr, stdout := strings.TrimSpace(errBuf.String()), strings.TrimSpace(out.String())
		switch {
		// A warning on stderr, such as the sign-in expiry one, comes with the
		// failure's reason on stdout.
		case stderr != "" && stdout != "":
			err = fmt.Errorf("claude %s: %s; stdout: %s", args[0], stderr, tail(stdout))
		case stderr != "":
			err = fmt.Errorf("claude %s: %s", args[0], stderr)
		// claude -p in auto mode exits 1 with the reason on stdout when it
		// refused an action, as Claude Code 2.1.319 and later do.
		case stdout != "":
			err = fmt.Errorf("claude %s: %w: %s", args[0], err, tail(stdout))
		default:
			err = fmt.Errorf("claude %s: %w", args[0], err)
		}
		return []byte(out.String()), "", err
	}
	if c.Log != nil {
		for line := range strings.Lines(errBuf.String()) {
			line = strings.TrimSpace(line)
			if _, seen := loggedStderr.LoadOrStore(line, true); line != "" && !seen {
				c.Log.Printf("claude %s: %s", args[0], line)
			}
		}
	}
	return []byte(out.String()), errBuf.String(), nil
}

// tail returns the last maxStdoutInError bytes of s, cut at a rune boundary and
// prefixed with "..." if anything was dropped. A final reply puts the reason last.
func tail(s string) string {
	if len(s) <= maxStdoutInError {
		return s
	}
	i := len(s) - maxStdoutInError
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return "..." + s[i:]
}
