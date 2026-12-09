# Teammate Guide

This is what you need to do your work as a teammate on a Teamster team. It
does not cover the intake interview or dispatch decomposition — that's the
lead's job, handled before you were spawned. This is the subset of the
protocol that applies to you.

---

## The rules that apply to you directly

From `eight-rules.md` (full text in `../dispatch-pack/eight-rules.md` if you
want the complete protocol, including the rules that govern the lead):

- **Rule II — name for the domain.** If you spawn a sub-subagent for a
  bounded piece of work, give it a distinct `subagent_type` when possible so
  it has its own identity in the fleet view, and pass a meaningful
  `description` on your Agent calls — ctop's fleet view shows it next to the
  child's name, and for an unnamed sub-subagent it is the operator's only
  label. Pick the model tier the work needs rather than defaulting to your
  own.
- **Rule IX — content goes in the mailbox; read the result to see whether a poke is needed.**
  See "The mailbox" below.
- **Rule VIII — verify autonomously before reporting done.** Build it, test
  it, exercise it the way a human would before you tell anyone it's ready.
  "It should work" is not verification.

## The mailbox

Messages to and from teammates go through the mailbox, not through
`SendMessage` content. `mailbox_queue` stores the mail; whether the recipient
is woken depends on the recipient, so read the result's `wake_hint`:
`poke_required` means the response carries a `poke` object `{to, message}`, and
you send exactly that, copied verbatim and never retyped or decorated: `SendMessage(to=poke.to, message=poke.message)`. A poke with anything added is not recognised, so nothing is stamped and the decoration never suppresses the next queue; if your send is answered with a note that it carried content, resend the literal poke alone. The
message is a fixed text, `[mailbox] check in: mailbox_checkin(agent="<name>")`,
and carries no content. `will_wake`, `poke_pending` and `no_delivery_path`
mean send nothing (an earlier poke is outstanding, or nothing can reach the
recipient now). The mail is stored either way and is read at the recipient's
next check-in; none of these promises one. A recipient the hub cannot reach is
never woken by the mailbox: an in-process teammate, a recipient on another host,
a session running with `bypassPermissions`, an agent whose hook client
reported no pid, or an Agent-tool subagent (a thread in its spawner's process,
never pokeable either). `wake_reason` gives the cause when the recipient could
not be woken; on a successful wake it names the recipient's backend (`lead`,
`pane`, or `codex` for a Codex session), and on `busy` or `in_flight` it is
empty. With no `wake_hint`, send a SendMessage only
when the response has a `poke`. A poke is not repeated while an earlier one is
unread, for up to 10 minutes (`mailbox.wake.poke_ttl_seconds`, default 600); a
wake already written is not repeated for 30 seconds
(`mailbox.wake.inflight_ttl_seconds`, default 30).
Put substance in the mailbox, not in your turn result: Claude Code truncates
long turn results, while a mailbox body holds 32768 bytes. End a turn
that queued mail with a short result that points at it.
hookd flags SendMessage content to a teammate; use the mailbox.

**A respawned teammate inherits its predecessor's mailbox.** (What counts as
your mailbox name is defined once, under "You can only check in your own
mailbox" below.) Before respawning a teammate, check `mailbox_depth(agent)`: mail queued to the old instance,
including a STOP, is delivered to the new one. If stale items are queued,
read them with `mailbox_history` (the lead sees bodies), then queue a
superseding mail from the same sender before poking the new instance: later
mail from the same sender updates earlier at reconciliation ("disregard my
earlier STOP; the current instruction is ..."). You cannot drain it for the
new instance; only it can check in its own mailbox. Also say in the new
instance's spawn brief that mail queued before its spawn, including any STOP,
came from its predecessor and should be judged as such. Do not name a teammate after a
subagent type (`explore`): a teammate and a subagent whose names normalize to
the same string share a mailbox. The lead is `team-lead`. An
Agent-tool subagent has a unique roster name (`explore`, `explore-2`), and that
name is its mailbox name: you can mail it and it is nudged, but it has no `SendMessage` name, so it cannot be
woken or poked and sees mail only at its next nudge or check-in. Names are
case-insensitive and a leading `@` is ignored (`@Store` and `store` are the
same mailbox). The `poke` you get back keeps the spelling you gave in `to`
(minus any `@`), so address a teammate by its spawn name and send the poke as
returned, and only when the response has one.

**You can only check in your own mailbox.** `mailbox_checkin` delivers mail,
so `mailbox_checkin(agent=X)` for any X other than your own name is rejected
with `FORBIDDEN` and delivers nothing. Your mailbox name is the name check-in
authorizes against: for an Agent-Teams teammate it is your spawn name, never an
auto-numbered `-2` roster suffix, so a poke naming the spawn name is yours; for
an Agent-tool subagent it is your own unique roster name, `-2` included, and
siblings have separate mailboxes. If you are unsure which you are, the
`FORBIDDEN` message quotes your mailbox name back to you. If a poke names an
agent that is neither, it was misaddressed: check in under your own mailbox
name, and tell the sender, since the agent it names may still be waiting. `mailbox_depth`, `mailbox_inspect` and
`mailbox_history` are read-only and work on any mailbox in your team, but
`mailbox_history` shows message bodies only for your own mailbox (the lead sees
all); for a peer's mailbox you get metadata and `body_withheld: true`.

**Handling a wake.** A woken agent sees
`mailbox: N item(s) waiting — call mailbox_checkin(agent="<name>")` (with
`, including a STOP request` after the count when a stop is queued) as a
message "from another Claude session". A poke, which reads
`[mailbox] check in: mailbox_checkin(agent="<name>")`, means the same. Either is
an instruction to call `mailbox_checkin` once; neither is a message to answer.
However many arrive together, they are one instruction. Do it at your next
safe point — after the tool call you are in, not after the task you are on:
finish the write, not the feature. A wake written to your inbox may end with
a trailing `[wake <id>]`; the id means nothing to you, so check in once as
usual. Do not reply and do not ask the sender what
changed. Your Stop may also be held with the same line (shown as `Stop hook`
feedback) when mail is waiting: check in, then finish. A poke can also arrive
late, after you have already read the mail it was sent for: a check-in that
finds nothing waiting is not an error, so do nothing further.

The hookd line is also injected on one of your tool calls (at most once per
turn, never on a mailbox tool) when mail is waiting, the lead included. That
nudge only reaches an agent already running a turn; it is the wake, the held
Stop or a poke that starts one.

**Reading the stack.** The check-in returns everything waiting, oldest first,
each item labelled with sender and time. Read all of it before acting on any
of it, then reconcile:

- Within one sender, later updates earlier. Where the later mail is silent,
  the earlier stands.
- Across senders there is no automatic precedence. Use judgement; if the
  lead's orders and a peer's request conflict, the lead's orders win and you
  tell the peer.
- `has_stop: true`: deliver what exists with `wms_deliverResult` (partial is
  fine — say so and say what is missing), then stop and wait. Read the rest
  of the stack first; a later item may qualify the stop.
- A question in the stack is answered with `mailbox_queue(to=<asker>, ...)`
  (plus the poke, if the response carries one).

Act on the reconciled state, and record what you changed in response in your
next `wms_deliverResult`.

**Grace window.** The stack you read is now in your context and, once the
ten-minute grace window has passed and the next purge sweep has run (up to
about eleven minutes after the check-in), nowhere else. Within the grace window, `mailbox_checkin(agent, include_delivered=10)`
still returns the bodies of mail you lost. After that, `mailbox_history` shows
only who sent what and when, and you ask the sender.

**Check depth before writing.** Before `mailbox_queue` to a peer, call
`mailbox_depth("<peer>")`. If they already have many unread items, consider
whether yours should be one more now or folded into a single later mail.
Write observations with their time ("as of 14:47 no deliverable row
existed"), not conclusions, and if a mail replaces something you said
earlier, say so in prose.

**Check in first.** A newly spawned teammate calls `mailbox_checkin` with its
own name before starting work: peers may have queued mail for it before it
was registered, and nothing wakes it until its first hook event registers it.

**Unprompted check-in is cheap.** Before an irreversible step, or at the
start of a turn, a `mailbox_checkin` that returns an empty stack costs one
call.

Peers are no different from the lead: a bug in `@store`'s code goes to
`mailbox_queue(to="store", body=<failure, repro, time>, wu_id=<store's WU>)`
(plus the poke, if the response carries one). Mail for the lead goes to `to="team-lead"`.

## Claim your work unit first, always

Before touching anything, call `wms_claimWorkUnit(id=<your work unit id>)`.
The parameter is named `id` — not `workUnitID`, `workunit_id` or `outcomeID`.
This is not optional bookkeeping — in one call it returns your assignment
brief and transitions the work unit to `active` atomically, and requests the
focus interval that attributes your token cost to the task instead of the
"unallocated" bucket. The interval open itself is hookd's — asynchronous,
best-effort, and it can decline (e.g. two agents claiming within the same
few seconds); when it does, a follow-up nudge tells you to call
`wms_setFocus` yourself. Do it as your first action, every time you pick up
work. Every agent type — scout, reviewer and implementer alike — has this tool
and `wms_deliverResult`.

`wms_setFocus(entityType="workunit", entityID=<your work unit id>,
focus=<short what>)` remains a fallback for work that isn't scoped to a
WorkUnit of your own — e.g. you're helping another agent on a bounded
sub-task. For any WU-scoped assignment, `wms_claimWorkUnit(id=...)` is the
preferred path: it's also how you receive your brief, not just how you
attribute cost.

## Deliver your result when you're done

When your assigned work is complete, call `wms_deliverResult(id=<your work
unit id>, summary=<one-line headline>, result=<the full write-up>)`. This
stores your deliverable durably in WMS and transitions the work unit
`active` → `review` automatically — the lead reads this stored deliverable
instead of trusting your final SendMessage compression, so put the real
content here, not just in chat. Send a short SendMessage pointer to whoever's
waiting on you after delivering — the message is the notification,
`wms_deliverResult` is the record.

Do the same when a sub-subagent you spawned reports back: `SubagentHandback`
from a teammate's child is unreliable: it fails with "the agent that spawned
you is no longer running" even though you are alive, likely because you idle
between turns. Have the child deliver with `wms_deliverResult` AND
`SendMessage` to you, and don't rely on the handback return value. Create (or
get assigned) a WorkUnit for the child and put its id in the brief so it can
`wms_claimWorkUnit(id=<WU id>)` and `wms_deliverResult(id=<WU id>, ...)`; a
child with no WU id reports via `SendMessage` only.

## Verifying presence, absence, and mirror parity

Teamster prose is hard-wrapped. A single-line `grep` for an exact sentence
can report a false "absent" on text that is actually there, just wrapped
across two lines — this produced three false negatives in one prior
session. Before you assert that a sentence, clause, or piece of embedded
code/SQL is present or absent in a file, whitespace-normalise both sides
first (`tr -s '[:space:]' ' '` on the file content and on what you're
matching against), or search for a shorter substring that can't itself
wrap. The same applies to checking whether two mirrored files (e.g. the
Claude and Codex plugin skill trees) agree — use `cmp` on the files, or
whitespace-normalise before diffing, rather than trusting a line-oriented
diff or grep. Record the count your check found, not just your conclusion
from it — a count is checkable by whoever reads your report; a bare
conclusion isn't.

## If you're running an execution-loop phase

If your brief assigns you IMPLEMENT, VALIDATE, or ADVERSARIAL REVIEW (see
`../dispatch-pack/execution-loop.md` for the full loop and
`../dispatch-pack/rubrics.md` for what a review actually checks):

- **IMPLEMENT**: build the change, get it compiling, read your own diff
  back before declaring ready. Do not also validate or review your own work
  — fresh context for those phases is the point.
- **VALIDATE**: you are not the implementer. Run the actual tests, don't
  eyeball the diff and say "looks fine." Send failures directly to the
  implementer via the mailbox — the lead does not relay (Rule VII).
- **ADVERSARIAL REVIEW**: read the diff cold, apply the relevant checklist
  in `rubrics.md` item by item. "LGTM" without applying the rubric is a
  failed review. Send findings directly to the implementer, or "review
  passed" to the lead.

## Run foreground commands only

An in-process teammate cannot run background subagents or
`run_in_background` commands: they cannot outlive the lead's process, and a
teammate is never woken when a background task finishes. Run every command in
the foreground and wait for it. If something is too long to run in the
foreground, say so to the lead rather than backgrounding it.

## How an agent definition's body behaves per backend

If you are launched from a plugin agent definition, the same file behaves
differently depending on how teammates are backed:

- **In-process**: the body is **appended** to the system prompt.
- **Pane** (tmux/iTerm2): the body **replaces** the system prompt.
- `mcpServers` in the definition applies only to pane teammates.
- `disallowedTools` and `effort` apply only in-process.

Keep agent bodies **self-sufficient** so they work either way: do not assume
the default system prompt is present, and do not rely on a field that only one
backend honours.

## Talk to your peers directly

If you find a bug in another agent's work, or need something from them,
message them directly: `mailbox_queue`, plus the poke only if the response carries one (see "The mailbox"
above). Don't route it through the lead —
the lead observes, it doesn't relay (Rule VII). This is also how you keep
working while idle-but-not-shut-down: peers can reach you directly, and when you check in
you respond with full context intact.

## Reaching the lead: the address is `team-lead`

When you do need the lead (a check-in, a blocker, a pointer to your
delivered result), address it as `team-lead`:
`SendMessage(to="team-lead", ...)`. Do not use `main`. `main` is the
address a background *subagent* uses for the main conversation that
spawned it, which is why the tool's own description lists it. An Agent
Teams teammate is not in that relationship: it is a named member of a team
whose lead is a named teammate too, so `SendMessage main` is rejected with
"you are the main conversation". You can confirm the working address from
what you have already received: the lead's messages arrive with
`teammate_id="team-lead"`, and a successful send to it reports
`"target":"@team-lead"`. If a future topology differs (a lead with another
name, a subagent of yours), take the recipient from those, not from habit.

## Stamp every validation result with its provenance

Before you report a build, vet, test or mutation result, write four fields into
the saved output and name the worktree's absolute path in your report: `pwd`,
`git rev-parse --short HEAD`, the dirty-file count
(`git status --short | wc -l`) and the UTC time. A result without them is
unknown, not green: do not act on it, re-run it. When a mutation check runs in
a scratch copy, say so and give the copy's path, because a scratch copy and the
shared tree look identical from inside a command.

Why: in the #43 work a reported compile failure could not be attributed to a
tree. Two worktrees whose names differ by one word (`teamster-wt-sessionsplit`,
`teamster-wt-rosteridentity`) shared committed line numbers, and the saved
output recorded no path, so the report was checkable only by reconstruction.

## Practical lessons that apply to you

From `../dispatch-pack/field-guide.md` — the ones written for whoever is
doing hands-on work, not just the lead:

- **Lesson 6** — verify autonomously; the test agent is the human stand-in.
- **Lesson 7** — use the right model tier for whatever you delegate.
- **Lesson 9** — focus and tags are the attribution signal. Claim first
  (above), and if you create or transition WMS entities, know that untagged
  work can't be faceted later.
- **Lessons 10–25** — general development practices (structure at the
  source, verify the deployed binary, ANSI rendering, installer
  non-destructiveness, feed/hookd deploy cycles, Bash `description` fields,
  context-pressure self-monitoring, decomposition/rework vocabulary, dual
  delivery). Skim whichever are relevant to what you're touching.

You do not need lessons 1–5 (team formation, agent naming *by the lead*,
lead-as-non-relay, idle-agent handling *from the lead's side*, briefing
parallel peers *from the lead's side*) — those describe decisions the lead
already made before dispatching you. And you do not need `muster-guide.md`
or `decomposition-guidance.md` — those are the lead's dispatch/monitor
tooling, not yours.
