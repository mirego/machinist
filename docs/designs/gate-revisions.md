# Request changes at an approval gate

**Proposed.** This is a design for review, not supported configuration. See
[Approval gates](../factory.md#approval-gates) for what works today.

## What changes for the approver

Today a gate offers **Approve** or **Deny**. If the review an agent prepared is almost
right, the approver can only deny it and start over, or approve it with a reason that a
later step tries to apply, so what gets published is something nobody saw.

With this change the gate gets a third button, **Request changes**:

```
collect → qualify → render → [approve gate] ──Approve──→ post
              ↑                     │
              └── Request changes ──┘  "Item 2 is a harmless scan: note only.
                                        Item 3 is already tracked in #2238."
```

1. The approver reads the review and writes, in plain words, what is wrong.
2. The job goes back to an earlier step the pipeline chose (`qualify` above), keeping the
   workspace as it was at the gate, so evidence is not collected again.
3. The agent sees the feedback, revises, the review is rendered again and the gate reopens
   with the new version.
4. The approver repeats until satisfied, then approves exactly what will be published.

It is the review loop a person has with an agent in an interactive session, run by the
factory: each round takes as long as the steps it reruns, not seconds.

## What a pipeline adds

One key on the gate:

```yaml
- name: approve
  gate:
    message: Daily review ready.
    details: review.md
    revise: qualify      # step to run again when someone requests changes
    timeout: 12h
```

The step named in `revise`, and the steps after it, read the feedback from
`$MACHINIST_DIR/gate-feedback.json`:

```json
{
  "version": 1,
  "gate": "approve",
  "rounds": [
    { "round": 1, "by": "alice", "at": "2026-12-16T13:05:00Z",
      "feedback": "Item 2 is a harmless scan: note only. Item 3 is already tracked in #2238." }
  ]
}
```

The file lists every round for that gate, oldest first, so an agent sees the whole
conversation. It is absent on the first pass, which is how a step knows it is revising.
Agents also see each request in the job timeline in `prompt.md`.

## Goals

- An approver can send a revision request with plain-text feedback from the web UI, the
  Run API or MCP.
- The job resumes from a pipeline-declared step before the gate, with the gate's
  workspace, and pauses at the same gate again.
- Steps get the feedback from one file, without parsing the timeline.
- Every round is recorded: who asked for what, and when.

## Non-goals

- **Live chat.** Each round reruns steps. For back-and-forth in seconds, use an
  interactive session.
- **Branching.** `revise` names one step. Pipelines stay straight lines; the loop only
  goes back to that step.
- **Revising after a denial.** Deny still ends the job.

## Prior art

[Open Factory Spec v0.2.0](https://github.com/warpdotdev/open-factory-spec/blob/main/SPEC.md#53-blueprint-factoryyaml--blueprint)
gates declare `outputs` such as `'approved' to proceed, or 'revise' with requested
changes`, and an edge sends `revise` back to an earlier stage. This design keeps that
pattern with one declared step instead of a graph.

## Rules

### Configuration (checked at load and reload)

- `revise` is optional. Without it the gate has no **Request changes** button and
  behaves as today.
- It names a step that comes before the gate in the same pipeline, and after `checkout`
  when the pipeline has one (the same rule that lets a checkpoint resume a step).
- No `gate` or `trigger` step may sit between `revise` and the gate: rerunning a trigger
  would start child jobs again, and a nested gate would make rounds ambiguous.
- `max_revisions` is optional, `1` to `10`, default `5` (ten rounds of at most `4 KiB`
  stay within one `64 KiB` control file). When it is reached the button is
  disabled and the approver approves or denies.

### Requesting changes

`POST /api/v1/tickets/{id}/request-changes`, `POST /machinist/jobs/{id}/request-changes`
and the MCP tool `request_changes` take `{"feedback": "..."}`.

- Requires `run` scope, like approve and deny (`admin`/`member` users, `full`/`run`
  tokens). Audited as `gate.changes_requested`.
- `feedback` is required, plain text, at most `4 KiB`; longer text fails with `400`
  rather than being truncated.
- Fails with `409` when the job is not waiting, the gate has no `revise`, or the round
  limit is reached. Fails with a clear error, as approval does, when a reload removed the
  gate or its `revise` step; the approver can still deny.
- In one transaction, as for approval: record the request in the timeline
  (`Requested changes at gate "approve" (round 1): <feedback>`), count a human touch,
  set the job back to `working` with `resume_from_step` = the `revise` step and the gate's
  checkpoint, clear the wait fields, and record the round.
- The tracker report for the gate is kept, so GitHub Issues and Linear are not told
  again on every round. `notify.webhook` fires on each pause, as for any gate, without
  the feedback.

### Delivering the feedback

- The engine adds `gate-feedback.json` to the control files of the checkpoint it loads
  for the resumed run; the runner already restores checkpoint control files into
  `$MACHINIST_DIR` before the first step. No runner change is needed, and deployed runners
  restore it too.
- `gate-feedback.json` joins `protocol.CheckpointControlFiles`, so it survives a failed
  step and a retry from a step after the gate, and the next round starts from the file in
  the checkpoint and appends to it.

### Data model

One column on `tickets`, `gate_revisions INTEGER NOT NULL DEFAULT 0`, added to the SQLite
migration and `postgres.go`: rounds used at the current gate, reset when the job passes
or leaves the gate. The round text lives in the timeline and `gate-feedback.json`; no
other storage is needed. `gate_decision` gains the value `changes_requested`.

### Time limits

- The gate's `timeout` restarts at each pause, like any new wait.
- The job's `timeout` still counts running time across all rounds. A pipeline that
  expects revisions sets it to cover them; when it runs out, the job fails with the
  existing "ran out of time" message, which names the budget.

## Web UI

- The Gate panel shows **Request changes** beside Approve and Deny when the gate allows
  it. It opens a multi-line field ("What should change?") and a **Send** button; the
  existing reason field stays for approve and deny.
- The panel shows the round (`Round 2 of 5`) and the earlier requests, newest first,
  folded below the details.
- The pipeline view marks the steps that rerun on a revision.
- Viewers see rounds and requests, without the button.

## Compatibility

- Gates without `revise` are unchanged.
- An older frontend against a newer control plane shows no button; Approve and Deny work.
- **Rollback.** After reverting, `revise` is an unknown key and the factory fails to load,
  with an error naming it; remove the key. Jobs waiting at such a gate can still be
  approved or denied. `gate_revisions` stays in the database, unread.

## Worked example: daily security review

Today, `render` writes a review with instructions to "approve with a reason that names
the finding number", and `adjust` parses that reason after approval and asks an agent to
apply it.

With revisions:

1. The pipeline sets `revise: qualify` on its gate and removes the `adjust` step.
2. `qualify` checks for `gate-feedback.json` and, when present, gives the agent its
   previous verdicts and every round of feedback.
3. `render` drops the reason-format instructions; the review says "Request changes to
   correct a verdict".
4. The approver asks for changes until the review is right, then approves it. `post`
   publishes the approved review, unchanged.

## Delivery

Each pull request updates `docs/factory.md`, the Run API and MCP docs, and
[TERMINOLOGY.md](../../TERMINOLOGY.md) (**Request changes**: send a gate back to an earlier
step with feedback; **revision round**: one such request and the run that follows).

1. **Loop and API.** `revise` and `max_revisions` in the factory schema and loader with
   the rules above, the store transition (SQLite and PostgreSQL), `gate-feedback.json`
   through the checkpoint, the Run API, `/api/v1` and MCP endpoints, audit. Usable from the
   API and MCP on its own.
2. **Gate panel.** The button and feedback field, round counter, earlier requests and the
   pipeline marker, with desktop and mobile verification.

## Open questions

1. Should the approver be able to edit the details file directly instead of describing the
   change? This design says no: the agent stays the author, and the approver approves
   what it produced.
2. Is `5` the right default round limit?
