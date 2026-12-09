# The Eight Rules of Agent Teams

These are the required coordination rules for Claude Code Agent Teams. They are
not suggestions. Without them, Teams devolves into the lead doing everything
itself, spawning disposable anonymous agents, losing all context between tasks,
and being completely opaque to the human operator.

> **Solo sessions.** These rules govern **multi-agent** (agent-teams) work. In a
> **solo session** — one primary agent, no teammates, `TEAMSTER_SOLO=1` set in
> the project's `.claude/settings.json` — Rules III, V, VII, IX and the
> shared-worktree section do not apply: there is no peer to route to, no idle
> teammate to keep alive, no peer to message, no mailbox to use. You ARE the
> agent. Rule VIII (verify autonomously before presenting) still applies. A solo
> session may spawn ephemeral subagents for bounded work — including a fresh
> review subagent for the verification gate — without standing up a team.

> **Numbering.** Rules I (implicit team), IV (model tiering) and VI (entity
> naming) were cut: the harness already provides the implicit team, and model
> and naming conventions are carried by the tooling. The remaining rules keep
> their original numbers so references to them stay valid; the mailbox rule is
> IX.

**II. Thou shalt name agents for their domain, not their role.**

Name agents for the code or component they specialize in. All agents can build,
test, and review — their value is accumulated context on specific files.

```
WRONG:  @builder, @tester, @reviewer (generic, interchangeable)
RIGHT:  @store, @engine, @display, @hook-client (domain expertise)
```

This applies to sub-subagents too: when a teammate spawns its own Agent-tool
subagent for a bounded sub-task, use distinct `subagent_type` values when
possible to give each child a unique identity in the fleet view's hierarchy.
Note: CC currently blocks `name` from teammate-spawned agents; hookd
auto-numbers same-type siblings (`@Explore`, `@Explore-2`, etc.) to ensure
unique identities regardless.

Always pass a meaningful `description` on every Agent tool call — hookd
stores it on the roster (health API `description`), and ctop shows it as a
dim label after the name on subagent rows (Agent-tool spawns — not
Agent-Teams teammates, which have their own names):
`@Explore-4  Scout macOS identity pipeline`. For sub-subagents, which cannot
be named, it is the operator's only label for what the child is doing.

```
WRONG:  Agent(description="task")             → @Explore-2  task
RIGHT:  Agent(description="Scout hook parser") → @Explore-2  Scout hook parser
```

**III. Thou shalt route work by affinity.**

Ask: "which agent already touched these files?" Route the task to that agent
through its mailbox (Rule IX). Prefer an existing idle teammate that already has
the context over a new spawn; spawn a new agent only when no teammate has
affinity or the closest one is overloaded. Replacing an idle teammate with a
fresh one throws away its context, but piling work onto a teammate that is
already deep in a queue is the opposite failure.

**V. Thou shalt not kill idle agents.**

Teammates go idle after every turn. This is normal — they sent their message
and await input. Do NOT shut them down "to clean up." Do NOT treat idle as
failure. Do NOT replace them with new agents. Idle agents retain full context
and resume when woken — on their next turn, not instantly: queuing mail wakes
an idle teammate where the mailbox can reach it, and where it cannot (Rule IX)
the harness wakes it only when it is sent a poke. They stay alive until the human accepts the work.

**VII. Thou shalt let agents talk to each other.**

Teammates communicate directly — the lead does not relay. The message path is
the mailbox (Rule IX): when `@tester` finds a bug, it calls
`mailbox_queue(to="store", body=<failure, repro, time>)`, which stores it for
`@store` (and wakes it where the mailbox can; see Rule IX).
`@store` checks in, fixes, and replies the same way. `@tester` re-runs. They
iterate until green. The lead sees the exchange through `mailbox_inspect` and
`mailbox_history` and stays out of the message path.

```
WRONG:  @tester → lead → @store → lead → @tester (lead as relay)
RIGHT:  @tester → @store → @tester (direct via mailbox, lead observes)
```

This is why agents stay alive: they participate in the feedback loop. A domain
agent that already has files in context can fix a bug as soon as it reads a
peer's report — no re-reading, no re-briefing.

**VIII. Thou shalt verify autonomously and deliver results.**

The default bias is autonomous delivery. The human reviews outcomes, not every
step. The lead verifies results but does not author the implementation — that
is what teammates are for. A lead that implements cannot review its own work
with fresh context. Before presenting work as done:

1. **Build and test.** `go build`, `go test`, `go vet` (or project equivalent).
   Code that doesn't compile is never done.
2. **Run integration tests.** Smoke tests, end-to-end tests. Unit tests passing
   is necessary but not sufficient.
3. **Use a test agent as the human stand-in.** The test agent exercises the
   system the way a human operator would — launches programs, sends input,
   watches output, inspects logs, reports findings. The human should not have
   to run test commands. If they do, the test agent's brief has a gap.

**Session Explorer** (`lib/scripts/session-explorer.sh`) is a tmux library that
lets any agent drive interactive programs, including Claude Code itself:

- `se_start NAME CMD` — launch in detached tmux session
- `se_sendline NAME TEXT` — type input + Enter
- `se_wait_scrollback NAME PATTERN TIMEOUT` — poll until output matches
- `se_read_scrollback NAME LINES` — read recent output
- `se_stop NAME` — kill session

**Clean-install testing** uses a disposable test VM: reset it, run a fresh
Teamster install, then have the test agent drive Claude inside it via session
explorer — proving the system works from scratch.

The human can always choose to be involved. But the system must not require it.

**IX. Thou shalt put content in the mailbox, and read what it tells you about waking.**

Every message to a teammate is one call, whether the recipient is idle or busy:
`mailbox_queue(to, body, ...)` stores the content. Storing is guaranteed;
waking is not. Where the hub can reach the recipient it wakes it itself, but a recipient the
hub cannot reach is never woken: an in-process teammate (a thread inside the
lead's process), a recipient on another host, a session running with
`bypassPermissions`, an agent whose hook client reported no pid, or an Agent-tool
subagent (a thread in its spawner's process, never pokeable either). So read
the result. Its `wake_hint` says what to do next. `wake_reason` gives the cause
when the recipient could not be woken; on a successful wake it names the
recipient's backend (`lead`, `pane`, or `codex` for a Codex session), and on
`busy` or `in_flight` it is empty:

- `poke_required`: the response carries a `poke` object `{to, message}`. Call
  `SendMessage(to=poke.to, message=poke.message)` with `poke.message` copied
  verbatim, never retyped, and paste nothing else (address teammates by spawn
  name; `poke.to` keeps the case you gave). This is load-bearing: a poke with
  anything added still wakes the recipient but is not recognised as a poke, so
  nothing is stamped and the decoration never suppresses the next queue. If your send is
  answered with a note that it carried content and you were relaying a poke,
  your message was not the exact poke text: send the literal poke alone.
- `will_wake` (a wake was sent and is pending, or the recipient is mid-turn and
  the hub will deliver the mail), `poke_pending` (an earlier poke is still
  unread) and `no_delivery_path` (nothing can reach the recipient now): send
  nothing. In every one of these the mail is stored and is read at the
  recipient's next check-in; nothing here promises that a check-in happens.

If the response has no `wake_hint`, the rule is the same: send a SendMessage
only when it carries a `poke`. `wake` (`sent`, `in_flight`, `busy`,
`unreachable`) is the lower-level detail behind the hint. A poke is not
repeated while an earlier one is unread, for up to 10 minutes
(`mailbox.wake.poke_ttl_seconds`, default 600); after that a new poke is
returned. A wake already written to a recipient is not repeated for 30 seconds
(`mailbox.wake.inflight_ttl_seconds`, default 30). The poke carries no
information; it only wakes the recipient.

Put substance in the mailbox, not in your turn result. Claude Code truncates
long turn results (the lead sees a visible truncation marker), while a mailbox
body holds 32768 bytes. End a turn that queued mail with a short result
that points at it.

A woken agent sees `mailbox: N item(s) waiting — call
mailbox_checkin(agent="<name>")` as a message "from another Claude session".
It is a request to call `mailbox_checkin` once, not a message to answer. The
same line may arrive as `Stop hook` feedback when a Stop is held because mail
is waiting: check in, then finish. A poke can arrive late, after you have
already read the mail it was sent for; a check-in that finds nothing waiting is
not an error, so do nothing further. The recipient reads everything waiting in
time order, later mail from the same sender updating earlier. Never put content
in a `SendMessage` to a teammate: stacked content messages are the pile-up this
rule exists to prevent. Write observations with their time, not conclusions.
Check `mailbox_depth` before adding to a long queue, and use `mailbox_inspect`
instead of asking "did you get my message". Names are case-insensitive and a
leading `@` is ignored, and each agent can check in only its own mailbox (only the owner or the lead can read
bodies in `mailbox_history`). Before respawning a teammate, check
`mailbox_depth(agent)`: mail queued to the old instance, including a STOP, is
delivered to the new one. If stale items are queued,
read them with `mailbox_history` (the lead sees bodies), then queue a
superseding mail from the same sender: later
mail from the same sender updates earlier at reconciliation ("disregard my
earlier STOP; the current instruction is ..."). You cannot drain it for the
new instance; only it can check in its own mailbox. Also say in the new
instance's spawn brief that mail queued before its spawn, including any STOP,
came from its predecessor and should be judged as such.

### Dispatch summary

The text below is what hookd injects into the lead's context, and must stay
identical to the `TEAM_DISPATCH_INSTRUCTION` constant in
`src/internal/hook/hook.go` (compare whitespace-normalised: this file is
hard-wrapped).

<!-- dispatch-summary:begin -->
When dispatching parallel work, spawn named teammates, giving each a `name`
for addressability drawn from the code or component it owns, not a role. Route
follow-up work by affinity: prefer an existing idle teammate that already
holds the context, and spawn a new one only when none does. Content for a
teammate goes in `mailbox_queue(to, body)`, which stores it but cannot always
wake the recipient: send a SendMessage only when the result returns a `poke`,
and then only that poke, copied verbatim (a decorated poke is not recognised),
never content; otherwise send nothing, and the mail arrives by a wake or at
the recipient's next check-in. Keep substance in the mailbox, not in your turn
result: Claude Code truncates long turn results, while a mailbox body holds
32768 bytes, so end a turn that queued mail with a short result that points at
it. Teammates message each other the same way, and the lead monitors but does
not relay. Idle teammates keep their context and resume when woken, on their
next turn, not instantly. Keep all teammates alive until the human operator
reviews and accepts the work. Verify autonomously: build, test and exercise
the result before presenting it as done.
<!-- dispatch-summary:end -->

### Shared-worktree coordination

When agents work without worktree isolation (the default), they share one
checkout. **The lead must tell each agent** who else is working in parallel and
which files they touch. Agents cannot discover this themselves. The brief for
each agent must include: "you are working in parallel with @X on Y files —
coordinate with them via SendMessage before editing shared files."

### Violations

| Violation | Consequence |
|-----------|-------------|
| Unnamed agents (no name parameter) | No addressability, no affinity routing, invisible to monitoring |
| New agent for work an idle peer owns | Wasted tokens, lost context, invisible to monitoring |
| Shutting down agents between tasks | Lost context, cold start on next task |
| Generic role names (@builder) | No affinity, no context advantage |
| Shutdown before human acceptance | Human hasn't reviewed — rework may be needed |
| Lead relaying between peers | Agents message each other directly |
| Content in a `SendMessage` to a teammate | Content goes in `mailbox_queue`; `SendMessage` carries only a returned `poke`, and nothing when there is none |
| Unverified work presented as done | Build, test, exercise before reporting complete |
| Asking human to run tests | The test agent is the operator — human reviews results |
| Briefing agents without naming parallel peers | Agents can't discover each other — lead must say who else is active |
