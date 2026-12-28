# Design

What kizuna is for, what it deliberately is not, and the decisions that shape
it. A change that contradicts a decision here changes this file in the same
commit. Each feature's own reasoning lives in its document in `doc/` (the
README's table lists them); this file holds what cuts across them.

## Goals

- Several accounts of each AI CLI on one machine, never sharing a credential
  file: each profile gets its own state directory, set through the variable
  its provider already honours (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, the XDG
  triple for OpenCode, a profile-local `HOME` for Antigravity).
- One place to see every account: quota headroom, login state, what it is
  running, and its recent conversations, resumable from the folder they ran in.
- Agents on different profiles that can find and message each other
  (`doc/agent-messaging.md`).

## Non-goals

- **Handling credentials.** kizuna never reads, prints, or stores token
  contents; each official CLI does its own login and refresh. The one token
  kizuna uses itself is a Kumiko API token, for `kizuna kumiko`, and it is only
  ever in the environment (`doc/kumiko.md`).
- Replacing a provider's CLI or its configuration format. kizuna points a CLI
  at a directory and launches it; what is inside is the CLI's.

## Decisions

- **Pure Go, static binary.** SQLite comes from `modernc.org/sqlite`, so a
  release is built with `CGO_ENABLED=0` and runs on any Linux
  (`doc/RELEASING.md`).
- **Packaged builds never update themselves**; a build from source does
  (`doc/updates.md`).
- **CI runs on GitHub Actions**, not the workstation runner the private
  repositories use: the repository is public, so the minutes are free.
- **`main` is protected**; every change is a pull request. The ruleset requires
  no approval and no status check (AGENTS.md, "Conventions").
- **Git hooks live in `.githooks/`**, armed by `scripts/hooks.sh`, not husky:
  there is no `package.json` to hang husky on. Until hajime adopted the
  repository (2026-10-28), `core.hooksPath` named a `.husky/` that `main` did
  not have, so no hook ran.
- **Coverage is held at a floor that only rises** (77% of statements when it
  was set; `doc/TESTING.md`).
- **`kizuna peers` places an agent where it works, not where it was
  launched.** For Claude the session's newest transcript `cwd` decides. When
  that is in no repository, the checkout its recent tool calls touched most
  decides, and the row says it was inferred. The launch folder is kept as
  `launch_folder` for restore and hijack (`doc/agent-messaging.md`, "Where an
  agent works").
- **What an agent is doing is read off its transcript, not its screen.**
  `kizuna peers --json` carries `last_tool` and `last_message` from the same
  tail read that places the agent, because a Claude pane's last lines are its
  prompt box for every agent alike (`doc/agent-messaging.md`, "What an agent
  is doing").
- **A drained message's modification time is when it was handed over**,
  and `kizuna peers --json` reports the newest as `delivered` (who, sent,
  drained at). The time lives on the file rather than in a log beside it, so
  the drain stays one rename and a stamp, read/ stays the only record, and an
  instance's history goes with its directory (`doc/agent-messaging.md`,
  "`kizuna inbox`").
- **A fresh OpenCode instance gets the profile's credentials through
  opencode's own `auth export | auth import`**, piped from one process to
  the other so kizuna never holds a secret, and the seed receipt records
  each copied row's stamps so the merge carries back only what the instance
  changed or logged out of (`doc/opencode-credentials.md`). Every launch
  path that takes an instance, the TUI's included, runs the same
  `prepareOpenCodeInstance`; the TUI runs it after handing over the terminal.
  The instance's `auth.json` is set aside while the import creates its store,
  so opencode's one-time fold of `auth.json` into credential rows finds
  nothing there: the profile's store folded it in long ago, and a second fold
  made a new duplicate row on every launch (`doc/opencode-credentials.md`,
  "Duplicate logins from auth.json (c199)").
- **Resuming a handed-off conversation resumes where its work went.** The
  pickers follow the lineage to the conversation the handoff became, under the
  account it went to, resolving it on the spot if the board has not; `O`
  opens the source itself. An unresolvable handoff is reported, never
  silently replaced by the source (`doc/sessions.md`, "Resuming a handed-off
  conversation").
- **`kizuna usage` reports a stale reading as stale, never as its old
  figure.** Every provider refreshes its quota cache only while a session
  runs on the profile, and kizuna never calls a usage endpoint with the
  profile's token, so an idle profile's reading can be weeks old. A window
  whose reset has passed since the reading, or that has no reset time and was
  read longer ago than the window lasts, is stale: `remaining` is `null` and
  the profile's `stale` is true. The TUI shows such a window as unavailable,
  as it already did for a passed reset. `--json` is a contract other tools
  (Kantoku's per-profile quota reserve) read, with its own exit codes, and any
  command given `--json` keeps stdout for the JSON alone: stray-instance notes
  go to stderr (`doc/usage.md`).
- **Queues are flocks on ticket files, and a slot belongs to the command that
  holds it** (`doc/queues.md`, c203). The kernel releases a flock when its
  holder dies, so a dead waiter or holder needs no lease and no pid check; the
  ticket's descriptor is inherited by the queued command, so killing `kizuna`
  never frees a slot the command still uses. There is deliberately no MCP
  acquire: a slot held across tool calls outlives the agent's attention. And
  `queue push` queues fetch, rebase and push together, keyed on the remote,
  because a lock around `git push` alone still wastes the waiter's gates on a
  push that is rejected. A queued command is told which queues it holds
  (`KIZUNA_QUEUES`), and a nested run of one of them runs at once, so a script
  can queue itself without deadlocking a caller that already queued it.
- **A preset is a named launch variant, offered by a provider or a profile,
  and it never writes the profile's defaults** (`doc/presets.md`, c204). A
  quick question on a cheaper model is a one-launch choice, so it lives on the
  board (← → on the row, Enter) and is dropped after the launch or when the
  cursor leaves. Presets are per provider because a model name means the same
  on every account of a provider, and per profile because one account can
  differ (a plan without a model): a profile's preset replaces the provider's
  of the same name in place, or hides it. A preset is not the `p` prompt's
  shared pins: those cross providers, so cycling them would offer a Codex flag
  on a Claude row. A preset cannot store one of kizuna's own variables, as a
  default cannot. Editing them in the TUI waits on its design brief
  (`doc/briefs/PRESETS-EDITOR.md`); until then the CLI edits them.
- **Whose a Kumiko ask is gets recorded as it is posted, by the messaging
  hook**, and never worked out from the ask or left to a naming rule: a rule each
  agent must remember fails silently in the one that forgets. The notice an
  answer produces says where the answer is and never what it is, because any
  process of the user's can write to an inbox (`doc/kumiko.md`, c200).
- **`kizuna kumiko --watch` is the one long-running kizuna.** The watchdog stays a
  timer: two minutes late is fine for a deadline, and not for an answer somebody
  just gave. It ends when its own binary is replaced, so an update reaches it.
- **What agents are doing leaves the machine only when asked (`--share`), and
  never says what a step acts on** (`doc/kumiko.md`, "What your agents are
  doing"; Kumiko's c5308). kizuna is public and its user's sessions are private,
  so it is off by default and `--print` shows the exact picture first. A step is
  sent as a kind and the agent's own description: a command, a path or an address
  can hold a secret, and `peers`' one-line summary falls back to all three, so it
  is not reused here. The picture is whole each time, so nothing has to remember
  what the other side knows.
- **What was said is a second thing to ask for (`--conversations`), and only a prompt
  marked as the user's is sent as the user's** (`doc/kumiko.md`, "What you and they
  write"; Kumiko's c5309). A message from another agent reaches a transcript in the
  user's place, so a guess from its shape would one day put an agent's words in the
  user's mouth: anything not marked is left out instead. Kumiko holds the place it
  has read to and takes only the batch that starts there, so kizuna keeps no state of
  its own that could disagree.
- **Who the user is never leaves with what is shared** (`doc/kumiko.md`, "Who you
  are"; Kumiko's c211). The home folder becomes `~` and the login name `[user]` in
  every string of every body sent to Kumiko and of what `--print` writes, rewritten
  once at the one place all of them pass (`kumikoClient.call`, and `printLive`'s
  output) on the JSON itself, keys included. Field by field would have been less
  code today and a leak the day somebody adds a field.
- **One service per Kumiko, each for the agents in its own folders** (`doc/kumiko.md`,
  "One computer, several Kumikos"; Kumiko's c212). `--as <name>` is a service of its
  own with its own unit, Kumiko, token and `--folder`s; without it nothing changes,
  unit and files alike. An agent's folder is where it works now (`Folder`, else
  `LaunchFolder`), compared by whole folders. A service keeps its own place in its
  Kumiko's answers, its own record of what it told, and its own computer id, since a
  Kumiko keeps one picture per id. The asks stay in the one file the hook writes, each
  marked with the Kumiko it was posted to (read off the MCP server's address in Claude
  Code's own config), and a service is only ever handed its own: one Kumiko is never
  asked about another's ask. An unmarked ask is the unnamed service's. A file per
  Kumiko written by the hook would have needed the hook to know the services, and a
  shared cursor would have let one service move another's place.
