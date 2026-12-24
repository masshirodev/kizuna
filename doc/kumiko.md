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

The token needs to read asks and nothing else (the read half of the `agent`
scope). kizuna takes it from the environment, or, as a service, from the file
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
atomically. An ask is forgotten once its session is told, once the agent
acknowledges or withdraws it, or 90 days after it was posted.

It is a service and not a timer like the [watchdog](watchdog.md), because 15
seconds is the difference between an answer that restarts the work and one that
restarts it some minutes later, and starting a process that often costs more than
keeping one. **It ends when its own binary is replaced**, and systemd starts the
new one: an updated kizuna would otherwise leave the old one running for weeks.

## Not done

- **An agent that does not say it is idle is not woken** (Codex, OpenCode,
  Antigravity). The notice waits in its inbox until it looks.
- **An ask posted without the MCP tool** (`curl`, a script) is recorded by nobody,
  and is only delivered by the naming rule above.
- **Only this machine's sessions.** Another computer runs its own service, and an
  answer to its asks passes this one by: they are not in its state file.
