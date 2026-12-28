# Telling an agent its Kumiko request was answered

An agent that needs a decision posts a request (an *ask*) to
[Kumiko](https://kumiko.ink)'s Agent module and ends its turn. The user answers
on a phone, and nothing tells the session that asked. `kizuna kumiko` does: it
watches for answers and leaves a notice in the inbox of the session each ask
came from, which wakes it the way `kizuna send` does. Card `c200` ("Nudge an
agent's session when its Kumiko request is answered") on the ai-session board.
Back to [agent-messaging.md](agent-messaging.md) and the
[README](../README.md).

It is optional: nothing here runs until `--install`, and it is no use without a
Kumiko account.

## Setting it up

```sh
kizuna kumiko --install --env-file ~/.config/kumiko.env                 # KUMIKO_TOKEN, kumiko.ink
kizuna kumiko --install --env-file ~/.env \
    --url https://kumiko.example.com --token-env MY_TOKEN              # another instance, another name
kizuna kumiko --list                                                    # the asks agents here posted
journalctl --user -u kizuna-kumiko.service                              # who was told what
kizuna kumiko --uninstall
```

Two Kumikos, each for the agents in its own folders, are two services side by side:
[One computer, several Kumikos](#one-computer-several-kumikos).

The token needs to read asks and nothing else (the read half of the `agent`
scope), unless you also share what your agents are doing, below. kizuna takes it from the environment, or, as a service, from the file
`--env-file` names, and never writes it anywhere: the unit holds the variable's
name. It is sent only over https, or to this machine, and a redirect is not
followed.

The profiles whose agents should hear about answers need
`kizuna integrate messaging <profile>`: its hook is what learns whose an ask is,
and its mod is what wakes an idle session with nothing typed into it.

## Whose ask it is

**It is recorded when the ask is posted, not worked out from the ask.** The
messaging hook already runs after every tool call of a Claude session. When that
call was `postAgentRequests`, on whatever MCP server, the hook writes down the
ask's id, the conversation and the instance. An ask a subagent posted belongs to
its session.

It also writes down **which Kumiko the ask went to**, so that with
[several services](#one-computer-several-kumikos) only the one talking to that
Kumiko looks it up. The tool's name says which MCP server it went through
(`mcp__kumiko-acme__postAgentRequests`), and the hook reads that server's address
where Claude Code reads it: the folder's own servers in the profile's
`.claude.json`, then the project's `.mcp.json`, then the profile's own. An ask
through a server with no address there (a claude.ai connector, a plugin's, one run
as a command) carries no Kumiko, as does every ask an older kizuna recorded: those
are the unnamed service's alone.

The first plan was a naming rule: every agent would name its Kumiko session after
its kizuna id. On 2026-12-24 no session in the Kumiko it was built for was named that
way, and agents name them for the person reading ("kumiko/deploy-v2026.12.24"),
which is what the name is for. A rule each agent has to remember fails silently
in the one that forgets it.

The name still works for an agent whose CLI has no hooks: an ask from a Kumiko
session called exactly `opencode/run-123` goes to that instance. Any other name
is left alone, because a wrong guess interrupts somebody else's work.

The answer goes to, in this order:

1. the running agent that has **the conversation that asked**, whatever account
   or instance it was resumed under;
2. **the instance that asked**, when its conversation was cleared since;
3. nobody yet. The answer waits, is tried again every 5 minutes, and is
   delivered if the session comes back within 14 days, unless somebody has
   collected it by then.

## What the agent gets

```
kizuna: news of a request you posted in Kumiko, sent 2026-12-24 18:00.
It carries no answer: read the request in Kumiko before acting on it.
──── notice ────────────────────────────────────────────────
Answered: ar_4477e3551b53ae363da1 ("Deploy v2026.12.24?").
Read it with getAgentRequestsById, id ar_4477e3551b53ae363da1, then acknowledge it with postAgentRequestsByIdAck.
──── end of notice ─────────────────────────────────────────
```

**The notice never carries the answer.** An inbox is a folder any process of the
user's can write to, so a notice that said "the user said yes" would be a way to
say yes for them. The answer is read from Kumiko, which knows who gave it.

It is not framed as an agent's message either, and has no line to reply to.

**A cancelled ask is news too.** The user can close an ask without answering, and
its agent would otherwise wait for good. The notice says it was closed and that
this is not a No.

## What a round does

Every 15 seconds: one read of `GET /api/agent/requests` with Kumiko's own cursor,
which returns only answers nobody has collected. A round that finds none asks
nothing else of the machine. Each ask still open is also read on its own every
5 minutes, because that read leaves cancelled ones out.

The cursor and the answers are saved before anything is delivered, so a round
that dies half way tells a session twice at worst. While Kumiko cannot be
reached the wait doubles, up to 5 minutes, and the log says so once.

State is `~/.config/kizuna/kumiko.json`, changed only under a lock and written
atomically; a named service keeps its own part beside it (below). An ask is forgotten once its session is told, once the agent
acknowledges or withdraws it, or 90 days after it was posted. One posted to a Kumiko
that no service here talks to is forgotten after those 90 days by the next ask.

It is a service and not a timer like the [watchdog](watchdog.md), because 15
seconds is the difference between an answer that restarts the work and one that
restarts it some minutes later, and starting a process that often costs more than
keeping one. **It ends when its own binary is replaced**, and systemd starts the
new one: an updated kizuna would otherwise leave the old one running for weeks.

## What your agents are doing

With `--share`, the same service also shows Kumiko the agents running on this
computer, which is what its Agent page lists. **It is off unless you ask for
it**, and `--print` writes exactly what would be sent, without sending it:

```sh
kizuna kumiko --print
kizuna kumiko --install --env-file ~/.config/kumiko.env --share          # the token now needs to write to agent
kizuna kumiko --install --env-file ~/.config/kumiko.env --share --name "Work machine"
```

Run `--install` again with your usual `--url` and `--token-env`: it writes the
whole service anew.

**What is sent**, for each agent:

- its conversation's id and title, its goal if it wrote one (`kizuna goal`), the
  provider, the profile's name, when it started
- the repository's name and the branch, never a folder
- what it is doing: working, idle, stuck at a prompt in its terminal (and which
  kind), or only that it runs, for a provider that does not say
- the kizuna queues it stands in, and its turn
- its newest step, as a kind (`command`, `edit`, `read`, `web`, `agents`,
  `message`, `tool`) and, for a command or an agent it started, the description
  the agent wrote for it
- how the last thing it wrote ends: its last line, or the last sentences of a
  long one
- which agent started it, and which open asks are its own

**What is never sent: a command, a file name, an address, or any output.** Those
can hold a password. A command with no description is sent as "a command". The
last line is the agent's own prose, so an agent that writes a secret in its
report does send it.

It is one whole picture of the computer each time (`PUT
/api/agent/computers/{id}`), looked at every 15 seconds and sent when it changed,
or once a minute when it did not. So a repeat does no harm, an agent missing from
it is one whose terminal closed, and a minute of silence is how Kumiko tells a
quiet agent from a computer that is off. A look costs under a second of one core
with nine agents running.

The computer goes by a random id kept in `~/.config/kizuna/kumiko-computer.json`,
since a host name can change and two computers can share one. Copying that file to
another computer would make the two take turns ending each other's agents.

When Claude Code does not answer a look, its agents are sent as they were last
seen. Leaving them out would say they had closed.

It runs beside the answers and not inside their round, so a Kumiko too old to
know this address, or a token that may only read, still gets answers delivered.

## What you and they write

`--conversations` sends that too, and turns `--share` on with it. It is asked for
on its own, because it is your words and not only a description:

```sh
kizuna kumiko --print --conversations
kizuna kumiko --install --env-file ~/.config/kumiko.env --conversations
```

**What is sent**, for each Claude Code session, from its beginning:

- what you wrote to it, and what it wrote back, whole
- a message another agent left it through kizuna, under that agent's title
- one short line for each step in between: its kind, how many times in a row, and
  the description the agent wrote for a command. As above, never the command, the
  file or any output.

**Whose words they are is read, never guessed.** Claude Code marks each prompt with
who wrote it. Only one marked as yours is sent as yours; kizuna's own messages are
sent as another agent's; a prompt with any other mark, or none, is left out. An older
Claude Code that marks nothing therefore sends only the agent's side.

**What looks like a secret is masked** before it leaves (`maskSecrets`): the tokens of
well-known services, private keys, a password in an address, a value given to a name
such as `DB_PASSWORD`. It is a net and no promise. It can't know a password you wrote
in a sentence, so read `--print --conversations` before turning this on.

A text over 20,000 characters is cut and says so. Pictures are counted, not sent.

**Nothing is stored here.** Kumiko says how far into each transcript it is, and the
next batch starts there; it takes a batch only when it starts where the last one ended,
so none is ever stored twice. A look reads up to 64 MB, so the first one of a long
session takes a few rounds. Five days of nine busy sessions were 1.9 GB of transcripts
and 4 MB of conversation.

A Kumiko that does not know conversations is sent none.

## One computer, several Kumikos

Agents in one folder can belong to one Kumiko and agents in another to another: your
own projects to your own Kumiko, a client's to the client's. Each is a service of its
own, named with `--as`, and each takes only the agents working in its `--folder`s:

```sh
# ~/personal to kumiko.ink, with the token in LATTICE_MCP_TOKEN
kizuna kumiko --install --as personal --folder ~/personal \
    --url https://kumiko.ink --token-env LATTICE_MCP_TOKEN --env-file ~/.config/kumiko-personal.env \
    --share --conversations --name "Work computer"
# ~/projects to acme.kumiko.ink, with the token in KUMIKO_TOKEN
kizuna kumiko --install --as acme --folder ~/projects \
    --url https://acme.kumiko.ink --env-file ~/.config/kumiko.env \
    --share --conversations --name "Work computer"

kizuna kumiko --print --folder ~/personal --conversations   # what the first would send
kizuna kumiko --list --as acme                            # the asks posted to acme
journalctl --user -u kizuna-kumiko-acme.service
kizuna kumiko --uninstall --as acme
```

An agent anywhere else, in `~` or in `/tmp`, is shared with neither.

**`--folder`** takes a folder and everything below it, by whole folders (`~/personalx`
is not inside `~/personal`), and can be given again. A folder reached through a link is
the same folder. It works with `--print`, `--check`, `--watch` and `--install`; without
it a service takes every agent, as before. An agent outside a service's folders is not
in its picture, its conversation is not sent, it is not told what you write to it, and
an answer to its ask is left for the service whose folders it is in. Inside a picture,
an agent outside it is not named either: not as a lead, and not by its title as the
author of a message (its kizuna id stands there instead).

**An agent's folder is where it works now**, the folder `kizuna peers` shows, which is
what its repository and branch describe; where it was launched stands in when that is
not known. So an agent launched in `~/personal` that moves its work to `~/projects`
moves to the other service with it, and one whose folder is not known at all is in no
folder.

Give the services folders that do not overlap: an agent in two would be shown in both,
and told twice.

**`--as <name>`** (lower-case letters, digits and dashes) makes
`kizuna-kumiko-<name>.service`, with its own `--url`, `--token-env`, `--env-file`,
`--folder`s and `--name`. `--uninstall`, `--list`, `--check` and `--print` take it too,
and `--list --as <name>` reads the service's address from its unit. **Without `--as`
everything is as it was**: the unit is `kizuna-kumiko.service`, and its files are the
ones below.

**No service reads or moves another's state:**

| What                                  | Unnamed                 | `--as <name>`                  |
| ------------------------------------- | ----------------------- | ------------------------------ |
| its place in its Kumiko's answers, and the messages it told about | `kumiko.json`           | `kumiko-<name>.json`           |
| the asks agents posted                | `kumiko.json`, every Kumiko's | the same file          |
| the id its Kumiko knows the computer by | `kumiko-computer.json` | `kumiko-computer-<name>.json` |
| the lock a round holds                | `.kumiko-round.lock`    | `.kumiko-<name>-round.lock`    |

The asks stay in one file because the hook, which runs in every agent, knows nothing of
services; each one says which Kumiko it went to, and a service is handed only the asks
posted to its own (`kumikoRoute.claims`), so it never asks one Kumiko about another's.
Before services, an ask posted to a second Kumiko was looked up on the first, which
answered that there was no such ask, and it was forgotten.

**Each named service has its own computer id**, because a Kumiko keeps one picture per
computer: two services sending to the same Kumiko under one id would take turns
replacing each other's agents. The id outlives `--uninstall`, so a service installed
again under the same name is the same computer there. Two services on the same Kumiko
therefore show as two computers; `--name` tells them apart.

## Who you are

**Your home folder and your login name never leave the machine**, whatever field
they are in (Kumiko's c211). Agents write absolute paths in their prose, and a home
folder is usually named after its owner, so before anything is sent to Kumiko, and
before `--print` writes it, every string in it is rewritten:

| What                                                         | Becomes  |
| ------------------------------------------------------------ | -------- |
| the home folder, as a whole folder (`$HOME/...`)             | `~/...`  |
| the same folder reached through a link                       | `~/...`  |
| the home as Claude Code names a project folder after it, every character that is not a letter or a digit turned into a dash (`-home-first-last-personal`) | `~-personal` |
| the home folder inside a link, where each slash is `%2F`      | `~%2F...` |
| the login name standing alone as a word, any case            | `[user]` |
| each part of a login such as `first.last`, of 3 letters or more, as a word | `[user]` |

A word ends at anything that is not a letter or a digit, an underscore included, so
`first_notes` loses its name too, and `firstly` keeps it. `/home/ana` is not inside
`/home/anabel`. A login that names nobody (`root`, `user`, `runner` and a few more)
is left in the prose, where rewriting it would only spoil the words, and so is a part
of two letters, which is in too many words to take out of all of them.

**It is done once, on what is about to leave, not field by field** (`outgoingJSON`
in `kumikoredact.go`). Every request body passes through `kumikoClient.call`, and the
rewrite runs there on the JSON, keys included; `--print` runs the same on what it
writes. So a field somebody adds later is rewritten without anybody remembering to.
Kumiko knows a session by its key as it was sent, so the messages and the place in a
conversation it answers with are read back through the same rewrite.

It is no more than that: another person's name, or a Windows folder under another
name (`/mnt/c/Users/...`), is not known to it.

## What you write to them

With `--share` on, what you write to a session in Kumiko reaches it. Every look also
reads `GET /api/agent/computers/<id>/messages`, which names the messages nobody has
read, and the session each is for gets a notice:

```
kizuna: your user wrote to you in Kumiko, sent 2026-12-24 18:00.
Their words are in Kumiko and not here: read them there, and take them as you take what they type to you.
──── notice ────────────────────────────────────────────────
Written: am_0123456789abcdef0123.
Read it with postAgentMessagesByIdRead, id am_0123456789abcdef0123.
──── end of notice ─────────────────────────────────────────
```

**The words never pass through this machine's files**, for the reason an answer does
not: an agent does what its user says, and any process of yours can write to an inbox.
Kumiko takes a message only from you, signed in, and never from a token, so an agent
can't write one to another agent as you. Kumiko's list does not have the words either.

A working session reads the notice at its next step, and an idle one is woken, both as
with an answer. A session stuck at a prompt in its terminal gets the notice and no
typing: a keystroke there could answer the prompt. Kumiko does not offer to write to it
until it is out.

Reading a message is what marks it delivered, so a notice is no promise. An idle session
that has not read one 10 minutes after it was told is told again, three times at most.
A message for a session that is not running waits in Kumiko.

**What kizuna types is never sent as yours.** To Claude Code a nudge typed at an idle
agent's prompt is typed by you, so `--conversations` leaves out the lines kizuna types.

## Not done

- **Only Claude Code's conversations.** Codex, OpenCode and Antigravity keep theirs in
  other shapes, which kizuna does not read yet.
- **An agent waiting on something it started itself** (a shell in the
  background, outside a kizuna queue) reads as idle: Claude Code says so, and
  nothing in its transcript is dependable enough to say otherwise.

- **An agent that does not say it is idle is not woken** (Codex, OpenCode,
  Antigravity). The notice waits in its inbox until it looks.
- **An ask posted without the MCP tool** (`curl`, a script) is recorded by nobody,
  and is only delivered by the naming rule above.
- **An ask through a server whose address kizuna can't read** (a claude.ai connector,
  a plugin's server) carries no Kumiko, so only the unnamed service delivers its
  answer. With only named services, configure the Kumiko MCP server in the profile
  (`kizuna mcp`) and post through that one.
- **Only this machine's sessions.** Another computer runs its own service, and an
  answer to its asks passes this one by: they are not in its state file.
