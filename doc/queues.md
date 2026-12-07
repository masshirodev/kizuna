# Queues

A queue is a named, first-come line that processes on this machine wait in
before they do something only a few of them should do at once. Two uses
started it, both seen on one day (c203, 2026-12-04):

- **Pushes to a shared branch.** Two agents pushing `main` at the same time
  both run their pre-push gates, and one of the pushes is rejected afterwards
  because the other landed first. Its gates ran for nothing.
- **Heavy jobs.** Three type checks of about 7.5 GB each ran at once, pushed the
  machine 12 GB into swap, and took 30 minutes instead of 8.

## Commands

```sh
kizuna queue run <name> [--slots N] [--timeout D] -- <command> [args...]
kizuna queue push [--queue NAME] [--timeout D] [-c key=value]... <remote> <branch>
kizuna queue name <remote> <branch>
kizuna queue ls [<name>] [--json]
```

`queue run` takes a ticket at the back of the line, waits until it is among the
first N, runs the command, and leaves when the command exits. Its exit status is
the command's. While it waits it says where it stands, once each time that
changes:

```text
queue heavy: waiting, 1st in line (2 slot(s)); running: pid 1165009 `queue run heavy -- yarn run check` since 14:58:45; ...
queue heavy: your turn, after 1m12s
```

`--slots N` sets the queue's slot count, but only while the queue is empty;
asked of a queue in use it is reported and not applied, so the line never
disagrees with itself. A queue nobody has sized has one slot. `--timeout`
gives up after the duration, naming who holds the slots; without it the wait
lasts as long as it must.

`queue name` prints the queue `queue push` would wait in for that remote and
branch, for a program that has its own way of taking in what landed and only
needs the same line (Kantoku, which merges where `queue push` rebases):

```sh
kizuna queue run "$(kizuna queue name origin main)" -- ./my-push
```

`queue ls` lists every queue somebody is in, who runs and who waits, in order.
`kizuna peers` shows the same per agent in its STATE column (`busy, waiting
push:github.com.o.r@main (1st)`), and the MCP server has `list_queues`.

Names are lowercase letters, digits and `. _ : @ -`, up to 80 characters.

### Run it in the background

A queued command can wait a long time, as long as every push or check ahead
of it, and an agent's tool call usually has a timeout (Claude Code's Bash
stops a foreground command after at most ten minutes). A tool that kills
`kizuna queue run` mid-wait takes the caller out of the line, and the work
never runs. So an agent runs queue commands in the background, with the output
sent to a file: Claude Code wakes the agent when the command ends, which is the
moment that matters.

There is nothing to nudge when the turn arrives. The command starts the work
the moment it reaches the front, and the slot passes on when the work ends; no
slot is ever held waiting for an agent to act, which is why there is no MCP
acquire. A provider that does not wake an agent when a background command
ends (Codex and OpenCode, today) would want a `--notify` that leaves a message
in the agent's inbox on completion; it is not built until such an agent uses
the queue.

### A script can queue itself

Every command run in a slot gets `KIZUNA_QUEUES`, the comma-separated names of
the queues it holds. A `kizuna queue run` of one of those names inside it runs
at once instead of waiting: it would otherwise wait for ever on the slot its own
parent holds. So a script may wrap its heavy step in `kizuna queue run heavy --
…` unconditionally, and an agent that already queued the whole script for
`heavy` does not deadlock it.

### Suggested names

| Queue | Slots | Around |
| ----- | ----- | ------ |
| `push:<host>.<owner>.<repo>@<branch>` | 1 | what `queue push` uses by default |
| `heavy` | 2 | type checks, whole test suites, image builds |

## `queue push`: why it is more than a lock around `git push`

A lock around `git push` alone would not help. Whoever waited behind a push is
on the old head once that push lands, and its own push is rejected, after its
gates have run. So `queue push` queues the whole sequence:

1. `git fetch <remote> <branch>`;
2. if the branch moved past `HEAD`'s base, `git rebase` onto what landed;
3. `git push <remote> HEAD:<branch>`, whose pre-push gates now check the
   rebased commits.

A rebase that conflicts is aborted, nothing is pushed, the slot is freed, and
the error names the conflicted files. A working tree with uncommitted changes
is refused before it queues, since a rebase cannot start over them.

The queue is keyed on the **remote**, not the local checkout: what two pushes
compete for is the branch where it lives. Every spelling of one remote names
the same queue, so `git@github.com:o/r.git`, `https://github.com/o/r.git` and
two separate clones all wait in `push:github.com.o.r@main`. A remote given by
name is resolved with `git remote get-url --push`; one given as a URL is used
as it is. `-c key=value` is passed to the fetch and the push, for a credential
helper:

```sh
kizuna queue push -c credential.helper= -c 'credential.helper=!gh auth git-credential' \
  https://github.com/masshirodev/kumiko.git main
```

## How it holds

A queue is a directory under `~/.config/kizuna/queues/<name>/`, resolved like
the watchdog's state, so every profile's sessions see the same queues.

- **A ticket per caller**, numbered in arrival order and created under the
  queue's own short lock. Its owner holds an exclusive `flock` on it for as long
  as it waits or runs. The first N live tickets may run.
- **A dead owner needs nobody to notice.** The kernel releases a `flock` when its
  holder exits, however it exits. A ticket whose lock can be taken belongs to a
  process that is gone, and whoever looks next removes it. No lease expires and
  no pid is guessed at.
- **The slot belongs to the command, not to kizuna.** The ticket's file is
  passed to the command as an inherited descriptor, and a `flock` lives as long
  as any descriptor of it. If `kizuna` is killed while the command runs, the slot
  stays held until the command exits. `queue ls` then still shows the dead
  `kizuna`'s pid; the holder is its orphaned command.
- **Signals keep their meaning while waiting.** Ctrl-C or SIGTERM ends a wait by
  ending the process, which is how the line learns it left. Once it is the
  caller's turn, SIGTERM and SIGHUP are passed to the command, as `kizuna run`
  passes them to a session (`signals.go`).
- **A waiter never touches a holder.** It gives up only after its own
  `--timeout`.

### Not provided, on purpose

- **No MCP acquire or release.** A slot held across tool calls is held by the
  MCP server, and an agent that forgets to release it holds it until its
  session ends. A slot held by a running command is freed when the command
  exits. `list_queues` is read-only; waiting is done with `queue run` in a
  shell.
- **Machine-local only.** The queues are files on one machine. The VPS runs one
  agent at a time by its own rule.
