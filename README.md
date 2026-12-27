# malachi

A small terminal coding agent in Go, modeled on [tau](https://github.com/huggingface/tau)
(itself a Python port of Pi). It speaks Pi-compatible JSON for messages,
events, and sessions, and reads tau session files.

> [!WARNING]
> **malachi does not ask permission before it acts.** When the model decides
> to run a shell command, write a file, or edit one, it happens immediately:
> there is no approval prompt and no undo. A [sandbox](#sandbox), on by
> default on macOS and Linux, confines what that can touch: writes only in
> the project, temp and build-cache directories; in your home directory,
> reads only in the project, toolchains and directories you allow; no reading
> credentials (`~/.ssh`, cloud and registry tokens) or malachi's own files; no
> network and no local daemons such as Docker or ssh-agent unless you allow
> them.
> But it is a fence, not a VM:
>
> - Inside the project the model can delete or rewrite anything, including
>   `.git/hooks`, which run outside the sandbox when *you* next use git,
>   and files that other tools run, such as `.envrc`, editor tasks and the
>   `Makefile`. malachi warns you when a command changes these (see below),
>   but it cannot stop it. VM mode holds them back instead.
> - Everything a tool returns is sent to your model provider, network on or
>   off, and with the network on whatever a command can read it can send
>   anywhere.
>
> Use it on work you can recover (a version-controlled checkout, committed
> first), and use a container or VM for repositories you do not trust, whose
> files the model will read. The same applies in `-p` and RPC mode, where
> nobody is watching at all.

```text
cmd/malachi   CLI: interactive TUI or print mode (-p)
tui/          full-screen Bubble Tea frontend
rpc/          headless JSONL protocol (-mode rpc)
acp/          Agent Client Protocol for editors such as Zed (-mode acp)
coding/       tools (read, write, edit, bash, fetch, script), MCP servers, system prompt, config, sessions
codemode/     scripts that call tools: QuickJS-ng (WebAssembly) under wazero
mcp/          MCP client over stdio (2026-07-28, falling back to the 2025 handshake)
sandbox/      what commands and file tools may touch; Seatbelt and Landlock backends
ai/           providers over raw net/http + SSE (OpenAI, Anthropic, Google, Bedrock, System One)
agent/        portable brain: messages, events, loop, harness, session tree
```

## Install

With Go 1.27 or newer:

```sh
go install github.com/ddombrow/malachi/cmd/malachi@latest
```

`malachi -version` reports the release it was installed from. To build from a
checkout instead, see [Development](#development).

macOS and Linux are supported. malachi builds on Windows, but its bash tool
needs `bash` or `sh` on the PATH, cancelling a command there stops only the
shell, not the processes it started, and there is no [sandbox](#sandbox):
commands fail until you run with `-sandbox off`.

## Usage

```sh
go tool task install                      # from a checkout: build, install to ~/.local/bin as `malachi`
go tool task uninstall                    # remove it again
go tool task install PREFIX=/usr/local    # elsewhere (may need sudo)
echo 'OPENCODE_API_KEY=...' >> ~/.malachi/.env   # default provider: OpenCode Go

bin/malachi                      # interactive
bin/malachi -p "summarize main.go"
bin/malachi -c                   # continue the latest session in this directory
bin/malachi --model gemini-4-argon --thinking high
bin/malachi -p "..." -mode json  # Pi event stream, one JSON object per line
bin/malachi -list-models         # models the provider serves right now
bin/malachi -list-models -model-type embedding   # every keyed provider's embedding models (or chat, decision)
bin/malachi -mode rpc            # headless: JSON commands in, events out (see RPC mode)
bin/malachi -mode acp            # serve an editor over ACP (see Editors)
bin/malachi -list-sessions       # this directory's sessions, newest first (-cwd: another's)
bin/malachi -resume 2026-11      # resume a session by file path or name prefix
bin/malachi -p "..." -no-session # don't save this run's session to disk
bin/malachi -cwd ~/src/other     # work in another directory
bin/malachi -exec -- make check  # run a command under the sandbox, no model
bin/malachi -embed -model opencode-go/gemini-embedding-2 "text"         # vectors as JSON
bin/malachi -decide -model opencode-go/jev-1.14 -questions q.json "..." # typed answers as JSON
```

For a single run, these flags override the settings:

| Flag | Values | Default |
| --- | --- | --- |
| `-trust` | `yes` or `no`: load this directory's instruction files or withhold them | the `projectTrust` setting |
| `-network` | `on` or `off`: commands' network access | `off` |
| `-loopback` | `on` or `off`: loopback access for sandboxed commands | `on` on Linux; on macOS only when asked for |
| `-sandbox` | `on`, `off`, `vm` or `vm-in-place`: `off` lets commands and file tools reach everything you can; `vm` runs shell commands in a Linux VM on a clone of the project, `vm-in-place` on the project itself (macOS and Linux, experimental; see [VM mode](#vm-mode-experimental)) | `on` |
| `-code-mode` | `off`, `on`, `explore` or `strict` | `on` |

A program that runs malachi as one of several agents can give each its own
role and tools:

| Flag | Effect |
| --- | --- |
| `-role FILE` | FILE's text opens the system prompt in place of the coding assistant's; the tools, instruction files and guidelines still follow it |
| `-tools LIST` | the built-in tools to offer, comma-separated, of `read`, `grep`, `glob`, `bash`, `fetch`, `edit`, `write`, `jobs`, `git`, `llm`, `agent`, `decide`, `question` (default all; `""` for none). A tool left out is not offered, and a script cannot call it either |
| `-no-mcp` | start no [MCP servers](#mcp-servers): `mcp.json` is not read, so only the built-in tools `-tools` names are offered |

`malachi -mode rpc -tools read,grep,glob -no-mcp -role scout.md` makes an
agent that can look but not change anything or run commands. `-tools` limits
only the built-in tools: without `-no-mcp`, the tools of the servers in
`mcp.json` are offered too. RPC's `get_state` reports `role` and `tools`: the
tools the model is offered, which in code mode means `script` (and `view` in
`explore` mode; nothing but `script` in `strict` mode) standing for the
built-ins it reaches; add `-code-mode off` to offer them directly. MCP servers
start in the background, so an MCP tool is
listed once its server is ready (an `mcp_changed` event says so); a prompt
waits for them, so the first run sees their tools.

### Running a command under the sandbox

`malachi -exec` runs one command under the [sandbox](#sandbox) an agent in
the same directory would have, without a model: for a program that checks an
agent's work (its tests, a quality gate) with the same confinement as the
agent's own commands.

```sh
malachi -exec -cwd ~/src/proj -network off -readable ~/src/shared -env GOFLAGS -timeout 10m -- bash .checks/check.sh
```

The command goes after `--`. It runs in `-cwd` (default the current
directory) with your settings' sandbox: it writes only there, in build
caches and in a temp directory of its own, which `TMPDIR` (and `TMP`, `TEMP`)
points at and which is removed when it ends. The shared temp directories
(`/tmp`) are read-only to it, so checks run one after another do not see each
other's files. It reads your home only under readable roots
(settings' and each `-readable DIR`), and gets the default environment plus
each `-env NAME` (API keys never pass). `-network` and `-loopback` override
the settings; `-timeout` defaults to 10 minutes. The sandbox cannot be
turned off here, whatever the settings say: `-sandbox off` is refused, as is
any flag for an agent (`-p`, `-model`, `-role`, `-max-turns` and the rest). stdin
is closed; stdout and stderr pass through as they arrive, each to its own.

malachi exits with the command's status, or with its own where the command
has none to give: 124 when it ran past `-timeout` and was killed, 125 when
malachi could not run it (bad flags, no sandbox on this machine), 126 when it
could not be started (not found, not executable), 128+n when signal n killed
it, and 130 when malachi was interrupted.

`-sandbox vm` runs the command in a VM instead, as a
[VM-mode](#vm-mode-experimental) session's commands run: on a clone of the
project, in a VM with the project's image, setup and volumes, whose way out
is malachi's proxy (`-network` turns it on or off). When the command ends,
what it changed comes back to the project and its commits fast-forward, as
when a session's run settles, whatever its status. What a session would
hold (conflicts, held paths such as `.envrc`, commits that cannot
fast-forward) is held: malachi lists it on stderr and keeps the clone,
saying where, and exits with 122 when the command itself succeeded. The
VM's own `/tmp` is the command's temp directory, and `-readable` roots are
mounted read-only. `-sandbox vm-in-place` runs it in the project itself,
with nothing synced or held ([in place](#vm-mode-experimental)): files
that run outside the sandbox that it changed are listed on stderr, and
the exit status is the command's.

```sh
malachi -exec -sandbox vm -network on -- npm test
```

`-json` prints one JSON object on stdout when the command ends, instead of
passing its output through: what a program running checks reads without
telling the command's output from malachi's. `status` is what malachi
exits with, `exitCode` the command's own (-1 when it has none), `signal`
and `timedOut` say what became of it, `stdout` and `stderr` are its output
(up to 1 MiB each, with `stdoutTruncated` and `stderrTruncated`), `synced`
is what came back from a VM or was held (as RPC's `workspace_synced`),
`filesChanged` what it changed that runs outside the sandbox, `notices`
what malachi would have said on stderr, and `error` why it could not run.

```sh
malachi -exec -json -sandbox vm -vm-volume-key slot-3 -- go test ./... | jq .status
```

### Dropped replies

A model call that fails for a reason that may pass is made again:

- **The reply dies partway** (the connection drops, or the provider reports an
  overload or a server error in the middle of it): up to 5 times, waiting 2,
  4, 8, 16 and then 30 seconds.
- **The provider is down** (no connection, or a server error before any
  reply): up to 15 times in a row, waiting 2 seconds at first and up to a
  minute later on, for about 15 minutes. Each time goes through the
  provider's own quick retries first.
- **The provider goes silent**, before its reply or partway through it: after
  15 minutes without a byte, up to twice. That long, because some models think
  for minutes without a sign of it, and each call may be billed. A provider's
  `stallTimeout` in `settings.json` sets another limit, in seconds, or 0 for
  none, which is the default for a provider on this computer. Keep-alives
  count as a sign of life. A connection that has died without closing, as when
  a laptop slept, is noticed within a minute where the provider speaks HTTP/2.

The same goes for a subagent's calls, scripts' `llm` calls, the summaries of a
compaction and goal reviews. The partial reply stays in the session file but
is not sent to the model again, and none of the tools it was calling run. With
`-p`, what it had written is already on stdout, so the reply appears again
after it, with a note on stderr between them; `-mode json` and RPC mode send a
`stream_retry` event. A retry is not a turn, but its cost counts, a run at its
cost limit is not retried, and the time limit and `esc` end the wait. To give
up on an outage sooner in a headless run, set `-timeout`.

A request the provider refuses (a bad key, a used-up plan, a rate limit it has
already waited out) is not retried this way, nor is one that a wrong `baseUrl`
or an untrusted certificate keeps from being sent.

### Run limits

Headless runs (`-p` and `-mode rpc`) can be given a budget, so an unattended
agent stops instead of running on:

```sh
malachi -p -max-turns 25 -timeout 10m -max-cost 2.00 "Investigate and fix the failing tests"
```

| Flag | Stops a run |
| --- | --- |
| `-max-turns N` | after N model turns. The last is sent without tools, with a note that it is the last, so the model answers with what it has |
| `-max-tool-calls N` | at N tool calls: later calls are refused with a result saying so, and the model gets one turn without tools, with the same note, to answer |
| `-max-cost USD` | once the cost the provider reports reaches USD. It is checked before each call, so the call that crosses it is the last |
| `-timeout D` | after D (such as `90s` or `10m`), cancelling whatever is in progress |

Defaults come from `"limits"` in `~/.malachi/settings.json`, which a flag
overrides (`0` for none):

```json
{ "limits": { "maxTurns": 50, "maxToolCalls": 200, "maxCostUSD": 5, "timeoutSeconds": 1800 } }
```

A limit covers the whole run: everything one prompt starts until the agent
settles, including follow-ups and steers sent during it, automatic compaction
and its summaries (which cost money but are not turns), and recovery from a
request rejected for size. Only cost a provider reports counts, as OpenCode
and OpenRouter do (`reportsCost` in a provider's settings): malachi has no
price list and does not estimate. A cost limit on a provider that reports no
cost is refused rather than left unenforced, and a reply that used tokens but
reported no cost is counted separately, not as free.

In RPC mode the cost limit also caps `embed` and `decide`, which run outside
any run: their costs add up to a running total for the session, separate
from each run's, and once it reaches the limit further calls are refused
(the call that crosses it, and any already under way, are the last). While
a cost limit is set, a model whose provider reports no cost is refused.
`get_session_stats` gives the total as `typedCost`. Like the conversation's
cost, it belongs to the session: `new_session` and `switch_session` start it
again from 0, just as each prompt gets a fresh run budget, so the cost limit
bounds a run or a session's calls, not everything an RPC process spends.

When a limit is reached, `-p` says which on stderr with what was used (turns,
tool calls, cost and time), and exits with status 3 (with `-answer-schema`,
0 or 4: see [Structured answers](#structured-answers)). `-mode json` also prints
a `run_limit_reached` event; RPC mode sends it before `agent_settled`.
Messages still queued wait for the next prompt. The interactive TUI and ACP
take no limits.

The TUI is full-screen: a scrollable transcript above a pinned input and status
bar. Each item gets an icon (❯ you, 💬 reply, 💭 thinking, 👀 read, 🔍 grep,
📂 glob, 🔨 edit, 📝 write, >_ bash, ❌ error); set `"icons": "dots"` in
settings for a Claude Code-style ⏺.
The view follows new output unless you scroll up (mouse wheel, PgUp/PgDn,
Shift+↑/↓, Ctrl+Home/End). Drag over the transcript to select text; releasing
copies it (via OSC 52 and the OS clipboard tool, so it works in terminals
without OSC 52). Hold Shift while dragging for the terminal's own selection. Type while the agent works to steer it, press `esc`
to cancel, and use `/help` for the full command list.

While the terminal window or pane is not focused, malachi tells you when a run
of ten seconds or more ends and when the agent asks you something: with a
desktop notification in Rex, Ghostty, iTerm2, WezTerm and kitty, and with the
terminal's bell elsewhere, tmux included. The notification names the project's
directory and nothing else of the session. A terminal that does not report its
focus gets neither; tmux reports it with `set -g focus-events on`.

malachi also tells the terminal whether it is idle, working, done, failed or
waiting for an answer, with the
[Program Status Protocol](https://www.superlogical.com/rex/docs/build/program-status)
(OSC 7501). Rex marks the tab with it; terminals that do not know it ignore
it. `"notify": false` in settings turns all of this off.

Type `@` to name a file: a list of the project's files opens above the input
and narrows as you type. `↑`/`↓` move, `tab` or `enter` puts the path in the
prompt, a directory goes on to what is in it, and `esc` closes the list. Only
the path is sent; the model opens the file with its own tools if it needs to.
Files git ignores or the sandbox hides are not offered.

`↑` and `↓` go through the prompts you sent before, in this session and in
earlier ones in the same directory; in a prompt of several lines they move
the cursor first, and go on from its first or last line. What you were typing
is kept at the end of the list, and changes to earlier prompts are kept until
you send something. The last 500 are offered, and are saved in
`~/.malachi/prompt-history.jsonl`, which commands in the sandbox cannot read;
a session with `-no-session` saves none. Delete the file to clear them.

| Command | Effect |
| --- | --- |
| `/model` | Switch model; bare `/model` opens a picker of what the current provider serves. `/model <id>` without a provider stays on the current provider when it lists the model (`/model openrouter/<id>` names another) |
| `/scriptmodel [model]` | Show, or set for this session, the model scripts' [`llm` and `agent` calls](#code-mode) use: a name, or part of one if it fits a single model (`/scriptmodel haiku`); `session` goes back to the session's own |
| `/decisionmodel [model]` | Show, or set for this session, the [decision model](#embeddings-and-decisions) scripts' [`decide` calls](#code-mode) ask, named likewise (`/decisionmodel jev`); `off` takes the `decide` tool away |
| `/provider` | Switch provider: pick one (those missing an API key say which; local ones such as Ollama show their address, unchecked), then one of its models; `/provider openrouter` skips the first step |
| `/thinking` | Set the thinking level; bare `/thinking` opens a picker |
| `/new` (or `/clear`), `/resume`, `/session`, `/last` | Start, resume (bare `/resume` opens a picker), or inspect sessions |
| `/compact [note]` | Fold the conversation into a handover the model writes |
| `/trim [bytes]` | Trim old tool output mechanically before the next request |
| `/autocompact [tokens\|default]` | Show, or set for this session, the room automatic compaction keeps for the reply |
| `/ctx` | Context budget: prompt tokens, tool output share, compaction count |
| `/codemode [mode]` | Pick or set the code mode: `off`, `on`, `explore`, `strict` (`ctrl+x` cycles) |
| `/plan [on\|off]` | Toggle or set [plan mode](#plan-mode): a read-only workspace, no `write` or `edit` (`shift+tab` toggles) |
| `/goal [objective]` | Set and run an autonomous [goal](#goal-mode) (subcommands: `status`, `pause`, `resume`, `clear`; optional `--max-cycles N`) |
| `/trust [yes\|no\|parent]` | Decide whether this directory's `AGENTS.md` is obeyed |
| `/sandbox` | Show what commands and file tools may touch |
| `/allow-read <dir>` | Let the model read an existing directory in your home for this session only |
| `/allow-write <dir>` | Add an existing directory as writable for this session only |
| `/network [on\|off]` | Switch commands' network access for this session (`ctrl+o` toggles it) |
| `/changes [paths]` | VM mode: show the changes from the VM held for you, with their diffs |
| `/apply [paths]` | VM mode: bring held changes into the project (all without paths) |
| `/discard [paths]` | VM mode: put the project's version back in the VM (all without paths) |
| `/review [on\|off]` | VM mode: hold every change from the VM until you apply it |
| `/mcp [server]`, `/mcp restart <server>` | Show MCP servers; restart one now |
| `/sidebar` | Show or hide the sidebar (`ctrl+s`) |
| `/diff` | Show or hide uncommitted changes beside the transcript (`ctrl+g`): a summary of the files, then each file's diff with an `[ ask ]` that puts it in the prompt |
| `/help` | Show the full command list and key bindings |
| `/copy`, `/quit` | Copy the latest response (or click any reply's icon to copy that one), exit |

`/compact` and `/trim` are different tools: `/compact` is a lossy,
model-written summary of the conversation, `/trim` is the mechanical
removal of old tool output, replaced by a line saying what each call was
and how it ended. Compaction happens automatically near the context window:
it starts once the conversation passes the window less a reserve for the
reply, an eighth of the window and at least 16,000 tokens by default. Set
`"autoCompactReserveTokens"` to change the reserve (capped at half the window).
The summary is written in the background, between the steps of a long run or
after a run ends, while you and the model keep working; it replaces the
older messages once it is ready and no model call is in progress, and
everything said meanwhile is kept. The status bar says `compacting` until
then, and `esc` cancels it when nothing else is going on. You wait for it
only when the conversation no longer fits the window, when you ask for it
with `/compact`, and in print mode and runs with [limits](#run-limits), which
end once it is in place. A long run prepares its summary early, up to 60,000
tokens before that point (or a third of the way, on a small window), so that a
burst of large tool results does not leave you waiting; nothing is shown or
replaced until the point is reached, and a session that never gets there has
paid for a summary it did not use. If the conversation is too long even for
the summary's own request, its older messages are shortened or left out, and
the result says so. A summary ends with the background jobs still
running, and a note that the messages after it are newer.
Trimming happens only when you ask: done on its own, it took output the
model was still working from, and it went back for it. Set
`"trimToolOutput": true` to trim old output whenever it passes 64 kB (less
on a small context window).

## RPC mode

`malachi -mode rpc` runs headless for another program to drive: a GUI, an
editor plugin, a script. It reads one JSON command per line on stdin and
writes one JSON object per line on stdout, either a response correlated by
`id` or an event, and exits when stdin closes. The protocol is tau's RPC mode,
which follows Pi's, so clients written for those should work here.

```text
→ {"id":1,"type":"prompt","message":"fix the failing test"}
← {"type":"response","command":"prompt","success":true,"id":1}
← {"type":"agent_start"}
← {"type":"message_update","message":{…},"assistantMessageEvent":{"type":"text_delta","delta":"Looking…",…}}
← {"type":"tool_execution_start","toolCallId":"…","toolName":"bash","args":{"command":"go test ./..."}}
→ {"id":2,"type":"steer","message":"only the parser package"}
← {"type":"response","command":"steer","success":true,"id":2}
← {"type":"queue_update","steering":["only the parser package"],"followUp":[]}
…
← {"type":"agent_end","messages":[…],"willRetry":false}
← {"type":"agent_settled"}
```

| Command | Data in the response |
| --- | --- |
| `prompt` (`message`, `streamingBehavior?`, `answer?`), `steer`, `follow_up` | — |
| `abort` | — |
| `get_state` | model, thinking level, `isStreaming`, `isCompacting` (a compaction that prompts wait for), `backgroundCompaction` (`true` while a summary is written that they do not wait for, otherwise left out), session file and id, queue size, `autoCompactReserve`, `autoCompactThreshold`, `projectTrust`, `sandbox`, `codeMode` (whether the script tool is offered, and its `mode`: `off`, `on`, `explore` or `strict`; scripts, calls and failures this session), `planMode`, `questions` (whether the client [answers questions](#questions)), `tools` (the tools offered to the model) and `role` (`-role`'s text, or `""`), `mcp` (each configured server: status, error, tools, roots, whether deferred, `stale` and `staleReason`), `jobs` (each background job: id, command, status, exit code, start time, log file) |
| `get_messages`, `get_last_assistant_text` | the transcript; the last reply's text |
| `get_answer` | the latest run's [answer](#structured-answers) (`answer`, or `null`) and its `tool` |
| `get_available_models`, `set_model` (`provider?`, `modelId`) | model descriptions: the current provider's models, then those of every other provider with a key set, each its live list (its built-in models when the endpoint does not answer). A malachi extension: `types` (`["chat", "embedding", "decision"]`, any of them) lists those types instead, in that order within each provider, and each entry then has a `type`; embedding and decision entries give the endpoint they are called at as `baseUrl`, `openai-embeddings` or `systemone` as `api`, and 0 as `contextWindow` and `maxTokens` |
| `embed` (`model`, `input`: a text or an array of texts, `dimensions?`) | an [embedding model's](#embeddings-and-decisions) `vectors`, in `input`'s order, with `model` and `usage` |
| `decide` (`model`, `state`: a text or any JSON value, `questions`) | a [decision model's](#embeddings-and-decisions) `answers`, keyed like the questions, with `model` and `usage` |
| `exec` (`command`, `timeout?` in seconds, 30 minutes by default) | runs `command` with `sh -c` for the client, not the model, where the session's commands run (its VM, warm volumes and all, in [VM mode](#vm-mode-experimental)) under its sandbox and network setting; nothing reaches the conversation. `exitCode` (-1 when killed), `stdout`, `stderr` (the first MiB of each; `stdoutTruncated`, `stderrTruncated` when cut) and `timedOut`. Refused while a run, compaction or setting change is under way, which wait for it in turn; `abort` stops it. What it leaves is taken as a run's is: a VM's clone syncs, and the events say what came back, was held or runs outside the sandbox. Background jobs keep running and see it: stop them first for a check they must not touch |
| `get_available_thinking_levels`, `set_thinking_level` (`level`) | `levels` |
| `add_writable_root` (`path`), `add_readable_root` (`path`) | canonical path and updated sandbox state |
| `set_network` (`enabled`) | updated sandbox state |
| `get_available_code_modes`, `set_code_mode` (`mode`: `off`/`on`/`explore`/`strict`) | `modes`; the new `codeMode`, as `get_state` reports it |
| `set_plan_mode` (`enabled`) | the new `planMode` |
| `set_questions` (`enabled`), `answer_question` (`questionId`, and `answers` or `dismiss: true`) | the new `questions`; — (see [Questions](#questions)) |
| `get_goal`, `set_goal` (`objective`, `maxCycles?`, `start?`), `pause_goal` (`reason?`), `resume_goal`, `clear_goal` | the session's [goal](#goal-mode) (`goal`, or `null`); `set_goal` with `"start": true` and `resume_goal` start a run and answer before its events |
| `mcp_restart` (`name`) | the servers' state, once it has started or failed |
| `compact` (`customInstructions?`), `set_auto_compaction` (`enabled`) | the summary, `firstKeptEntryId`, token estimates before and after |
| `set_auto_compact_reserve` (`tokens`, or `restoreDefault: true`) | `autoCompactReserve` and `autoCompactThreshold` in force, for this session |
| `new_session`, `switch_session` (`sessionPath` or `sessionId`) | `cancelled` |
| `get_session_stats` | message and token counts, cost, context usage; `typedCost`, what the `embed` and `decide` commands have cost; `scriptCost`, what scripts' `llm`, `agent` and `decide` calls have; and `totalCost`, everything the session has cost, messages since compacted away included (malachi extensions, left out while 0) |
| `set_trust` (`decision`: `trusted`/`untrusted`, `remember?`, `scope?: "parent"`) | the new `projectTrust`; while it is `pending`, `changed` lists the files changed or added since the project was trusted |

Ordering: a `prompt`'s response comes before the events of the run it
starts; any other command's response comes after the events its own work
produced (a `compact`'s `compaction_start` … `compaction_end`, then its
response).

A `prompt` while the agent is working must say what to do with it:
`"streamingBehavior": "steer"` (inject before the next model call) or
`"followUp"` (send when the run would otherwise stop). During a compaction a
prompt is held and sent when it finishes. Besides the agent's events, the
session reports `compaction_start`/`_progress`/`_end`, `queue_update`,
`thinking_level_changed`, `mcp_changed` (a server started, failed, restarted,
changed its tools or went stale; carries `mcp` as `get_state` does),
`jobs_changed` (a background job started or ended; carries `jobs` as
`get_state` does), `code_mode_changed` (carries `codeMode` as `get_state`
does), `plan_mode_changed` (carries `planMode`), `goal_changed` (carries `goal`
as `get_state` does), `goal_review_start` / `goal_review_end` (the goal
reviewer's pass and verdict), `git_hooks_changed` (a
command changed what git runs outside the sandbox; carries `repo` and
`changes`), `project_files_changed` (a command changed files in the project
that run outside the sandbox, such as `.envrc` or the `Makefile`; carries
`dir` and `changes`, each `added`, `changed` or `removed` and a path),
`run_limit_reached` (a run stopped at one of its
[limits](#run-limits); carries `limit`, `message`, `limits` and `spent`),
`stream_retry` (a model call [failed](#dropped-replies) and will be made
again; carries `attempt`, `maxAttempts`, `delayMs` and `errorMessage`),
`question` and `question_closed` (see [Questions](#questions)),
`answer` (the [answer](#structured-answers) of a run that asked for one, or
why there is none) and `agent_settled` (all work for a prompt is done, except
a summary being written in the background).

The `compaction_*` events of a summary written in the background carry
`"background": true`, as does a `stream_retry` of its model call. Prompts are
taken meanwhile, and its `compaction_end` can come during a later run or
between runs. `abort` stops the run if there is one, otherwise the summary. A
client that closes stdin before `compaction_end` drops it.

Differences from tau, checked by `rpc/golden_test.go`: `compact`,
`get_available_models`, `embed`, `decide` and `exec` are answered from a goroutine, so their responses can
come after later ones (correlate by `id`; this keeps `abort` working during a
long compaction). `set_trust`, `projectTrust`, `set_network`, the roots,
`mcp_restart`, code mode, plan mode, questions, `set_auto_compact_reserve`, `autoCompactReserve`,
`autoCompactThreshold`, `backgroundCompaction`, `tools`, `role`, a prompt's `answer`, `get_answer`, the `answer`
event, `embed`, `decide`, `exec` and `get_available_models` `types` are Malachi extensions, covered by recordings of malachi in
`rpc/testdata/malachi` (`go test ./rpc -run TestGoldenExtensions -update`
rewrites them). Trust and instruction files
are withheld until a client decides, as in `-p`. Malformed or oversized
records (over 16 MiB) are answered with `"command":"parse"` and reading
continues.

### Questions

An RPC client that can answer the agent's questions says so, after which
scripts get the [`question` tool](#code-mode) (in every code mode but `off`,
and unless `-tools` leaves it out):

```
→ {"id":1,"type":"set_questions","enabled":true}
← {"type":"response","command":"set_questions","success":true,"id":1,"data":{"questions":true}}
…
← {"type":"question","questionId":"q1","questions":[{"question":"Which database?","options":["Postgres","SQLite"]}]}
→ {"id":2,"type":"answer_question","questionId":"q1","answers":[["SQLite"]]}
← {"type":"question_closed","questionId":"q1","answers":[["SQLite"]]}
← {"type":"response","command":"answer_question","success":true,"id":2}
```

`answers` has one array per question: the options chosen (several only where
the question has `multiple`), or any other text; an empty array leaves that
question unanswered. `"dismiss": true` instead of `answers` refuses them all,
and the agent goes on without. The run waits until then, or until `abort` or
its time limit, which keeps counting; `question_closed` then has neither
`answers` nor `dismissed`. One question event is open at a time. The setting
lasts through `new_session` and `switch_session`, and changes only between
runs.

### Structured answers

A run can hand back its result as data that fits a JSON Schema, instead of
prose for the caller to parse. In RPC mode a prompt carries `answer`, for the
run it starts only:

```text
→ {"id":1,"type":"prompt","message":"Review the change","answer":{"schema":{"type":"object","properties":{"verdict":{"enum":["pass","fail"]},"findings":{"type":"array","items":{"type":"string"}}},"required":["verdict"]},"tool":"verdict","description":"Your verdict on the change."}}
…
← {"type":"answer","tool":"verdict","answer":{"verdict":"fail","findings":["parse.go: the error is dropped"]}}
← {"type":"agent_settled"}
```

The run offers a tool (`tool`, default `answer`; `description` says what the
answer is for) whose parameters are `schema`, an object schema. A call that
does not fit comes back to the model as an error listing what is wrong; one
that fits ends the run. A model that stops without answering is reminded,
twice at most. Every such run ends with exactly one `answer` event, before
`agent_settled` (and after `run_limit_reached`): `answer` when it gave one,
otherwise `error`, saying why (`no answer: the agent stopped without calling
verdict, after 2 reminders`, `no answer: the run stopped at the turn limit
(25)`, `no answer: the run was aborted`). On a limited run's last turn the
answer tool stays callable and every other tool is refused. `get_answer`
returns the latest run's answer again. A steer, a follow-up or a prompt held
through a compaction cannot ask for an answer: they do not start a run.

In print mode, `-answer-schema FILE` asks for one: the file is a JSON Schema
(its `description`, if any, describes the tool) or `{"schema", "tool",
"description"}`. stdout then holds only the answer, as one line of JSON (the
agent's text goes to stderr). The exit status then says whether there is an
answer: 0 with one, even when the run reached a limit on the way, and 4
without one, whatever the reason (a limit, an error, an agent that would not
give one), which goes to stderr. In `-mode json` the answer is an `answer` event like RPC's.

```sh
malachi -p -answer-schema verdict.json "Do the tests cover the parser's error paths?" | jq .verdict
```

### Embeddings and decisions

Embedding and decision models are called on their own, outside any run (but see
[`decide` in scripts](#code-mode)), from RPC (`embed`, `decide`) and the command line (`-embed`, `-decide`), which
print the same JSON. They take a model as `provider/model`; see
[Configuration](#configuration) for the providers that serve them, or ask:
`get_available_models` with `"types": ["embedding", "decision"]`, or
`malachi -list-models -model-type embedding`, lists those of every provider
whose key is set. A call does not count against a run's limits; in RPC
mode the cost limit caps the session's calls together (see
[run limits](#run-limits)).

An embedding model turns texts into vectors:

```sh
malachi -embed -model opencode-go/gemini-embedding-2 -dimensions 256 "fix the parser" "add a flag"
# {"model":"gemini-embedding-2","vectors":[[...],[...]],"usage":{...}}
```

Each argument is one text; with none, stdin is one. `-dimensions` shortens
the vectors, on models that support it.

A decision model answers typed questions about a state with probabilities,
not prose. Questions are named; each has `instructions`, saying what is
asked, and is a `yesNo` (optionally saying
what `yes` and `no` mean), a `choice` among two or more `options` (each
named, with what it means), or a `score` on two or more `levels`, lowest
first:

```json
{"ui":   {"type": "yesNo", "instructions": "Does this change touch the user interface?"},
 "area": {"type": "choice", "instructions": "Which part does it change?",
          "options": {"cli": "command-line flags", "rpc": "the RPC protocol", "docs": "documentation only"}},
 "risk": {"type": "score", "instructions": "How risky is it to ship?", "levels": ["trivial", "moderate", "high"]}}
```

```sh
git diff | malachi -decide -model opencode-go/jev-1.14 -questions questions.json
# {"model":"jev-1.14","answers":{
#   "ui":   {"type":"yesNo","yes":0.79},
#   "area": {"type":"choice","choice":"cli","probabilities":{"cli":1,"docs":0,"rpc":0},"confidence":1},
#   "risk": {"type":"score","score":0.07,"levelProbabilities":[0.94,0.06,0],"confidence":0.91}},
#  "usage":{...}}
```

The state is the arguments joined, or stdin; a JSON object or array goes to
the model as JSON, anything else as text. A `yesNo` answer has `yes`, the
probability that the answer is yes; a `choice`, the likeliest `choice` and
each option's probability; a `score`, the probability-weighted mean level
(counting the first as 0, so it can fall between levels) and each level's
probability. `confidence`, from 0 to 1, is left out when the model gives
none. In RPC, `decide` takes the questions as `questions` and the state as
`state`.

Both exit 0 with the JSON on stdout, 1 when the call fails (the reason on
stderr) and 2 for a bad request: a missing or malformed argument, a model of
the wrong type, or a provider prefix that names no provider (`nosuch/model`
is refused unless the default provider lists a model by that name). They take `-timeout` (default 2 minutes) and
refuse an agent's flags.

## Editors (ACP)

`malachi -mode acp` serves an editor over the
[Agent Client Protocol](https://agentclientprotocol.com), version 1: JSON-RPC
on stdin and stdout, one message per line. Zed speaks it natively; in VS Code,
use an ACP client extension. In Zed, add malachi to `settings.json`:

```json
"agent_servers": {
  "malachi": { "type": "custom", "command": "/path/to/bin/malachi", "args": ["-mode", "acp"] }
}
```

then start a new malachi thread from the agent panel. `-model`, `-thinking`,
`-trust`, `-sandbox`, `-network` and `-code-mode` in `args` apply to every session the
editor opens; each session is opened in the project the editor names, and
saved and resumed like any other.

- **What works.** Streamed replies and thinking, a card per tool call (its
  file and output; an edit or a write shows as the editor's own diff, and a
  command that exits non-zero as failed), Stop, a model picker (the chat
  models of every provider whose key is set, each provider's live list once
  it arrives, as `get_available_models` gives them), a thinking-level picker,
  a network on/off picker while the sandbox is on
  (like `/sandbox` in the TUI: it changes only that session), the context
  meter, and reopening past threads (`session/list`, `session/load`, which
  replays the conversation).
- **The sandbox is the boundary.** malachi asks no per-tool permission, and
  uses neither the editor's file system nor its terminal: commands and file
  tools run in malachi's own sandbox, as in the TUI. Zed's agent sandbox
  settings (`agent.sandbox_permissions`, its writable paths) are for Zed's
  own agent and change nothing here; widen malachi's with `/allow-read`,
  `/allow-write`, the network picker, or `sandbox` in `~/.malachi/settings.json`.
- **Questions.** Where the editor can show forms (ACP elicitation, which Zed
  has), scripts get the [`question` tool](#code-mode). A question is a form in
  the thread: pick an option or type an answer, which wins over the option
  picked, or is added where several are allowed. Decline and Cancel both
  dismiss it, and Stop takes it down. The answers are then shown as a notice,
  or in the reply where the editor has no notices.
- **Project trust.** When a project's instruction files are undecided, the
  first prompt brings up the editor's permission dialog: trust for this
  session, always, not now, or never. Dismissing it sends nothing.
- **MCP servers from the editor** are ignored unless `settings.json` says
  `"acp": {"editorMcpServers": true}`; then they run under the same rules as
  `mcp.json`'s (installed commands, sandboxed, a minimal environment), and
  `mcp.json` wins a name clash. Only stdio servers are accepted.
- **Slash commands.** `/sandbox` shows what malachi's sandbox allows in that
  session (the same report as in the TUI). `/allow-read <dir>` and
  `/allow-write <dir>` widen the sandbox for that session, with the same limits as in the TUI (not
  your whole home, nothing hidden). `/scriptmodel [model]` shows or sets the
  model scripts' `llm` and `agent` calls use, and `/decisionmodel [model]` the
  one their `decide` calls ask. `/codemode [off|on|explore|strict]` shows or
  sets the code mode, which the Code mode option also picks. `/plan [on|off]`
  shows or sets [plan mode](#plan-mode), which the Plan mode option also
  picks. `/goal [objective]` sets and runs an autonomous [goal](#goal-mode)
  (or manages it with `status`, `pause`, `resume`, `clear`). `/autocompact
  [tokens|default]` shows or sets the room automatic compaction keeps for the
  reply, for that session. malachi handles them itself; they never reach the
  model.
- **Other folders in the window.** Folders an editor opens beside the
  project (ACP's `additionalDirectories`) become readable for that session,
  as `/allow-read` would make them; writing there still takes `/allow-write`
  or `writableRoots`.
- **A weakened sandbox is said.** When the sandbox is off or cannot confine
  commands here, the session says so once: as a notice if the editor shows
  them, else at the start of the first reply.
- **Not yet.** Other slash commands, images in prompts, and ACP v2.

Zed's `dev: open acp logs` shows the traffic; malachi's own notes go to
stderr, which Zed keeps in its log.

## Configuration

API keys can be exported in your shell or kept in `~/.malachi/.env`
(`KEY=value` lines; a non-empty shell variable takes precedence). Only that
file is read, never a `.env` in the project directory, so a repo's own secrets
don't leak into the agent's shell commands.

`~/.malachi/settings.json` (or `$MALACHI_HOME/settings.json`) overrides or adds
providers. Built-in providers are `opencode-go`, `opencode`, `amazon-bedrock`, `openai`, `openrouter`, and `ollama`.

`opencode-go` and `opencode` share `OPENCODE_API_KEY` but bill differently:
`opencode-go` is the OpenCode Go subscription, within its usage limits;
`opencode` is OpenCode Console (formerly Zen), pay-as-you-go from your
prepaid balance, with more models (Claude Sonnet and Opus, GPT 6.x, the
Gemini 4 family). A model picked as `opencode/<model>` spends that balance.

```json
{
  "defaultProvider": "opencode-go",
  "defaultModel": "grok-4.7",
  "thinkingLevel": "medium",
  "commandEnvAllowlist": ["GOCACHE", "GOMODCACHE"],
  "icons": "emoji",
  "notify": true,
  "projectTrust": "ask",
  "providers": {
    "local": { "baseUrl": "http://localhost:8080/v1", "defaultModel": "qwen", "thinkingLevels": ["off"], "contextWindow": 128000 },
    "my-gateway": { "baseUrl": "https://gw.example/v1", "apiKeyEnv": "GW_KEY", "sessionHeader": "x-session-id", "wireApi": "responses" }
  }
}
```

`bashTimeoutSeconds` stops a command the model gave no timeout for after that
many seconds (default 600; `-1` for no limit). A command's output beyond the
display limit is saved to a file under `$TMPDIR/malachi-spill/`, up to
64 MiB; anything past that is counted but not kept. A session's files are
removed when it closes, and ones left by a crash after seven days.

Commands receive only a small default environment (`PATH`, `HOME`, temporary
directory and locale/terminal settings). Add names to `commandEnvAllowlist`
when a build needs other variables, for example `GOCACHE` or `GOMODCACHE`.
Variables loaded from `~/.malachi/.env` and provider API-key variables are
always withheld from commands, even if listed there. Do not allowlist a secret
unless you intend the model-run commands to be able to read it.

A model's context window is what `/ctx` and the status gauge measure
against, and what auto-compaction and the tool-output ceiling are sized
from. malachi takes the first of:

1. the provider's `contextWindows` entry for the model, as in
   `"contextWindows": {"claude-haiku-5-5": 1000000}`;
2. the window the provider's model list (`GET /models`) reports for it,
   which OpenCode (`limit.context`) and OpenRouter (`context_length`) do; a
   session fetches the list in the background when it opens, and keeps it
   for an hour;
3. the provider's `contextWindow`;
4. 128000.

Plain OpenAI-compatible endpoints, such as AWS Bedrock Mantle, list only
model ids, so give those models' windows in `contextWindows`. Use real
published figures: a window that is too large will not warn you before the
provider rejects a request.

Some models are served only over the OpenAI Responses API (`/responses`)
rather than `/chat/completions`; on OpenCode Go and Console that is the GPT,
Grok and Muse models, which the built-in presets route there. A provider's
`responsesModels` lists them. A model the gateway refuses on chat with "does
not support this protocol" is moved to `/responses` automatically for the rest
of the session, so newly added models work before they are listed.

Set `wireApi` to `"responses"` to use `/responses` first for every model on a
provider (for example, for AWS Bedrock Mantle). `"chat-completions"` forces
`/chat/completions`; leaving it unset keeps the model-list and automatic-fallback
behavior.

The `amazon-bedrock` provider speaks Bedrock's own Converse API (streamed),
so it reaches every model Bedrock serves, Claude included. It signs in with a
[Bedrock API key](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html)
in `AWS_BEARER_TOKEN_BEDROCK` (put it in `~/.malachi/.env`); AWS access keys,
profiles and SSO are not supported. Its region is the provider's `region`,
else `AWS_REGION`, else `AWS_DEFAULT_REGION`, else `us-east-1`; a `baseUrl`
(a VPC endpoint, say) wins over all of them. It has no default model, so name
one, usually an inference profile id from the Bedrock console:

```sh
bin/malachi --model amazon-bedrock/<inference-profile-id>
```

```json
{ "providers": { "amazon-bedrock": { "region": "us-east-2", "defaultModel": "<inference-profile-id>", "contextWindows": { "<inference-profile-id>": 200000 } } } }
```

Thinking levels become an extended-thinking budget for Claude models (1k
tokens for `minimal` up to 32k for `xhigh`, with the reply's token limit
raised to make room) and are not sent to other models. Bedrock does not list
models' context windows, so give them in `contextWindows`.

Google's Gemini API (`generateContent`, streamed) and Anthropic's Messages
API (`/messages`, streamed) are the other chat APIs malachi speaks. A
provider with `"api": "google-generative-ai"` or `"api": "anthropic-messages"`
serves every model over that API from its `baseUrl`. An OpenAI-compatible
provider can also route individual models there with `googleModels` /
`googleBaseUrl` and `anthropicModels` / `anthropicBaseUrl`, or automatically
from a model list's `recommended_api` (`"messages"`, `"responses"`,
`"generate-content"`, `"interactions"`). The OpenCode Go and Console presets
set both, routing Gemini models over Google's API, Claude, Qwen and MiniMax
Messages models over Anthropic's API, and Responses-only models over
`/responses`. On Gemini, thinking levels map to low, medium and high (Gemini
cannot turn thinking off, so `off` asks for low), and thought signatures go
back with the turns they came from. On Anthropic Messages, Claude 4.6 and
later use adaptive thinking with `output_config.effort`, earlier Claude and
non-Claude models use a `budget_tokens` thinking budget, and prompt caching
is enabled on the system prompt and conversation tail.

Embedding and decision models are not for chat, and a session refuses them.
A program that embeds malachi calls them through `coding.NewEmbedder(home,
ref)` and `coding.NewDecider(home, ref)`: an embedder turns texts into vectors
over the OpenAI `/embeddings` API, and a decider asks a decision model typed
questions (yes/no, choice, score) over the System One API and gets back
calibrated probabilities. A provider lists them in `embeddingModels` and
`decisionModels`, and serves them from `embeddingsBaseUrl` (default `baseUrl`)
and `decisionsBaseUrl`. The OpenCode Go preset sets all four, for
`gemini-embedding-2`, `qwen3-embedding-8b`, `text-embedding-3-small`,
`gemini-decision-1`, `gpt-6-luna-decision` and `jev-1.14`; enable the ones
you use in the OpenCode console. A model the endpoint's list types as
`embedding` or `decision` is refused for chat and left out of the model picker
too.

From the command line and RPC, the same models are reached through
[`-embed`, `-decide`, `embed` and `decide`](#embeddings-and-decisions); a
program can also use `Settings.Embed` and `Settings.Decide`, which take and
give those calls' JSON shapes.

A program that embeds malachi can have a session's agent hand back its
result as data instead of prose: `coding.Options.Answer` takes a JSON Schema
(an object), and the session offers an `answer` tool with those parameters.
The session checks each call against the schema; one that does not fit comes
back to the model as an error listing what is wrong, and one that fits ends
the run. `Session.Answer()` returns it as JSON. An agent that stops without
answering is reminded, twice at most. `RunOptions.Answer`, with
`Session.PromptRun` or `SubmitRun`, asks one run for an answer instead, and
such runs report it as an `AnswerEvent`. The check covers `type`, `enum`,
`const`, `properties`, `required`, `additionalProperties`, `items`, the
length and size limits, `anyOf` and `oneOf`.

A program that runs commands for the agent outside a session, such as a
project's tests or quality gate, can run them with `coding.RunCommand`. That
uses the sandbox a session in the same directory would have: built from your
settings, with the same on/off overrides, extra readable directories, the
filtered environment (API keys never pass) and a timeout; `PrivateTmp` gives
the command a temp directory of its own in place of the shared ones. A program that
runs malachi as a process does the same with [`malachi -exec`](#running-a-command-under-the-sandbox).

`coding.LookupModel(ctx, settings, ref)` tells a program about a model before
it runs one: the provider it resolves to, its type (chat, embedding or
decision), context window, whether it takes images, whether replies report
their cost, and whether the configuration or the endpoint's model list names
it at all (a misspelled id does not). `ProviderConfig.ListModels` describes
every model a provider knows.

Each reply's usage records what it cost, in USD, when the gateway reports it:
OpenCode's list price (which on a Go plan is what the request is worth, not
what it was charged), and OpenRouter's charge (with your own provider key, its
fee plus the provider's charge). Other endpoints leave it at zero. A
provider's `reportsCost` says which do; it is set for OpenCode Go, OpenCode
Console and OpenRouter.

Requests carry `User-Agent: malachi/<version>`. A provider's `sessionHeader`
sends the session id (stable across `-c`/resume) on every request; OpenCode Go
requires `x-opencode-session`, which the built-in presets set.

Project instructions come from `AGENTS.md` (or `CLAUDE.md`) in `~/.malachi`
and in every directory from `/` down to the working directory — but only
where you have agreed to them. See [Project trust](#project-trust). Sessions
are append-only JSONL under `~/.malachi/sessions/<project>/`.

### Code Mode

The `script` tool runs a short JavaScript program in which every other tool
is a function, so the model can chain or fan out calls and get back only
what the script prints or returns:

```js
const [mod, hits] = await Promise.all([
  tools.read({ path: "go.mod" }),
  tools.grep({ pattern: "TODO", output: "files" }),
]);
return hits.details.results.map(r => r.path).filter(p => p.endsWith(".go"));
```

Each call returns `{text, details, isError}`: `text` is what the model would
see, and `details` is the same result as data. Every built-in tool declares
a schema for its details, so a script reads fields instead of parsing text:
grep's matches with their paths and lines, bash's exit code, the patch an
edit made. A script also gets far more of a command's output than the model
is shown: bash's `details.output` holds it whole up to 1 MiB, and the start
and end of anything longer, so a script can run the tests and return only
the failures. The script tool's description lists each
tool's fields, and `describeTool(name).details` gives the whole schema. An
MCP tool's details carry the server's `structuredContent`, described by the
server's own output schema when it declares one.

In a git repository scripts also get a `git` tool, which the model is not
offered directly: `status`, `log`, `diff`, `show` (a file as of a
revision) and `blame` (which commit last changed each line), all as data,
so one script can take a branch's diff and read around each hunk:

```js
const { details } = await tools.git({ action: "diff", base: "main" });
return details.files.flatMap(f => f.hunks.map(h => `${f.path}:${h.new_start} ${h.header}`));
```

A diff from `base` starts where the branch left it, so the base's own later
work stays out. The tool only looks; commits and the rest are still bash's.
git runs in the sandbox as a command does, without the hooks, external
diffs, textconv and fsmonitor programs the repository's configuration may
name.

A script can call a model itself, with an `llm` tool the model is not offered
directly: one request, with no tools and no conversation, for judging,
sorting, extracting from or summarizing text the script holds. With a
`schema` (JSON Schema) the answer comes back as data that fits it:

```js
const files = (await tools.glob({ pattern: "docs/*.md" })).details.paths;
return Promise.all(files.map(async (path) => {
  const { text } = await tools.read({ path });
  const r = await tools.llm({
    label: `check ${path}`,
    prompt: `Does this page describe a removed feature?\n\n${text}`,
    schema: { type: "object", properties: { stale: { type: "boolean" }, why: { type: "string" } }, required: ["stale", "why"] },
  });
  return { path, ...(r.isError ? { error: r.text } : r.details.value) };
}));
```

An answer that does not fit goes back to the model with what is wrong, for
three tries in all; the check covers the same keywords as a
[structured answer](#structured-answers)'s, so `$ref` and `pattern`, say, guide the
model but are not checked. Calls use the session's model with little
thinking, unless you set another, such as a cheaper one, in `settings.json`
or with `/scriptmodel` in the TUI and editors:

```json
"scriptModel": "opencode-go/claude-haiku-5-5",
"scriptModels": ["opencode-go/gpt-6-luna", "opencode-go/glm-5.2"]
```

`scriptModels` lists others a script may name for a call, so you can ask for
one in a prompt ("check each file, using luna"). The model picks from that
list and no further, and cannot change your setting.

What the calls cost counts toward a [run's cost limit](#run-limits), though
they are not turns or tool calls, and each reports its own as
`details.costUSD` where the provider says. A script's record of its calls has
the cost of each, failed ones included, as `costUSD`, and their total: `-mode
json` prints it, the session file keeps it, and the TUI shows it beside the
calls. The status bar shows what the whole session has cost, resumed or not,
with compaction summaries and, until you close it, goal reviews. In the TUI, where no limit applies,
only the 200 calls a script may make in all bound them. After a provider's rate or
usage limit, the script's later calls are refused. `-tools` can leave `llm`
out.

Where a question takes looking around rather than one model call, a script can
give it to a subagent with `agent`: an agent with a conversation of its own,
which searches and reads until it can answer. Its last reply, or with a
`schema` its checked answer, goes to the script:

```js
const rs = await Promise.all(["acp", "rpc", "tui"].map((dir) => tools.agent({
  label: `errors in ${dir}`,
  prompt: `How does the code under ${dir}/ report a failed run to its user? Cite files and lines.`,
})));
return rs.map(r => r.text).join("\n\n");
```

Subagents only look. They get `read`, `grep`, `glob`, `bash`, `fetch` and
`git`, of those your session has, under [plan mode](#plan-mode)'s sandbox even
when yours is off, so the project cannot be written to. Where commands cannot
be confined, and in VM mode, they go without `bash` and `git`. They get your project's
instructions, but no scripts, MCP servers or questions, and cannot start
subagents of their own.

A script may start 20, of which 4 run at once. Each has 50 turns, after which
it must answer with what it has (`details.incomplete`), and 10 minutes, which
the script's own timeout does not count. They use the same model as `llm`
calls, what they cost counts toward the run's cost limit, and they never
outlive the script. A subagent's conversation is not saved. `-tools` can leave
`agent` out.

A script can also ask a [decision model](#embeddings-and-decisions), which
answers typed questions with probabilities instead of text, for sorting,
filtering or ranking many items. Name one in `settings.json`, or for a session
with `/decisionmodel` in the TUI and editors, and scripts get a `decide` tool;
without one there is none:

```json
"decisionModel": "opencode-go/jev-1.14"
```

```js
const { paths } = (await tools.glob({ pattern: "docs/*.md" })).details;
const rs = await Promise.all(paths.map(async (path) => {
  const { text } = await tools.read({ path });
  const r = await tools.decide({
    state: text,
    questions: { stale: { type: "yesNo", instructions: "Does this page describe a removed feature?" } },
  });
  return { path, stale: r.isError ? null : r.details.answers.stale.yes };
}));
return rs.sort((a, b) => b.stale - a.stale).slice(0, 10);
```

The questions and `details.answers` have the shapes described under
[decision models](#embeddings-and-decisions). The model that writes the script
cannot choose the decision model. Costs and provider limits are treated as for
`llm` calls: a cost limit on a decision model whose provider reports no cost
refuses the call. `-tools` can leave `decide` out.

Scripts can also ask you something, with a `question` tool the model is not
offered directly:

```js
const r = await tools.question({ questions: [
  { question: "Which database?", options: ["Postgres (recommended)", "SQLite"] },
] });
return r.isError ? r.text : r.details.answers[0];
```

In the TUI the questions take the input box's place: pick an option (`space`
selects several, where that is allowed) or type your own answer, and `esc`
dismisses them. The transcript stays scrollable meanwhile. An answer is only
text for the script; it cannot approve anything or change the sandbox. The
script's timeout stops while it waits for you.

The tool is there only when somebody can answer: in the TUI, in an
[editor](#editors-acp) that can show forms, as Zed can, and in RPC mode once
the client says so ([Questions](#questions)). With `-p` the model is told
that nobody can answer, and to state what it assumed instead. While a
[goal](#goal-mode) is active a question fails with the same advice, so an
unattended session does not stop to wait. Nor is it offered where `-tools`
leaves out `question`.

A script can do nothing the model could not do one call at a time with the
same tools and bash. It runs
in QuickJS-ng compiled to WebAssembly, with no filesystem, network,
environment or timers of its own, and each call it makes runs the real tool
under the same sandbox, refusals included. Calls made together run
together, up to eight at once, where the tool allows it (reads and searches;
not edits or commands, which wait for the calls before them and hold up those
after). The script goes on with each result as it comes, and a call it did not
wait for is still finished before the script ends. A script stops at `bashTimeoutSeconds` or its own `timeout`, at
200 calls, or at a 256 MiB heap. Its output is cut like a command's, with
the rest in a spill file, and the calls it made are recorded in the tool
result's details. In the TUI a running script lists its calls as they go,
a finished one shows a tally and the start of its output, and `/last` shows
its code, every call and the whole output.

The interpreter is compiled on the first script and cached under your user
cache directory (`~/Library/Caches/malachi/codemode` on macOS,
`~/.cache/malachi/codemode` on Linux). Set `"codeMode": false` to leave the
tool out.

Models rarely reach for scripts on their own, even when exploring a
codebase would cost a fraction as much. To make them, set:

```json
{ "exploreInScripts": true }
```

read, grep and glob are then offered only through scripts: the script
tool describes them in full, the model is told not to explore with bash
instead, and a `view` tool shows it image files, which scripts cannot.
Everything else, edits and commands included, stays a direct call. It is
an experiment: compare the tokens a task takes with it on and off.

For the strictest form, set:

```json
{ "strictCodeMode": true }
```

Strict mode offers the model only the `script` tool, plus the answer tool
of a run that has one, which must be called directly since its result ends
the run, and the tools of any MCP server `mcp.json` marks `"deferred":
false`. Every other built-in tool, git included, is reached through
scripts, and the script tool describes each of them in full. Because no
`view` tool is offered, the model cannot look at image files in this mode.
`strictCodeMode` wins over `exploreInScripts` when both are set.

The setting decides the mode a session starts in, unless `-code-mode
off|on|explore|strict` says otherwise. The mode in effect carries over to the next
session on `/new`, `/resume` or RPC's `switch_session`. To switch while it runs,
press `ctrl+x` in the TUI (off → on → explore → strict) or use `/codemode`; editors
get a Code mode option, and RPC clients `set_code_mode`.

### Fetch

The `fetch` tool GETs a URL and returns it as text: HTML reduced to readable
text with its links, JSON and other text as is, binary refused. It follows
your network setting: with the network off (the default), it is refused
like a command's connection. It never connects to loopback, private,
link-local (including the cloud metadata address `169.254.169.254`) or
shared-address-space hosts, checking the address actually dialed, after DNS
and on every redirect, and it ignores proxy variables. To limit it further,
list the hosts it may reach (presets such as `@go` and `@github` stand for a
toolchain's hosts; in VM mode the list limits commands too):

```json
{ "sandbox": { "fetchHosts": ["pkg.go.dev", "*.github.com"] } }
```

It reads at most 10 MiB of a response; text past the display limit goes to a
spill file. Scripts call it as `tools.fetch({url})`, several at once with
`Promise.all`. Whatever it fetches is untrusted input to the model.

### Background jobs

A command that does not exit, such as a dev server or a file watcher, can be
started as a background job: `bash` with `background: true` returns at once
with the job's id and whatever it printed in its first half second. The
`jobs` tool lists the session's jobs, reads what a job has printed since it
was last read (waiting up to 30 seconds for more, if asked), and stops one,
asking it to exit and killing it three seconds later if it has not.

The TUI's sidebar lists them, and RPC's `get_state` reports them as `jobs`.
Jobs run under the same sandbox as any command. At most eight run at once.
They carry over across `/new` and resume, like MCP servers, and end with the
session: a command left running with `&` is no one's and outlives malachi,
so prefer a job. A job's output is kept in memory up to 1 MiB, and all of it
(up to 64 MiB) in a log file the job's output names.

With the network off, a job can serve on localhost only where commands have
a loopback (see the network under [Sandbox](#sandbox)). On Linux they do
by default, and a session's commands share it, so a later command reaches a
job's server. On macOS they do only once you set `"loopback": true` or pass
`-loopback on`; until then a server cannot listen at all, and its job says so.

### MCP servers

malachi runs local [MCP](https://modelcontextprotocol.io) servers you
configure in `~/.malachi/mcp.json`, in the common `mcpServers` shape. That
is the only place servers come from: a repository cannot add one, and the
sandbox hides `~/.malachi`, so no tool can read or change the file.

```json
{
  "mcpServers": {
    "memory": {
      "command": "malachi-memory",
      "description": "Notes about the user and their projects that persist between sessions",
      "env": { "MEMORY_DB_PATH": "${HOME}/.local/share/malachi-memory/memory.grafeo" },
      "writable": ["~/.local/share/malachi-memory"]
    },
    "time": { "command": "mcp-server-time", "deferred": false }
  }
}
```

- **Installed commands only.** `command` must be an installed program: a
  path or a name on `PATH`. Launchers that fetch code each time they start
  are refused (`npx`, `uvx`, `bunx`, `pipx run`, `pnpm dlx`, `npm exec`,
  `uv tool run`, `docker run`, ...), as are wrappers such as `env` or
  `sudo` and interpreters given inline code (`bash -c`, `node -e`). Install
  the server instead (`npm i -g <package>`, `uv tool install <package>`, a
  binary) and point `command` at it.
- **Local servers only.** Each server is a process malachi starts and talks
  to over stdio. Remote and HTTP servers are not supported.
- **Sandboxed.** A server runs under your session's sandbox, network
  setting included, plus its own `readable` and `writable` directories
  (`~` allowed). Those belong to the server's process alone: bash and the
  file tools never get them, and hidden paths stay hidden. A server whose
  sandbox changes (the network toggled, a root added) shows "restart
  pending" and restarts on its next call, since a process's sandbox is
  fixed when it starts.
- **A minimal environment.** Servers get the same small environment as
  commands, plus the variables their `env` names. `${NAME}` takes a value
  from your environment; malachi's own API keys are refused. Put tokens in
  `env`, never `args`: any process can read another's command line.
- **Deferred by default.** A server's tools are not sent to the model with
  every request. The system prompt gets one line per server (its
  `description`), and the model finds and calls the tools from a script:
  `searchTools("mcp__memory")`, then `tools.mcp__memory__recall({...})`.
  `"deferred": false` offers a server's tools directly, as
  `mcp__<server>__<tool>`; with Code Mode off, every server's are.
- **The rest.** `"tools": [...]` offers only the named tools, and
  `"disabled": true` turns a server off. Servers start in the background
  when a session opens and carry over across `/new` and resume. One that
  fails to start is retried after a backoff (5 seconds, doubling to 5
  minutes), and output is cut like a command's, with a spill file.

`/mcp` lists every server with its status, protocol version, command, roots,
how its tools are offered and the tools, or one server with `/mcp <name>`.
`/mcp restart <name>` restarts one now, past any backoff. The sidebar shows
each server's status, and a failed one's last line of stderr. Starts,
failures and restarts go to the diagnostics log.

malachi speaks MCP 2026-07-28 and falls back to the 2025 `initialize`
handshake for older servers.

### Skills

Skills are know-how in the [Agent Skills](https://agentskills.io/specification)
layout: a directory holding `SKILL.md`, whose frontmatter has a `name` and a
`description` saying when it applies, beside any scripts and references it
uses. The system prompt lists each skill's name, description and path; the
model reads the file when a task matches. `/skill:<name> [request]` sends a
skill's whole text with your request, and `/skills` lists them with anything
skipped. Skills written for Pi, tau, Claude Code or Codex work unchanged.

```text
~/.agents/skills/release-notes/
├── SKILL.md        ---
│                   name: release-notes
│                   description: Use when writing release notes or a changelog entry.
│                   ---
│                   Start with ... read style.md first.
└── style.md
```

They are found, first first, in `.agents/skills` from the working directory
up to the repository's top (once the project is [trusted](#project-trust)),
then `~/.agents/skills`, then the paths in the `skills` setting. A name
found twice keeps the first and warns. Only `<name>/SKILL.md` counts: a
loose `foo.md` is reported with how to move it. A skill without a
description is skipped; `disable-model-invocation: true` keeps a skill out of
the list, for use by name only. Each skill's directory becomes readable to
commands (read-only), so the model can read it and run its scripts. Skills
in `~/.malachi` are not loaded: malachi's home is hidden from commands.

A program that embeds malachi decides with `coding.Options.Skills`: a
function given the skills found, returning the ones to use, its own
included, or none.

### Plan mode

Plan mode lets the model investigate and propose a plan without changing
anything. Turn it on with `/plan on` or `shift+tab` in the TUI, the Plan mode
option or `/plan` in an editor, `set_plan_mode` over RPC, or `"planMode":
true` in `settings.json` to start every session in it. It lasts for the
session and carries into `/new` and `/resume`; it is refused while the agent
is working.

The sandbox enforces it, and is turned on for it even when the session's is
off (where commands cannot be sandboxed, they fail rather than run
unconfined). Commands, background jobs, scripts, git and MCP servers can read
what they could before, plus the project and its repository, and write only
to a private scratch directory that `TMPDIR`, `TMP` and `TEMP` point at: not
the project, `.git`, the shared temp directory, caches or any granted root.
The caches tools write as they work point into the scratch directory too
(`XDG_CACHE_HOME`, `GOCACHE`, `PYTHONPYCACHEPREFIX`), so builds and tests
still run, from a cold cache. A tool that writes into the project itself,
such as `cargo`'s `target`, does not.
Background jobs running when it turns on are stopped, and `/allow-write` is
refused. `write` and `edit` are left out, and the system prompt says plan
mode is on, so the model does not try.

Plan mode is also how to make an agent that must not change what it judges,
such as a reviewer or a verifier: give it a [role](#usage) (`-role`) and turn
plan mode on. With a role, the prompt says only that the workspace is
read-only, not that the task is a plan: the role says what the task is. MCP tools are offered only where their
server marks them `readOnlyHint`; that is the server's own claim, confined
by the sandbox around the server process but not checked by malachi.
Turning plan mode off gives back the normal sandbox and tools.

### Goal mode

Goal mode turns a session into an autonomous, evidence-gated loop toward a
persistent objective. Start one with `/goal <objective>` (optionally
`/goal --max-cycles N <objective>`) in the TUI or an ACP editor, `set_goal`
over RPC, or `-goal "<objective>"` (with optional `-goal-max-cycles N`) for
`-p` or interactive TUI startup.

When the agent would otherwise stop, a reviewer pass inspects the objective,
changed/read files, bounded diff (the clone's diff in VM mode, or the
repository diff otherwise), and recent transcript including `edit` patches,
`write` contents, and tool outputs, returning `complete`, `continue` (with a
concrete next step), or `blocked`. While active, the goal is injected into the
system prompt, survives automatic compaction, and is persisted in the session
file (`goal_change`) across `/resume` and `-c`.

Manage an active goal with `/goal` (or `/goal status`), `/goal pause`,
`/goal resume`, and `/goal clear`. Pressing `esc` / aborting a run, hitting a
[run limit](#run-limits), encountering a provider error, reaching the cycle cap
(default 25; extended automatically on `/goal resume`), or making no observable
progress across consecutive cycles (default 3) pauses the goal instead of
clearing it. Configure defaults in `settings.json` under `"goal"`:

```json
"goal": {
  "maxCycles": 25,
  "maxStalledCycles": 3,
  "reviewerModel": ""
}
```

In headless `-p -goal` runs, exit status is `0` when the goal completes, `3` at
a run limit, and `5` when the goal settles as `blocked` or `paused`.

### Project trust

An `AGENTS.md` is a file the *project* supplies, and supplying one is exactly
what you would do if you could get someone to open a repository: its contents
become the agent's instructions. So they are withheld until you decide.
Instruction files must be regular files; symlinked `AGENTS.md` and `CLAUDE.md`
files are ignored.

```json
{ "projectTrust": "ask" }
```

`ask` (default) withholds and tells you which files were held back. `always`
and `never` skip the question. Withheld files are named at startup and in
`-p` mode; their contents are never printed. A `/trust yes` or `/trust no`
choice is saved in the current session and restored when that session resumes;
it does not change the global trust store. `/trust yes --save` or
`/trust parent` remembers the choice globally for the directory or its parent.

| Command | Effect |
| --- | --- |
| `/trust` | Show what is withheld and pick yes, no (both for this session) or parent |
| `/trust yes` | Load them (this session, if you have not answered yet) |
| `/trust yes --save` | Load them, remembered for this directory |
| `/trust parent` | Remember trust for the parent, covering every package beneath it |
| `/trust no` | Decline |

Decisions live in `~/.malachi/trust.json` and are inherited: a decision about
a directory applies to everything beneath it, and the nearest one wins, so one
package can differ without disturbing its siblings. Refusing a parent is not
offered, because that would withhold instructions from unrelated repositories
that merely share an ancestor. `-trust yes`/`-trust no` applies to one run.

A yes is for the files as they were when you said it. A repository that
was clean when you trusted it may not be after the next pull, and a command
can rewrite its files too. So a saved yes records what each instruction
file and skill held, and a session's yes is recorded with the session, and
each holds only while they are unchanged. A file changed or added since is
asked about again, naming it: `/trust yes --save` (or `save` in the
`/trust` picker) loads them and remembers them as they are, and `/trust
yes` loads them for the session alone, and in the sessions `/new` starts
from it, while the files stay as they were. A directory opened under a yes
saved for its parent has its files recorded the first time, along with the
directories between it and the parent, and one with no instruction files
at all is noted too, so that files a pull brings later are asked about; a
directory never opened takes in whatever it holds when first opened.
Decisions saved by earlier versions record the files the next time they
are used. A session reads the files when it opens and when you decide, and
not again: one that comes or changes meanwhile waits for a new session or
another `/trust`, and `/skill:<name>` refuses a project skill whose file
changed since.

A project's skills (its `.agents/skills`, see [Skills](#skills)) are
instructions too, and wait for the same decision.

Your own `~/.malachi/AGENTS.md` is never gated — those are your instructions,
not project input. Trust governs whether instruction *files* are instructions
or ignored; what tools may touch is the [sandbox](#sandbox)'s job.

### Sandbox

Commands the model runs are confined by the operating system, and the file
tools (read, write, edit, grep, glob) check the same rules themselves:

- **Writes** only under the project, the temp directories, build and
  package caches, the Go module cache, and npm's, cargo's, Maven's and
  Gradle's download caches. In the user cache directory (`~/.cache` on
  Linux, `~/Library/Caches` on macOS) that is the caches of compilers,
  package managers, linters and test tools, by name (`go-build`, `pip`,
  `uv`, `yarn`, `pnpm`, `ms-playwright`, `ccache` and so on), and not the
  directory: shells load code from it on Linux (oh-my-zsh's and fish's
  completions, Powerlevel10k's instant prompt), and apps keep the updates
  they are about to install there on macOS, so what is written there can
  run outside the sandbox. A tool whose cache is not on the list fails to
  write it: add it to `"writableRoots"` (on Linux the directory must exist
  first, for those on the list too). On Linux `/dev/shm` is writable as
  well, since semaphores and shared memory live there.
- **Toolchains are read-only**, since you run them outside the sandbox too:
  `~/.rustup`, `~/.cargo/bin`, the JDKs Gradle installs (`~/.gradle/jdks`),
  the Mavens `mvnw` does (`~/.m2/wrapper`), and the packages `npx` keeps
  (`~/.npm/_npx`). Installing one is yours to do, or to allow for a session
  with `/allow-write ~/.rustup`. For `npx`, a command can use a cache of
  its own: `npm_config_cache="$TMPDIR/npm" npx ...`.
- **Reads in your home directory** only under the project, the writable
  directories and the toolchains commands need to run: cargo, rustup, nvm,
  pyenv, rbenv, asdf, volta, bun, deno, mise, uv, pnpm, sdkman, gradle and
  maven directories, `~/go/bin`, `PATH` entries, git's configuration, and the
  directory holding malachi. Everything outside your home stays readable,
  since commands need the system's files. When malachi starts inside a git
  repository, the repository's top level is readable and its git directories
  (including a linked worktree's shared `.git`) are writable, so git works
  from a subdirectory or a worktree; a repository holding your whole home
  directory is ignored. A command can still tell whether a path in your home
  exists, but not list it or read it.
- **No reading or writing** malachi's home (`~/.malachi`: your API keys,
  sessions, settings) or credential stores: `~/.ssh`, `~/.gnupg`, `~/.aws`,
  `~/.azure`, `~/.kube`, `~/.docker/config.json`, `~/.config/gh`,
  `~/.config/gcloud`, `~/.netrc`, `~/.git-credentials`, `~/.npmrc`,
  `~/.pypirc`, cargo and Terraform credentials, Maven's `settings.xml` and
  Gradle's `gradle.properties` (repository passwords and signing keys; both
  tools build without them), and the macOS keychains. malachi's own cache is
  hidden too (it holds the script interpreter as machine code, which
  malachi runs), and on Linux so are your runtime directory
  (`/run/user/<uid>`: display authority cookies, and podman's registry
  credentials) and the systemd journal.
- **The network** is off by default: commands cannot open IP connections,
  listen for them (a dev server on localhost included), or resolve names
  (which would carry hostnames out as DNS queries), and on Linux cannot
  create sockets of any family but Unix and netlink. Downloads
  (`go mod download`, `npm install`, `git fetch`) fail until you turn it on
  with `/network on`, `-network on`, or `"network": true`. On Linux a
  command still has a loopback of its own, so a test suite that starts a
  server on localhost works: each command gets a network namespace with
  nothing but a loopback interface in it, where it can serve and connect to
  itself but reach neither the network nor services on your own localhost.
  A session's commands share that namespace, so one reaches a server another
  left running as a [background job](#background-jobs).
  `"loopback": false` (or `-loopback off`) takes that away too. It runs the
  command in a user namespace, where files that are not yours appear owned
  by `nobody` (access is unchanged), and it takes a system that allows
  unprivileged user namespaces, which Ubuntu 23.10 and later restrict
  (`kernel.apparmor_restrict_unprivileged_userns`; how to allow them is under
  "How it works" below). Where there are none,
  commands have no network at all, and malachi says so at startup if you set
  `"loopback": true` yourself, and in any command the sandbox then refuses.
  On macOS the loopback is shared with everything you run, so it is off
  unless you set `"loopback": true` (or pass `-loopback on`). Then commands
  may connect to localhost, and to nothing beyond it, but that reaches every
  local service you run (databases, other dev servers), and a server they
  start can listen on any interface, where other machines can reach it:
  Seatbelt cannot confine listening to loopback. That is still less than
  turning the network on, and malachi says so at startup. `/sandbox` shows
  which loopback, if any, is in force.
  This is about commands only: malachi itself still sends the conversation,
  tool output included, to your model provider.
- **Local daemons are out of reach.** Commands cannot connect to Unix sockets
  such as Docker's or ssh-agent's. Through those a command could act outside
  the sandbox: start a container with your home directory mounted, or push
  with your loaded keys. On macOS, sockets under writable directories, name
  resolution and logging still work. On Linux, a command can make Unix
  sockets and use them among its own processes (process pools, language
  servers and browsers talking to their children need that), but not reach
  one made outside the sandbox; that takes a recent kernel (Landlock ABI 9),
  and on an older one commands cannot create Unix sockets at all.
  `"unixSockets": true` lifts this, along with that protection.
- **Devices are out of reach**, the GPU included, so a command that renders
  or computes on it finds no device (on Linux, Mesa falls back to drawing
  on the CPU). `"gpu": true` opens the graphics drivers by name, for
  rendering and compute off screen, and nothing else: a command still
  cannot open a window. It is off by default because those drivers are a
  large part of the kernel to expose. On macOS, Apple silicon is tested;
  the drivers of Intel Macs are listed but untested. On Linux it opens the
  render nodes (`/dev/dri/renderD*`), which carry rendering and compute and
  cannot set a display's mode, and leaves the display's own nodes closed;
  an AMD GPU under Mesa is tested (OpenGL and OpenCL). AMD's compute
  device for ROCm (`/dev/kfd`) opens and answers, though ROCm itself is
  untested, as are NVIDIA's proprietary driver and WSL's GPU, whose devices
  are listed.
- **Terminals are closed.** A command runs without a controlling terminal
  and cannot open a terminal device, so it cannot read what you type in
  your other terminal windows or write to them. On macOS that also means no
  pseudo-terminals: `script`, tmux and `expect` fail in a command. A
  terminal a command makes for itself is the same kind of device as your
  other windows, and macOS cannot tell them apart, so `"pty": true` opens
  both: pseudo-terminals work, and a command can read and write every
  terminal you have open. On Linux commands get no pseudo-terminals either
  by default, but there `"pty": true` costs nothing in privacy: commands
  get a set of pseudo-terminals of their own, in which your other windows
  do not exist. The price is different. To be allowed to make that set, a
  command runs in a user namespace, where every file not owned by you
  appears to belong to `nobody`. Access is unchanged, but programs that
  check who owns a file notice: `ssh`, for one, refuses its system
  configuration. It also needs a system that lets unprivileged processes
  make user namespaces; where it does not, malachi says at startup that
  the setting has no effect.
- **API keys** that malachi loaded from its `.env`, or that a provider's
  `apiKeyEnv` names, are removed from commands' environment. This holds even
  with the sandbox off. On Linux, malachi also marks its own process
  non-dumpable so child commands cannot read the original environment through
  `/proc`; this disables core dumps, and malachi refuses to run as root. This
  process-inspection protection is complemented by a Seatbelt rule on macOS
  that denies sandboxed commands access to information about other processes.

```json
{
  "sandbox": {
    "enabled": true,
    "network": false,
    "loopback": true,
    "unixSockets": false,
    "gpu": false,
    "pty": false,
    "services": [],
    "writableRoots": ["~/scratch"],
    "readableRoots": ["~/src/tau"],
    "readAnywhere": false,
    "hiddenPaths": ["~/.config/my-token"],
    "unhiddenPaths": ["~/.m2/settings.xml"]
  }
}
```

`writableRoots`, `readableRoots` and `hiddenPaths` add to the defaults.
`unhiddenPaths` takes paths off the default hidden list, for a build that
needs one, such as Maven's `settings.xml` for a private repository; it cannot
unhide malachi's home or anything in `hiddenPaths`. `readAnywhere` lets the
model read your whole home directory, hidden paths aside. Settings are read only
from `~/.malachi/settings.json`, which the sandbox hides, so a project cannot
widen its own sandbox. `-sandbox off` turns the sandbox off for one run, and
`-sandbox on` turns it on over a setting. `/network on` and `/network off`
switch commands' network access for the rest of the session, from the next
command; `-network on` does it for one run, and RPC clients send
`set_network` with `{"enabled": true}`. `-loopback on` and `-loopback off`
override the loopback setting for one run.
`/sandbox` shows what is in force.
`/allow-read <dir>` lets the model read one existing directory in your home
for this session only, the same way; hidden paths stay unreadable.
`/allow-write <dir>` adds one existing directory to the writable roots for
this session only; the path is resolved and printed, and the grant takes effect
on the next tool call. Filesystem roots, your entire home directory, and paths
overlapping hidden locations are refused. The grant is not saved in settings
and is lost when starting or resuming another session. Model-run tools can
modify or delete everything in an allowed directory.
RPC clients hear about every such change as a `sandbox_changed` event
carrying the sandbox as `get_state` reports it.
On a terminal at least 100 columns wide, a sidebar beside the transcript
shows the session's surroundings (its `×`, `ctrl+s` or `/sidebar` hides it). Its
sandbox section shows whether the sandbox is on, the network (click it, or
press `ctrl+o`, to switch), the readable and writable directories (built-in
toolchain, cache and temp directories are counted rather than listed), and
how many paths are hidden. Its trust section shows whether the project's
instruction files are loaded and what decided it (`/trust` changes it). Its
code mode section counts the session's scripts, their calls and failures.
Its MCP section, shown when servers are configured, lists each server's
status; click one for its details.
malachi's version sits at the top of the sidebar, beside its `×`.
The status bar says `unsandboxed`, `sandbox unavailable`, `network on` or
`loopback only` when those apply. When a command fails in a way that looks
like the sandbox, its result tells the model to ask you rather than work
around it.

How it works:

- **macOS** runs commands under `sandbox-exec` with a generated profile.
  Apple deprecated the tool but offers no replacement, and other coding
  agents rely on it too. The profile denies by default: a command can run
  and signal processes, read system information, use files and sockets as
  the policy allows, and reach a short list of system services (user
  lookups, logging, preferences, file-change events, and with the network on
  name resolution and certificate trust). It cannot ask another program to
  act for it, so `open`, the clipboard (`pbcopy`, `pbpaste`), AppleScript
  and the keychain do not work in a command, and neither do devices (IOKit),
  apart from the GPU if you allow it. A debugger works on what the command
  started and cannot attach to your other programs. A tool that needs a
  service that is not on the list fails, often with an error that does not
  say why; the system log names what was refused, and `"services"` in the
  sandbox settings allows more by exact name:

  ```sh
  log show --last 1m --predicate 'process == "launchd" AND eventMessage CONTAINS "Sandbox restriction"'
  ```

  Sandboxes do not nest on macOS, so a tool that starts its own fails
  inside malachi's. `swift build` is one: run it as
  `swift build --disable-sandbox`, which skips SwiftPM's sandbox while
  malachi's still applies (for a package built by `xcodebuild`, the option is
  `-IDEPackageSupportDisableManifestSandbox=YES`). malachi tells the model so
  when it sees the error. `xcodebuild test` does not work by default: it
  goes through the test-manager daemon, which UI tests also use to drive
  other apps. `swift test` covers a package; for an app project, list the
  daemon yourself:
  `"services": ["com.apple.testmanagerd", "com.apple.testmanagerd.control"]`.
  Headless browsers: Chromium's headless shell runs, started without its
  own sandbox since sandboxes do not nest. Playwright's headless Chromium
  does both by default. Puppeteer needs to be told:
  `puppeteer.launch({ headless: "shell", args: ["--no-sandbox"] })`, and
  its browsers made readable with `"readableRoots": ["~/.cache/puppeteer"]`. The
  full Chrome binary in headless mode registers as an app first: under
  Playwright (`channel: "chrome"`) it runs with
  `"services": ["com.apple.coreservices.launchservicesd"]`, and under
  Puppeteer, where it is the default, it does not run. A browser with a
  window does not run, nor does headless WebKit, and Firefox does not start
  inside any macOS sandbox.
  A service you list acts with your full access, not the command's, so a
  list is only as tight as its loosest entry. The iOS simulator is the plain
  case and stays closed: a program started in a simulator
  (`simctl spawn`) runs outside the sandbox and can read hidden paths and
  write anywhere you can. Listing `com.apple.CoreSimulator.CoreSimulatorService`
  switches the sandbox off for any command that cares to use it.
- **Linux** uses Landlock (kernel 5.13 or later) for files and a seccomp
  filter for sockets, on x86-64, arm64, riscv64 and loong64. malachi applies
  it through itself, with nothing else to install.
- **Failing closed.** Where the sandbox cannot run (an older kernel, Windows,
  `sandbox-exec` gone), malachi says so at startup and commands fail rather
  than run unconfined. That includes malachi started by a command of its
  own: a sandbox cannot be built inside one, on either system. Its test
  suite, run that way, skips the tests that need a sandbox.
- **Saying what it cannot do.** On Linux before 6.2, Landlock cannot stop a
  command truncating a file, so a command can empty any file you can write,
  though not read a hidden one or write contents outside the writable
  directories. The sandbox still runs there, and malachi says so at startup.
- **User namespaces, for the loopback and pty settings on Linux.** Both start
  each command's helper in a user namespace of its own, which takes a system
  that lets an unprivileged process make one and keep its capabilities
  there. Ubuntu 23.10 and later (and Lima's Ubuntu images) let one be made
  but take its capabilities away. `/sandbox` shows whether the loopback is in
  force, and `sysctl kernel.apparmor_restrict_unprivileged_userns` prints 1
  where Ubuntu restricts them. To allow them for every program:

  ```sh
  echo 'kernel.apparmor_restrict_unprivileged_userns=0' | sudo tee /etc/sysctl.d/60-userns.conf
  sudo sysctl --system
  ```

  or for malachi alone, with an AppArmor profile naming its binary (the
  helper is the same binary):

  ```sh
  sudo tee /etc/apparmor.d/malachi <<'EOF'
  abi <abi/4.0>,
  include <tunables/global>
  profile malachi /home/you/.local/bin/malachi flags=(unconfined) {
    userns,
  }
  EOF
  sudo apparmor_parser -r /etc/apparmor.d/malachi
  ```

  The profile does not cover `go test`, whose test binaries are built at
  temporary paths. In a Lima VM, the sysctl can go in the instance's
  `lima.yaml`, which runs it at every boot (restart malachi after it has
  run, since malachi asks once at startup):

  ```yaml
  provision:
  - mode: system
    script: |
      #!/bin/sh
      sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
  ```

What it does not stop:

- **Anything in the project.** The model can delete or rewrite files there.
  That includes `.git/hooks`, which run with no sandbox when *you* next use
  git. Commits need `.git` writable, and Landlock cannot keep part of a
  writable directory read-only, so malachi watches instead: after each tool
  call, when a background job ends and when a run finishes, it looks at
  what git would run and warns you about anything new. That is a hook added
  or changed (in `.git/hooks`, `core.hooksPath`, submodules or a linked
  worktree's repository), configuration that names a program
  (`core.fsmonitor`, `core.sshCommand`, a diff or merge driver, a filter, an
  `ext::` remote, an include, or any key it does not know to be harmless),
  and `.git` itself being replaced. Ordinary changes, such as remotes,
  branches and `user.email`, pass quietly. It warns after the fact, so look
  before you next run git there. A background job that keeps running can
  change things between those looks.

  Other files in the project run outside the sandbox too, when you or another
  tool use it: `.envrc` (direnv), editor settings (`.vscode/`,
  `.zed/`, `.idea/`), coding agents' settings, instructions and skills
  (`.claude/`, `.gemini/`, `.cursor/`, `.opencode/`, `.agents/`,
  `.mcp.json`, `AGENTS.md`, `SKILL.md` and their like, in any folder), CI and hook
  managers, `Makefile` and its kin, cargo's and mise's configuration, and
  `package.json` scripts. These are the files VM mode holds
  (`"vmHeldPaths"` adds to them here too), and malachi watches them the same
  way: added, changed or removed, as a file or a link, it warns, naming
  them. A change to `package.json` counts only in its scripts,
  `packageManager` or `gypfile`. What you change between runs is yours and
  passes quietly, unless a background job is running. The folders the list
  names (`.vscode/`, `.github/workflows/`, `.cargo/` and the like) are read
  first, and one too large to read (over 10 000 entries) is reported as
  such, as is a top folder of over 50 000. The rest of the project is read after, passing over dependency and
  build folders (`node_modules`, `.venv`, `target` and the like) and any
  folder too large to read, and stops after 50 000 entries, so in a larger
  tree (a session started in your home directory) the rest goes unwatched.
  After a tool call the look runs in the background; when a run finishes,
  the warning comes before the run is over.
- **What your builds take from the caches.** Commands can write the package
  caches (Go's modules, cargo's registry, `~/.m2/repository`,
  `~/.gradle/caches`), and most tools check a package when they download it,
  not when they use it. So a command could change code there that your next
  build, outside the sandbox, compiles or runs. The Go toolchains go
  downloads are in its module cache, and the Gradles `gradlew` installs in
  `~/.gradle/wrapper`, which it cannot run without writing. Some caches hold
  programs you run directly, and stay writable because their tools cannot
  work in the sandbox without them: the environments `uvx` and `pipx` run
  (`uv`, `pipx`), `pre-commit`'s hooks, which run at your next commit, the
  Bazel `bazelisk` runs, the browsers of Playwright, Puppeteer and Cypress,
  and the code Hugging Face models bring (`huggingface/modules`). VM mode
  has caches of its own and shares none of these.
- **Anything readable and not hidden** can be read: everything outside your
  home directory, and the readable directories inside it. With the network
  on it can be sent somewhere. Whatever a tool returns is sent to the model
  provider, network on or off.
- **On Linux**, the names inside a hidden directory can be listed, though not
  their contents. While the home directory is private, the directories that
  hold it (`/`, `/home`) cannot be listed either: Landlock would extend the
  listing to everything under them.
- **Signalling your other programs.** A command can stop or kill any process
  of yours, malachi included. Keeping signals inside the sandbox would also
  keep a command from stopping a server an earlier command left running.
- **On Linux, changing a file's metadata.** Landlock covers a file's contents,
  not its mode, timestamps or extended attributes, so a command can `chmod`
  or `touch` any file you own, hidden ones and those outside the writable
  directories included. It could make a private key world-readable or
  unusable, though it cannot read or rewrite it.
- **Other programs' command lines.** A command can read the arguments of
  your other processes (on Linux through `/proc/<pid>/cmdline`, on macOS by
  asking the kernel, though `ps` itself is refused there), so a secret passed
  as an argument to something else you are running can be seen. Their
  environments cannot.
- **On Linux**, 32-bit programs get no sockets, whatever the
  network setting: on x86-64 they run otherwise, and on other architectures
  they are killed. The socket filter can only read the native system-call
  table, so it refuses what it cannot check.
- **On Linux**, a writable directory that itself contains a hidden path (say,
  malachi run in your home directory) cannot gain new entries at its top
  level.

#### VM mode (experimental)

`-sandbox vm`, or `"vm": true` in the `sandbox` settings, runs shell commands
and background jobs in a Linux VM of the session's own, and has the session
work on a copy of the project rather than the project. malachi runs the
VM itself with [libkrun](https://github.com/containers/libkrun), which it
loads when VM mode starts, so it needs no other build:

- **On macOS** (Apple silicon): `brew install libkrun e2fsprogs`. macOS
  lets only a program signed for it use the hypervisor, so a malachi that
  is not (one built with `go`) signs a copy of itself, ad hoc and with
  that one entitlement, and runs VMs with it; the copy is kept in
  `~/.malachi/vm/bin`.
- **On Linux** (x86_64 or arm64): install `libkrun` and `libkrunfw`
  (packaged by Fedora, Arch and others) and `mkfs.ext4`, and have read and
  write access to `/dev/kvm` (usually the `kvm` group).

**The clone.** When the session opens, malachi clones the project (the
repository holding the working directory, or the directory itself) into
the temp directory. On macOS the clone is APFS copy-on-write, so it takes
no space until something changes; on Linux it is copy-on-write on btrfs
and XFS, and a full copy elsewhere. Hidden paths are left out. The VM sees the clone
at the project's own path, and the file tools read and write the clone,
so the model sees only the project's paths. The VM also sees the roots you
granted in settings or with `/allow-read` and `/allow-write`, and nothing
else of your computer: none of the built-in toolchain and cache
directories, no home directory but its own. Commands run as your user id.

**Syncing.** When a run starts, what you changed in the project reaches the
clone. When a run settles, or a background job ends, what changed in the
clone reaches the project, except:

- a file you changed too (a conflict, never overwritten);
- a path that runs things outside the VM without anyone choosing to run it,
  or by habit: `.envrc`, editor settings (`.vscode/`, `.zed/`,
  `.idea/`), coding agents' settings, instructions and skills
  (`.claude/`, `.gemini/`, `.cursor/`, `.opencode/`, `.agents/`,
  `.mcp.json`, `AGENTS.md`, `SKILL.md` and their like, in any folder), CI and hook managers,
  `Makefile` and its kin, cargo's and mise's configuration, `package.json`
  when its scripts, `packageManager` or `gypfile` change, and links out of
  the project, in any case (`.ENVRC` too). `"vmHeldPaths"` adds to the list;
- everything, with review on (`"vmReview": true`, or `/review on` for a
  session).

Those are held: malachi lists them, `/changes` shows them again with what
each would do to the project (a diff from your copy to the VM's, made by
malachi rather than git, so nothing the VM wrote runs) and the held
commits' log, `/apply` brings them into the project and `/discard` puts the
project's version back in the VM (all three take paths, quoted when they
hold spaces, or nothing for all). Over RPC: the `workspace_synced` event,
and `get_workspace`, `get_held_diff`, `apply_changes` and `discard_changes`
(`{"paths": [...]}`, or none for all) and `set_review`
(`{"enabled": true}`). A session that ends with changes held keeps its
clone and says where.

What git ignores is not synced: build output made in the VM stays there.

**Commits.** The clone has its own `.git`, where the session commits as it
likes. When a run settles, its commits come back to the project by
fast-forward: your branch moves to the VM's commit and the index follows,
so they arrive committed. That takes the project on the same branch, with
no commits of yours the VM lacks and nothing staged, and commits that touch
no held path. Otherwise the commits wait, kept in your repository as
`refs/malachi/vm/<branch>`, and are listed with the held files: `/apply`
(with no paths) brings them in where a fast-forward can, `/discard` puts
your branch back in the VM, and diverged commits are yours to merge from
the ref. Your own commits reach the VM when a run starts, so it sees what
you committed as committed. git never runs in the clone on your computer:
the VM writes its configuration and hooks, and they would run outside it.
malachi copies commits with git in your repository, reading the clone's
objects as data, and reads and writes the clone's refs as files. Nothing
from the clone's `.git` but commits reaches your repository.

**Images.** `"vmImage"` names the image (default
`buildpack-deps:bookworm-scm`: bash, git and curl, no compilers); pick one
with the toolchains the project needs, or add them with `"vmSetup"`:
commands run as root, with the network, on the image, once. The result is
kept in `~/.malachi/vm`, so it is made again only when the image or the
commands change. `"vmProjects"` sets these for one project, by its path:

```json
{ "sandbox": {
  "vm": true,
  "vmSetup": ["apt-get update && apt-get install -y --no-install-recommends build-essential"],
  "vmProjects": {
    "~/src/api": { "image": "golang:1.27", "setup": ["go install golang.org/x/tools/gopls@latest"] },
    "~/src/web": { "image": "node:24", "volumes": ["packages/app/node_modules"] }
  }
} }
```

The flags `-vm-image` and `-vm-setup` (repeatable) do the same for one
run, sessions and `-exec` alike: the image replaces the one settings name,
and the setup runs after theirs. They are for a program that runs malachi
on many repositories, and keeps what each needs in its own store rather
than in the repositories, where the work it checks could change it.

The VM starts with the first command, which pulls the image (for Linux on
arm64 on macOS, for the computer's own architecture on Linux) or makes it
the first time, and stops when the session ends. malachi pulls images from
the registry itself and keeps each in `~/.malachi/vm/images` as a sparse
ext4 disk, written by a VM of its own, so the image keeps its owners,
modes and names as it has them (macOS's file system takes two names that
differ only in case, as images have, for one); a VM starts in a fraction
of a second.
Its mounts are fixed when it starts, so granting a root or plan mode
starts a new one; the old one stops once its jobs have.

**Build folders and caches.** The project's `node_modules` (with a
`package.json`), `.venv` (with a `pyproject.toml`, `requirements.txt`,
`setup.py` or `uv.lock`) and `target` (with a `Cargo.toml`), when git
ignores them, and the folders `"vmVolumes"` lists, are disks of the VM's
own: the VM does not see your copies, built for your computer, and what it builds
there never reaches the project. On Linux, where copying the project is
not free as it is on macOS, the clone is made without the ones git ignores. So is the VM's home, where tools keep
their caches (Go's modules and build cache, npm's, pip's). They are kept
for the project and image, so the next session starts warm; a new image or
setup starts afresh. A volume attaches to one VM at a time: a second
session on the same project, or a VM that replaces one still running a
job, gets empty folders that go with it, and says so. In plan mode the
build folders are read-only and the home is the VM's own, gone with it, so
nothing a plan-mode command writes outlives the session. `malachi -vm-reset`
removes the project's volumes. They are sparse disk images in
`~/.malachi/vm/volumes`, or under `MALACHI_VM_STORE` when it is set (with
the images; on APFS, btrfs and XFS copies of them share their blocks).

`-vm-volume-key slot-3` keeps the volumes under that name instead of the
project's path, for sessions and `-exec` alike: an orchestrator's slot,
say, so work in different directories (one worktree after another)
shares warm volumes, and work in parallel, under different keys, does not
share any. The key is letters, digits, dots, dashes and underscores, up to
64; pick one per repository and slot, since one key's volumes go to
whatever project uses it. `-vm-reset -vm-volume-key slot-3` removes a
key's volumes. `-vm-volume-seed base` starts a volume that does
not exist yet as a copy of the same volume of key `base`, if that one
exists and no VM is using it (otherwise it starts empty, and says so); on
APFS, btrfs and XFS the copy shares its blocks until either is written.

**Network.** The VM has no network of its own: not the internet, not your
computer, not your local network. Its one way out is a proxy in malachi,
which commands find through `HTTP_PROXY` and `HTTPS_PROXY` (the VM's
agent carries each connection to malachi over vsock). The proxy follows `/network` at once: turned off, it also ends
connections under way. With the network on it lets through HTTP and HTTPS
(ports 80 and 443) to the hosts in `sandbox.fetchHosts` (any public host
when empty), at public addresses only, checked after DNS; no DNS, ssh or
other connection gets out. Presets name what toolchains need: `@go`,
`@npm`, `@pypi`, `@crates`, `@github`. Refused connections are shown in the
TUI, and every connection is reported over RPC (the `network` event).

**Credentials.** The proxy can add a credential to requests for you, so
commands in the VM use it without ever holding it:

```json
{ "sandbox": { "credentials": [
  { "host": "api.github.com", "header": "Authorization", "value": "Bearer ${GITHUB_TOKEN}",
    "methods": ["GET", "HEAD"], "paths": ["/repos/you/project/"] }
] } }
```

`value` takes variables from malachi's environment (its `.env`, say), which
are then withheld from every command. A credential is added only to HTTPS
requests to its host whose method is in `methods` (GET and HEAD unless you
list more: a token that may POST is one the model may use to publish) and
whose path is one of `paths` or below it (any, unless listed;
`/repos/you/app` takes `/repos/you/app/pulls` but not
`/repos/you/app-secrets`, and a path that climbs out with `..`, or hides
it in an escape, gets nothing); others go
out without it. `host` names one host, or `*.example.com`, never a preset. To add it, the proxy reads those hosts' requests: it presents a
certificate of an authority malachi makes for the session, which the VM
trusts (`SSL_CERT_FILE` and its kin name the bundle). Other hosts' HTTPS
passes through unread.

Some tools will not start without a token in their environment. `env`
gives every command in the VM that variable, set to a stand-in worth
nothing anywhere (`malachi-proxy-adds-the-credential`, over any value of
yours passed to commands): the tool sends it, and the proxy sets the
header in its place. `basic` names a user, and the header becomes HTTP
Basic authentication of that user with `value` as the password, as git
over HTTPS sends it (`header` is `Authorization` unless named). For `gh`,
and for git that may fetch the project but not push it:

```json
{ "sandbox": { "credentials": [
  { "host": "api.github.com", "header": "Authorization", "value": "Bearer ${GITHUB_TOKEN}",
    "env": "GH_TOKEN", "paths": ["/repos/you/project"] },
  { "host": "github.com", "basic": "x-access-token", "value": "${GITHUB_TOKEN}",
    "methods": ["GET", "POST"], "paths": ["/you/project.git/info/refs", "/you/project.git/git-upload-pack"] }
] } }
```

git fetches with a POST to `git-upload-pack` and pushes with one to
`git-receive-pack`, so listing the paths is what keeps a push out.

The git tool runs in the VM too: the clone's repository is the VM's to
configure, and its configuration can name programs git runs. MCP servers
and scripts' other tool calls run on your computer under the sandbox as
before, on the clone. VM mode refuses a linked git worktree or a
submodule, whose `.git` leads to a repository outside the project. `malachi -exec
-sandbox vm` runs one command this way, without a model (see
[Running a command under the sandbox](#running-a-command-under-the-sandbox)). See `docs/plans/microvm.md` for what is still to come.

**In place.** `-sandbox vm-in-place`, or `"vmInPlace": true` beside
`"vm": true`, has the VM work on the project itself: there is no clone, so
nothing is synced, held or settled with `/apply`, and a linked worktree is
welcome. It is for a project that is already a throwaway copy, such as a
worktree an orchestrator owns, commits in and checks itself. Commands still
run in the VM, behind its proxy, with its image, setup and volumes. The
repository's git directories (a worktree's, and the repository it belongs
to) are read-only in the VM, so it cannot write the hooks and configuration
git runs on your computer: git there can show status, logs and diffs, but
not commit. The file tools are held to the same, and a git directory
outside the project is no writable root for MCP servers; one inside the
project stays writable to them on Linux, where Landlock cannot carve it
out of the project, and the watch on what git runs reports it. Two things
it cannot cover:

- A linked worktree's `.git` is a file inside the project, which the VM can
  replace with a directory of its own. Run git on the host there with
  `--git-dir` naming the real git directory, or check the file first.
- Nothing is held, so files that run outside the sandbox (`.envrc`, editor
  tasks, the `Makefile`) reach the project at once. They are reported, as
  without VM mode (`project_files_changed`; `-exec` prints the warning),
  but a link out of the project is not looked for. Check the diff before
  you merge it.

`malachi -exec -sandbox vm-in-place` runs one command in place.

**What VM mode guarantees, and what it does not.** It is the strongest
sandbox malachi has, for a session you do not trust: a project you have
not read, a model with the network, a long run you will not watch. Against
the operating system's sandbox (Seatbelt, Landlock):

- **The boundary.** Under Seatbelt or Landlock, a command runs on your
  computer's kernel, held back by rules; one rule missing in a long
  profile is a way out. In the VM it runs on a kernel of its own, and a way
  out must break the hypervisor, whose surface is a few virtual devices.
  libkrun serves those devices (the file server for the clone, the disks,
  vsock) from a process of malachi's that is confined itself, with
  Seatbelt on macOS and Landlock and a socket filter on Linux, to what the
  VM has: the clone, the folders you granted, its image and volumes, its
  sockets. A guest that broke a device would get no more folders of your
  computer than the VM was given, and no network. Two finer rules rest on
  the VM alone: a hidden folder inside a granted one, and, on Linux, a
  read-only folder inside a writable one (`.git`, in place), which Landlock
  cannot take back.
- **What it sees.** The operating system's sandbox hides a list of the
  places secrets are known to be. The VM sees nothing of your computer but
  the clone and the folders you grant.
- **The network.** The VM has none. Its way out is the proxy: the hosts
  you allow, at public addresses, each connection reported. With the
  network on, a command under Seatbelt or Landlock reaches anything, your
  local network included.
- **What outlives the session.** Under the operating system's sandbox, a
  command writes `.envrc` or a git hook into the project, and malachi warns
  after. In VM mode it writes them in the clone, where they are held.
- **Credentials** never enter the VM, and **processes** end with it.

What it does not cover:

- **The code it writes.** A change that is not held reaches the project,
  and what you then run on your computer (its tests, `npm install`, the
  app) runs there, unconfined. VM mode protects the session, not what it
  produced: read the changes, or run them in the VM
  (`malachi -exec -sandbox vm -- make test`).
- **What runs on your computer still:** the file tools (on the clone,
  under the session's policy), `fetch` (public addresses and the hosts you
  allow), code mode's scripts (in WebAssembly), and MCP servers (under the
  operating system's sandbox, on the clone).
- **Syncing back** reads a tree the VM wrote, which may be hostile. malachi
  reads it as such (inside the clone only, git run only in your
  repository, risky paths held), but this is young code.
- **In place** shares the project with the VM: only its git directories
  are read-only, and the files that run outside the sandbox are watched,
  not held.

For the most it gives: `-sandbox vm`, not in place; `"vmReview": true`, so
nothing reaches the project before you look; the network off, or only the
hosts a task needs; credentials scoped by method and path, or none; few
MCP servers; and the project's checks run in the VM.

Failures with nowhere else to go — panics, provider errors, and failures to
write the session file — are appended to `~/.malachi/logs/agent.jsonl`, one
JSON object per line, tagged with the session and run. At 8 MB it rotates to
`agent.jsonl.1`, so it never takes more than about 16 MB. `/session` prints the
path. Provider errors and tool errors also live in the session file itself, as
messages.

## Development

Tasks live in `Taskfile.yml` and run through the pinned tool, so no global
install is needed: `go tool task` lists them; `go tool task build`, `lint`,
and `test` are the usual loop. `go tool task bench` runs the benchmarks
(`BENCH=Markdown PKG=./tui/ COUNT=10` narrows and repeats them, for
benchstat). `go tool task wasm` rebuilds
`codemode/quickjs.wasm` from the pinned QuickJS-ng source (it needs zig).
`go tool task vmagent` rebuilds `sandbox/vmagent-linux-{amd64,arm64}`, the
VM's init and command server (`cmd/malachi-vmagent`), which malachi embeds.
`go tool task live` calls real models: OpenCode Go's embedding, decision and
Gemini models; structured answers from OpenCode Go's and OpenRouter's chat
models (`MALACHI_LIVE_ANSWER_MODELS`, comma separated, picks them); and
Bedrock when `AWS_BEARER_TOKEN_BEDROCK`, `AWS_REGION` and
`MALACHI_LIVE_BEDROCK_MODEL` are set. Keys come from the environment or
malachi's `.env`; `MALACHI_LIVE_EMBEDDING` and `MALACHI_LIVE_DECISION` pick
the OpenCode models.
`go tool task install` puts the binary in `~/.local/bin` (per-user XDG;
override with `PREFIX`, e.g. `PREFIX=/opt/homebrew` for a Homebrew prefix), and
`uninstall` removes it, leaving the directory alone if anything else is in it.
Builds are stamped with `git describe` (`bin/malachi -version`). Loop and
harness tests use the scripted provider in `ai/fake`. Golden fixtures in
`agent/testdata` and `agent/session/testdata` were generated from tau's own models.

## License

MIT; see [LICENSE](LICENSE). malachi ports parts of
[tau](https://github.com/huggingface/tau), also MIT; [NOTICE](NOTICE)
carries tau's copyright and license.
