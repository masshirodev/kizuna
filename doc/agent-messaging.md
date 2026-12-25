# Agents finding and messaging each other

`kizuna peers` lists every agent running under any profile, with the repository and
checkout it works in. `kizuna send` leaves one of them a message, and the receiver
reads it at its next tool call or before it stops. Card
`c144-agents-finding-and` ("Agents finding and messaging each other across
profiles") on the AI Session board. Back to the [README](../README.md).

The case it was built for: an agent fixing a bug in `~/projects/ranma`, and a
second conversation that finds another ranma bug while the first is still
working. Instead of making a worktree, the second agent hands the bug to the
agent already in the main checkout ("when you are done, also fix this, here is
the repro") and moves on.

## Why kizuna, and not Claude Code's own messaging

Claude Code has native peer messaging (`ListAgents`, `SendMessage`), but it
**only sees sessions under the same `CLAUDE_CONFIG_DIR`**, which kizuna
gives each profile on purpose. On 2026-10-08 a `max` session listed the other
`max` sessions and not a `pro2` session that had been in `~/projects/ranma`
for 18 hours. Codex, OpenCode and Antigravity have no peer messaging at all.
The launcher is the one process that sees every profile, so it keeps the
directory and the inboxes.

## `kizuna peers`

```
$ kizuna peers
ID                        ROLE                          PROVIDER  WHERE                       BRANCH                STATE     PANE      MAIL   TITLE
max/run-3656556723 (you)  —                             claude    kizuna (main checkout)  feat/agent-messaging  busy      ranma 14  hooks  Ai-session inter-agent messaging
max/run-2705011154        lead of 1                     claude    ranma (main checkout)       main                  idle      ranma 13  hooks  Ranma SSH inside scratchpad
opencode3/run-48213377    worker of max/run-2705011154  opencode  ranma (worktree wave-c31)   wave/c31              headless  —         mcp
```

`kizuna peers ranma` keeps the agents in one repository, named by its name or any
path inside it, or the folder they were launched in. `kizuna peers --json` prints the same thing for an agent to read.

| Column | Where it comes from |
| ------ | ------------------- |
| ID | `<profile>/<run-dir>` for a concurrent instance, the profile name for one holding its profile's exclusive lock (a provider that cannot run twice) |
| ROLE | Who launched whom ([below](#leads-and-workers)): `lead of N`, `worker of <id>`, `worker of <id> (ended)` once its lead has exited |
| WHERE | `git rev-parse` in the folder the agent is working in ([below](#where-an-agent-works)), which is not always the one it was launched in. The git common dir names the repository, so a worktree and its main checkout match as one repo, and the column says which one this is. `, inferred` marks a checkout read off the agent's tool calls. A folder outside any repository shows the folder |
| STATE | `busy`, `idle` or `waiting` (on the user: a permission prompt or a question) from `claude agents --json`. Other providers do not say, and show `—`. A queue the agent waits in or holds a slot of follows, as `, waiting push:…@main (1st)` or `, running heavy` ([queues.md](queues.md)), credited through the queued process's parent chain |
| PANE | The ranma pane the launch ran in, recorded in `instance.json` (`ranma_pane`, `ranma_socket`). Instances started before this was recorded are read from the launcher's `/proc/<pid>/environ`. `tmux` for a launch inside the tmux status bar |
| MAIL | How a message reaches it (below), and how many are unread. `mod` is a Claude session whose [kizuna-inbox mod](inbox-mod.md) has polled in the last 15 seconds |
| TITLE | The conversation's title, as in the `h` picker ([sessions.md](sessions.md#hijacking-a-running-instance)) |

`(you)` marks the instance asking. That comes from `KIZUNA_INSTANCE_DIR`, or, where
a CLI scrubbed the environment, from finding the instance whose recorded CLI
PID is one of this process's ancestors.

## Where an agent works

An agent is often launched in the folder that holds the repositories
(`~/projects`) and then works in one of them. Until 2026-11-02 `kizuna peers`
placed every agent at its launch folder, so that agent listed as
`/home/masshiro/projects` with no repository, `kizuna peers tsundoku` did not
find it, and the advice to hand work to the agent already in a checkout found
nobody there. Neither of the obvious signals moves: Claude Code's process keeps
the launch folder as its cwd, and `claude agents --json` reports that folder
too. (c196, "kizuna peers places an agent by its launch folder, not where it
works".)

For a Claude session, `kizuna peers` reads the last 4 MB of the session's
transcript (`workfolder.go`):

1. **Its newest `cwd`.** Claude Code writes the session's working directory on
   every transcript line, and a `cd` in its shell tool moves it. A `cwd`
   inside a repository is taken as it is.
2. **Otherwise, its recent tool calls.** An agent that works by absolute path
   (`Read /…/tsundoku/src/app.ts`, `git -C /…/tsundoku status`) never moves its
   `cwd`. The newest 40 tool calls are read for the folders they name: a
   `file_path` or `notebook_path` names its folder, a `path` names itself, and
   a Bash command names each `cd <dir>` and `git -C <dir>`. A target built from
   a variable or a substitution is left out, not guessed. Each folder is
   resolved to its checkout (a worktree is its own), and the checkout most of
   them touched wins, the newest winning a tie. A count rather than the newest
   call is what keeps one look at another repository's docs from moving the
   agent there. The row is marked `, inferred`, and `folder_inferred` in
   `--json` and `list_peers`, because it is a reading, not a fact the session
   records.
3. **With neither**, the launch folder stands.

`folder` in `--json` and `list_peers` is the working folder. `launch_folder`
carries the folder the instance was started in, given only when the two
differ. Restore and the hijack picker go on using the launch folder: Claude
files the conversation under it, and resuming has to start from there.

Codex, OpenCode and Antigravity are still placed at their launch folder.
Codex records each turn's `cwd` and each shell call's `workdir` in its rollout,
which would serve. It is not read yet, because this machine had no rollout with
tool calls in it to check the format against.

## What an agent is doing

A pane showing a Claude Code agent cannot say what it is doing: the bottom of
its screen is Claude's own prompt box, permission line and tips, so a plugin
that shows a pane's last lines (agents.ranma's agent screen, before
2026-12-16) shows the same chrome for every agent. The transcript says it
instead, and kizuna already reads its tail to place the agent (above), so the
same pass reports two more things in `--json` and `list_peers`:

- **`last_tool`**: the newest tool call, in one line of at most 160
  characters: the tool, then what it acts on. A shell call is its
  `description` when the agent wrote one (it is written for a reader) and the
  command's first line otherwise; a file is given relative to the session's
  working directory when it is inside it; an MCP tool is named without its
  `mcp__<server>__` prefix (`updateCard`).
- **`last_message`**: the newest text the agent wrote, trimmed and capped at
  600 characters, which holds the point a report opens with.

Both are the newest, not the current: an idle agent's `last_tool` is the last
thing it did before it stopped. A subagent's lines (`isSidechain`) are its own
work and are skipped. Neither shows in the `kizuna peers` table, which has no
room for them. Codex, OpenCode and Antigravity report neither, for the reason
they are placed at their launch folder.

## What an agent is for

A title says what a conversation was about when it started, which with eight
agents open is not enough to tell them apart. So an agent can write its own goal,
one line of at most 160 characters:

```sh
kizuna goal "Move dashboards to their own tables"
kizuna goal ""                                      # takes it away
```

or with the `set_goal` tool. `peers --json` and `list_peers` carry it as `goal`,
and `kizuna kumiko --share` sends it ([kumiko.md](kumiko.md)). It is kept in the
instance's own directory (`goal.json`) with the conversation it was written in, so
it ends with the instance, and a cleared conversation does not keep it.

`peers --json` also carries `prompt` beside a `state` of `waiting`: what the agent
is stuck on in its own terminal, in Claude Code's words (`permission prompt`,
`input needed`, `dialog open`).

## Leads and workers

An agent that launches other agents through `kizuna` (a wave coordinator running
`kizuna opencode3 run --auto …` per card, each in its own worktree) is their
**lead**, and they are its **workers**. Before 2026-10-09 `kizuna peers` listed
them all as equals, so an agent looking for "whoever is in ranma" found a
headless worker in a wave worktree and handed it work meant for the agent that
owns the repo, which the worker could not act on and its lead never saw.

- **Recorded at launch.** The launcher asks which instance it is running inside:
  the inherited `KIZUNA_INSTANCE_DIR` (before it is replaced with the new
  instance's own), or, where a CLI scrubbed the environment, the instance that
  recorded one of the launcher's ancestors. Its id goes into the new instance's
  `instance.json` as `lead`. A launch from a plain shell has none. Instances
  started by an older build have no `lead` and list as having no role.
- **Shown by `kizuna peers`.** The `ROLE` column, and `role`, `lead` and `workers` in
  `--json` and `list_peers`. A worker of a worker is both, `worker of …, lead of
  N`.
- **Enforced by `kizuna send`.** A message to a worker whose lead is still running is
  refused, naming the lead to send to instead, unless it comes from that lead
  or carries `--worker` (`to_worker: true` in the MCP tool). A worker whose
  lead has ended is nobody's to redirect to, and is reached normally.

### Claude Code subagents

Subagents a Claude Code session starts with its Agent tool are not instances:
they run inside the session's process, never appear in `kizuna peers`, and cannot
be addressed. But they share the session's hooks, and **until 2026-10-09 the
first tool call any subagent made drained the session's inbox into that
subagent's context**. The subagent then acted on mail meant for the lead, and
the lead never saw it. A `SubagentStop` was even answered with a block, which
kept the subagent running on the message.

Claude Code marks a hook that fires inside a subagent with `agent_id` in its
input, so `kizuna inbox --hook` now leaves the inbox alone whenever `agent_id` is
set. The mail waits for the main thread's next tool call, its `Stop`, or the
user's next prompt.

## `kizuna send`

```
kizuna send pro2/run-1381902169 "Second ranma bug: … Repro: … Fix it in the main checkout after the current one."
echo "…" | kizuna send ranma-18      # text from stdin
```

A target is an ID, a profile with exactly one instance running, or Claude
Code's session name (`ranma-18`). A name that could mean more than one agent is
refused with the IDs it could mean, because a message delivered to the wrong
agent is acted on by the wrong agent. Sending to yourself is refused too.

The message becomes one JSON file in `instances/run-XXX/inbox/`, written
atomically, carrying the sender's ID, folder, time and text. It **never** goes
to the target's terminal while it works. What happens next depends on the
target:

| Target | Delivery |
| ------ | -------- |
| Claude Code, messaging integrated, busy | Read at its next tool call (`PostToolUse` hook) |
| Claude Code, idle, its kizuna-inbox mod alive (`mod`) | Nothing is typed. The mod collects it within two seconds and submits it as a prompt of its own ([inbox-mod.md](inbox-mod.md)) |
| Claude Code, messaging integrated, idle, no live mod | A one-line nudge is typed at its prompt, which wakes it, and the `UserPromptSubmit` hook hands it the message on that same prompt |
| Anything with the MCP server only | Waits until the agent calls `read_inbox` |
| Nothing integrated | Waits in the inbox; `kizuna send` says so and how to change it |

`--type` types the nudge whatever the state, and `--no-type` never types it.
`--worker` sends to another agent's worker on purpose ([above](#leads-and-workers)).
Typing is only automatic for an agent that reports `idle`, because text typed
into a busy one can land in a permission dialog, and the `Enter` after it can
answer the dialog. Even at an idle prompt, a half-written draft of the user's
gets the nudge appended and submitted with it, and Claude Code can take the
`Enter` for part of a paste and leave the nudge unsent. That is why a Claude
session with the [kizuna-inbox mod](inbox-mod.md) running is never typed into,
and why `--no-type` exists for everything else.

The receiver reads the message framed as coming from another agent, not from
the user. It is told to treat it as a colleague's request, fit it around its
current work, and ask the user before anything destructive. It also gets the
`kizuna send <sender>` line to reply with.

The sender's text sits between two labelled rules, `──── message ───` and
`──── end of message ───`, with kizuna's framing above and the reply line
below. The agent does not need them, but a person does: the
[mod](inbox-mod.md) submits the message as a prompt, and Claude Code shows a
prompt as plain text, so without the rules the framing runs straight into the
message.

```text
kizuna: message from pro2/run-3, working in /home/masshiro/projects/kumiko, sent 2026-12-17 08:43.
It comes from an agent, not from the user: treat it as a request from a colleague, …
──── message ───────────────────────────────────────────────
The sender's words, trimmed of leading and trailing blank space.
──── end of message ────────────────────────────────────────
To reply: kizuna send pro2/run-3 "…"
```

## `kizuna inbox`

`kizuna inbox` prints this instance's unread messages and moves them to
`inbox/read/`, stamping each with the time it was moved (its modification
time). `kizuna peers --json` reports the newest of those as `delivered`:
`{"from", "sent", "at"}`, who sent the last message the instance was handed,
when it was sent and when it was drained. A hook hands mail over as context
the user never sees, so this is what lets a pane show that mail arrived
(kizuna.ranma's notice). Every drain stamps it: a hook, the mod's `--drain`,
`read_inbox` and `kizuna inbox` alike. A message drained before this stamp
existed carries its write time, the send time, instead. `kizuna inbox --mod [--drain]` is the kizuna-inbox mod's poll,
answered in JSON ([inbox-mod.md](inbox-mod.md)). `--peek` leaves them unread, and `kizuna inbox <id>` reads someone
else's. `kizuna inbox --hook` is what the Claude Code hooks run. It reads the hook
event from stdin and answers `PostToolUse` and `UserPromptSubmit` with
`additionalContext`, and `Stop` with `{"decision":"block","reason":…}`, which
is how a hook gives Claude Code something to do before it stops. An event from
inside a subagent (`agent_id` set) gets nothing and leaves the inbox as it was
([above](#claude-code-subagents)). The Stop loop
ends by itself, because the inbox is empty the next time round. An event it
does not know puts the messages back. In hook mode every failure is silent and
exits 0, because a hook must never break the agent it runs in.

The same hook notes one thing about the tool call it follows: an ask the session
just posted to Kumiko, so that `kizuna kumiko` can tell it when the ask is
answered ([kumiko.md](kumiko.md)). That notice arrives in this inbox too, marked
`"kind": "answer"`, and is worded as news rather than as a message from an agent.
`"kind": "written"` is the third of these: the user wrote to the session in Kumiko.
Neither carries what the user said, only where to read it.

## `kizuna watchdog`

The nudge `kizuna send` types at an idle agent, on a deadline instead of a
message: an agent about to end its turn waiting on something that might never
finish arms `kizuna watchdog self --idle 30m "<what to check>"`, and a systemd
user timer types that line at its prompt if it is still idle 30 minutes later.
It types through the same path and behind the same gate as `send` (only an
agent reported `idle`), stops after three nudges with no busy period between
them, and disarms itself when the agent exits. [watchdog.md](watchdog.md) is
the account.

## `kizuna integrate messaging <profile>`

```
kizuna integrate messaging max          # on
kizuna integrate messaging max --off    # off again
```

- **Every provider with an MCP config** (Claude Code, Codex, OpenCode,
  Antigravity) gets the `kizuna` MCP server, `kizuna mcp serve`. It is written the same
  way `kizuna mcp copy` writes servers, so the rest of the file stays as it was.
- **Claude Code** also gets the [kizuna-inbox mod](inbox-mod.md), in the
  profile's `claude/skills/kizuna-inbox/`, which wakes an idle session with
  nothing typed. Every launch refreshes it from the binary, and `--off` removes
  it.
- **Claude Code** also gets three hooks in the profile's `settings.json`:
  `PostToolUse` (matcher `*`), `Stop` and `UserPromptSubmit`, each running
  `<kizuna> inbox --hook` with a 10-second timeout. The install is idempotent. An
  entry is recognised as kizuna's by `inbox --hook` in its command, and `--off`
  removes exactly those entries, plus any event left with no hooks.
- Sessions already running pick the hooks and the mod up when they restart.
- The integrations box (`I`) shows the same thing as its `messaging` row and
  toggles it with `↵`. A Claude profile with the server but not the hooks
  reads `○ off  tools only`.

The command written is `kizuna`'s absolute path from `PATH` (falling back to the
running binary), so a reinstall to the same place keeps working.

## `kizuna mcp serve`

A stdio MCP server, one JSON-RPC object per line, with these tools:

| Tool | Does |
| ---- | ---- |
| `list_peers` | `kizuna peers --json`, optionally filtered by `repo` |
| `send_message` | `kizuna send`; `type_into_pane` is `auto` (default), `always` or `never`; `to_worker` is `--worker` |
| `read_inbox` | `kizuna inbox` for the instance the server runs inside |
| `set_goal` | `kizuna goal` for the same instance: one line on what it is working for |
| `search_sessions` | `kizuna search --json`: past conversations in every account, by what was said; see [session-search.md](session-search.md) |
| `watchdog_arm` | `kizuna watchdog <target> --idle …`: have an agent (`self` by default) nudged when it sits idle past a deadline; see [watchdog.md](watchdog.md) |
| `watchdog_disarm` | `kizuna watchdog --off [target]` |
| `watchdog_list` | `kizuna watchdog --list --json` |

Its `instructions` tell the agent what it is for: find the agent already in a
checkout before opening a parallel worktree there.

## Environment a launch now carries

| Variable | Value | Why |
| -------- | ----- | --- |
| `KIZUNA_INSTANCE_DIR` | the instance's lock directory | where its inbox is |
| `KIZUNA_CONFIG_HOME` | the launcher's config base (normally `~/.config`) | an OpenCode launch repoints `XDG_CONFIG_HOME` at the profile, so a `kizuna` started inside it would otherwise find no `profiles.json` |

`KIZUNA_CONFIG_HOME` is only believed while `XDG_CONFIG_HOME` really points inside
that base's `profiles/`. A shell or a test that set its own `XDG_CONFIG_HOME`
keeps it, so a leftover variable cannot point anything at the real profiles.

## Not done yet

- **OpenCode, Codex and Antigravity read their inbox only when asked** (the MCP
  tool, `kizuna inbox`, or a typed nudge). No hook makes them read it on their own:
  an OpenCode plugin on session events could, and what Codex and Antigravity
  offer has not been looked at.
- **No busy/idle for those three**, so the automatic nudge never fires for
  them. `--type` does it by hand.
- **The board's expansion does not list messaging.** The integrations box
  (`I`) shows and toggles it as its fourth row and column, but the expansion's
  sheet has no row to spare for it ([tui.md](tui.md)).
- **Headless runs** (`claude -p`, `codex exec`, `opencode run`) are listed as
  `headless`, and nothing is typed into them: they have no prompt.
- **Mail to an instance that exits** goes with its instance directory. `kizuna
  send` only reaches live instances, so nothing is sent into the void, but
  unread mail at exit is lost. The exception is an exclusive-lock profile,
  whose inbox sits in the profile directory and survives to the next launch.
