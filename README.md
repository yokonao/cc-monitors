# cc-monitors

Monitors for [Claude Code](https://claude.com/claude-code). Each monitor
polls something and emits line-delimited JSON events on stdout, one per line:
`{"event": "...", "data": {...}}`. Diagnostic/retry logging goes to stderr
instead, since `Monitor` only wakes Claude on stdout lines.

Run a monitor under the `Monitor` tool for events that settle within its
deadline, such as CI. For events of unknown timing, such as review comments,
use [`relay`](#relay-experimental) to deliver them to a session regardless of
the deadline. To watch something cc-monitors does not cover, run your own
watcher with [`exec`](#exec).

## Install

Download a prebuilt binary from [GitHub Releases](https://github.com/yokonao/cc-monitors/releases).
Every release ships with a build provenance attestation.

See [docs/install.md](docs/install.md) for other install methods and how to verify a release.

## `pr-ci`

Watches a PR's CI checks. Green is the only terminal state (exit 0); a red
run keeps watching, since a fix push starts a new run.

### Requirements

- [`gh`](https://cli.github.com/) authenticated (`gh auth login`)

### Usage

```
cc-monitors pr-ci <pr-url> [--interval DURATION]
```

`--interval` takes a Go duration (e.g. `30s`, `1m`) and defaults to `30s`.

### Prompt

Add one line to your `CLAUDE.md`:

```
After a PR or fix push, watch CI: Monitor({ command: "cc-monitors pr-ci <pr-url>", description: "PR <number> CI", timeout_ms: 1800000 })
```

### Events

| event           | when                                | data          | exit |
| --------------- | ----------------------------------- | ------------- | ---- |
| `check_failed`  | a check went red (once per failure) | `name`, `url` | —    |
| `checks_passed` | all checks settled green            | `total`       | 0    |

```json
{"data":{"name":"test","url":"https://…"},"event":"check_failed"}
{"data":{"total":3},"event":"checks_passed"}
```

After 5 consecutive `gh` failures, the process exits non-zero with the
reason on stderr.

## `pr-comments`

Watches a PR for new conversation comments, reviews and inline review
comments, until the PR is merged or closed (exit 0). Comments that already
exist at startup are not reported, nor are your own (so Claude's replies via
`gh` don't wake itself). Reviews without a body in the `COMMENTED` state are
skipped, since their inline comments are reported individually.

### Requirements

- [`gh`](https://cli.github.com/) authenticated (`gh auth login`)

### Usage

```
cc-monitors pr-comments <pr-url> [--interval DURATION]
```

`--interval` takes a Go duration (e.g. `30s`, `1m`) and defaults to `30s`.

### Prompt

```
After opening a PR, watch for review feedback: Monitor({ command: "cc-monitors pr-comments <pr-url>", description: "PR <number> comments", timeout_ms: 1800000 }), re-arming it when it expires
```

Since Claude Code 2.1.271, every `Monitor` watch expires after at most 30
minutes and Claude is asked to re-arm it. Reviews can arrive hours later, so
re-arming spends turns while nothing happens, and the watch stops with the
session.

### Events

| event         | when                             | data               | exit |
| ------------- | -------------------------------- | ------------------ | ---- |
| `new_comment` | a new comment or review appeared | `kind`, `id`, `api` | —    |
| `pr_closed`   | PR merged or closed              | `merged`           | 0    |

Events carry no content: read the latest state with `gh api <api>`. `kind` is
`comment` (conversation), `review` or `review_comment` (inline).

```json
{"data":{"kind":"review_comment","id":1583153997,"api":"https://api.github.com/repos/cli/cli/pulls/comments/1583153997"},"event":"new_comment"}
{"data":{"merged":true},"event":"pr_closed"}
```

After 5 consecutive `gh` failures, the process exits non-zero with the
reason on stderr.

## `pr-merge`

Watches a PR until it is merged or closed (exit 0), e.g. to wait for a PR
your work depends on. A PR that is already merged or closed at startup is
reported right away, so a late watch doesn't miss it.

### Requirements

- [`gh`](https://cli.github.com/) authenticated (`gh auth login`)

### Usage

```
cc-monitors pr-merge <pr-url> [--interval DURATION]
```

`--interval` takes a Go duration (e.g. `30s`, `1m`) and defaults to `1m`.

### Prompt

A merge can take hours, so relay it rather than run it under `Monitor`:

```
To wait for a PR to merge, relay it: run `cc-monitors relay add pr-merge <pr-url>`
```

### Events

| event       | when                | data     | exit |
| ----------- | ------------------- | -------- | ---- |
| `pr_closed` | PR merged or closed | `merged` | 0    |

```json
{"data":{"merged":true},"event":"pr_closed"}
```

After 5 consecutive `gh` failures, the process exits non-zero with the
reason on stderr.

## `exec`

Runs a command you provide as a monitor. The command owns polling, diffing
and retries; `exec` enforces the event format and maps the exit status.

### Usage

```
cc-monitors exec [--] <command> [args...]
```

- Each stdout line that is a JSON object with a non-empty string `event` and
  an object `data` is forwarded. Other lines are reported on stderr and
  dropped, so a stray print cannot wake the session
- The command's stderr is passed through
- The command's exit status becomes the monitor's: 0 is a finished watch,
  non-zero a failure

### Relaying

```
cc-monitors relay add exec -- /abs/path/to/watcher [args...]
```

`relay serve` usually runs outside the Claude Code sandbox, so it only runs
commands listed in `$XDG_CONFIG_HOME/cc-monitors/exec.allow`
(`~/.config/cc-monitors/exec.allow` if unset): one absolute path per line,
with blank lines and `#` comments ignored. `relay add exec` rejects any other
command. The list is read on each `relay add`; removing a path does not stop
relays already added, so `relay rm` them.

When `relay` restarts a failed watcher, it sets `CC_MONITORS_LAST_EVENT` to
the last event line it forwarded from it, so the watcher can resume from
there.

## `relay` (experimental)

Runs monitors in a long-lived process and relays their events to the Claude
Code session that registered them. A session can end its turn right after
registering; when an event arrives, the session is woken by a message.
If the session has no running process, for example because Claude Code
retired it while idle, it is woken with `claude --bg --resume` under the same
ID. Remove a session's relays before stopping it if it should stay stopped.

### Requirements

- `relay serve` running. Starting it and keeping it running (launchd, a
  supervisor, a terminal tab, ...) is up to you
- Whatever each monitor needs (e.g. `gh` authenticated) in the environment of
  `relay serve`. Monitors inherit its environment, so setup that exists only
  in your interactive shell is not available to them
- From inside the Claude Code sandbox, the socket allowed in your settings:

  ```json
  { "sandbox": { "network": { "allowUnixSockets": ["/Users/you/.local/state/cc-monitors/relay.sock"] } } }
  ```

`relay serve` keeps using the binary it was started with. Restart it after
updating cc-monitors.

### Usage

```
cc-monitors relay serve                                                   # start the relay process
cc-monitors relay add [--session <id>] <monitor> <target> [monitor flags]  # print the relay ID
cc-monitors relay rm  <relay-id>
cc-monitors relay ls  [--session <id>]
```

`relay add` takes everything from the monitor name onward as the monitor's
command line, run in the caller's cwd. Registering the same session, monitor
and target again updates the monitor flags and prints the existing relay ID.
`--session` takes a session ID, the short `id` from `claude agents`, or a
session name, part of which works as with `claude attach`. It defaults to the
calling session (`$CLAUDE_CODE_SESSION_ID`).

The socket and state live in `$XDG_STATE_HOME/cc-monitors/`
(`~/.local/state/cc-monitors/` if unset). Every `relay` command accepts
`--socket` to use another socket path.

### Prompt

```
After opening a PR, relay review feedback: run `cc-monitors relay add pr-comments <pr-url>`
```

### Notices

Each event line is delivered as-is, prefixed with the monitor and target:

```
[cc-monitors relay] pr-comments https://github.com/o/r/pull/1: {"event":"new_comment","data":{...}}
[cc-monitors relay] pr-comments https://github.com/o/r/pull/1: watch finished.
[cc-monitors relay] pr-comments https://github.com/o/r/pull/1: watch was interrupted. Check for events during the gap.
[cc-monitors relay] pr-comments https://github.com/o/r/pull/1: relay removed after repeated monitor failures.
```

- When the monitor exits 0, the session is told the watch finished and the
  relay is removed
- When the monitor fails, it is restarted with a backoff from 1 minute up to
  30 minutes, and the session is told to check for events missed during the
  gap. After 10 consecutive failures the relay is removed
- When `relay serve` restarts, every restored session is told to check for
  events missed while it was down
- A failed delivery is retried every minute, up to 30 times, then dropped

### Limitations

`relay add` builds on `claude agents --json`, which `claude --help` documents,
though not the fields of the JSON. Messaging a running session is a workaround:
for each event, `relay` writes a plugin to a temporary directory and runs a
headless `claude -p --plugin-dir` whose slash command calls the plugin API's
`$.session.send` without a model call. The headless session keeps no
transcript. Waking a session runs `claude --bg --resume` without a prompt in
the session's cwd. If that starts a copy because the session was running after
all, the copy is stopped and removed before the event is sent to the original.
Claude Code updates may break it.

`relay` follows Claude Code updates, will switch to an official mechanism
once one exists, and may be dropped if it can no longer keep up.

## Development

```sh
go test ./...
golangci-lint run
golangci-lint fmt
```
