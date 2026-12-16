# Gate forms: typed answers at an approval gate

**Proposed.** This is a design for review, not supported configuration. See
[Approval gates](../factory.md#approval-gates) for what works today.

## Problem

An approval gate accepts two decisions, approve or deny, plus an optional free-text
reason. Pipelines that need more than a yes/no encode it in prose and parse it back:

- A daily security review lists numbered findings, each with a proposed verdict. To
  change a verdict, the approver types a reason such as `2 : note seulement, scan sans
  impact` or `1 : suivi dans #2238`, following instructions written in the details file.
- The step after the gate finds that reason by matching
  `Approved gate "approve": (.*)` in `$MACHINIST_DIR/prompt.md`, then sends it to an
  agent to work out which verdicts changed.

This works until the wording drifts. A typo in a finding number, a missing colon or a
renamed gate silently changes the outcome, and the approver gets no feedback before the
job resumes. Approving should be a validated, auditable act with the same result every
time.

## Goals

- A step before a gate can ask the approver a bounded set of questions, each with fixed
  choices and a proposed answer.
- Machinist validates the answers when the person approves and rejects invalid ones
  with an actionable error, before anything resumes.
- The steps after the gate read the decision and answers from one JSON file, without
  parsing the timeline.
- Approvers use the web UI, the Run API or MCP, with the same rules.

## Non-goals

- **Routing.** Pipelines stay straight lines. A step after the gate reads the answers
  and decides what to do; Machinist does not branch on them.
- **Conditional gates.** A gate always opens when reached. A step can write a form with
  no items when there is nothing to ask.
- **Rich input types.** No dates, numbers, multi-select or file uploads in v1. A choice
  plus an optional short note covers the reviews we know of.
- **Answering on deny.** A denial ends the job; its reason stays free text.

## Prior art

[Open Factory Spec v0.2.0](https://github.com/warpdotdev/open-factory-spec/blob/main/SPEC.md#53-blueprint-factoryyaml--blueprint)
declares human gates in a blueprint with three natural-language fields: `when` (the
condition that opens the gate), `prompt` (what to show) and `outputs` (the response
vocabulary that outgoing edges may reference, such as `'approved' to proceed, or 'revise'
with requested changes`). An orchestrating agent interprets the answer.

We keep the idea that a gate declares the answers it accepts, but make them typed and
validated by Machinist rather than interpreted by a model, to fit our straight-line
pipelines and the rule that a person's decision is recorded exactly. We do not adopt
`when` or edges (see Non-goals).

## Design

### 1. Every approval writes `gate-response.json`

Independent of forms, every run after an approval finds
`$MACHINIST_DIR/gate-response.json`, with one entry per gate the job has passed:

```json
{
  "version": 1,
  "gates": {
    "approve": {
      "decision": "approved",
      "decided_by": "alice",
      "decided_at": "2026-12-16T13:05:00Z",
      "reason": "Seen with the platform team.",
      "answers": []
    }
  }
}
```

- **Delivery reuses the checkpoint.** When the engine builds a resumed run, it adds
  `gate-response.json` to the control files of the checkpoint it already loads
  (`internal/engine/engine.go`, claim path). `restoreCheckpoint` writes control files into
  `$MACHINIST_DIR` before the first step (`internal/runner/checkpoint.go`), so no new run
  request field and no runner change are needed, and runners already deployed (local,
  Docker, Kubernetes, Tart) restore the file too.
- **It survives what follows.** `gate-response.json` joins
  `protocol.CheckpointControlFiles`, so failure checkpoints carry it. Retrying from a step
  after the gate (which clears the ticket's decision columns) and pausing at a later gate
  both keep it. The engine starts from the file in the checkpoint and replaces only the
  entry of the gate just approved.
- `decided_by` is the name Machinist already records as `gate.decided_by`.
- The timeline entry `Approved gate "approve": <reason>` stays, so agents still see the
  decision in `prompt.md`.

### 2. A gate can declare a form

```yaml
- name: approve
  gate:
    message: Daily review ready. Change a verdict if needed, then approve.
    details: review.md
    form: review-form.json
    timeout: 12h
```

`form` follows the same naming rules as `details`: one safe filename in `$MACHINIST_DIR`
(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`, regular file, no symlink), at most `64 KiB`. A step before
the gate writes it; a step with nothing to ask writes `{"version": 1, "items": []}`.

- The runner adds the file to the gate checkpoint's control files, as it does for
  `details`. The control plane reads the form from `checkpoint.ControlFiles[form]`, so the
  waiting completion needs no new field.
- **Fails closed.** A gate that declares `form` but whose checkpoint has no such file
  fails the run: `gate "approve" declares form review-form.json, but no step wrote it (or
  the runner is older than this control plane; upgrade it)`. An older runner that ignores
  `form` can therefore never let a job be approved without its questions.
- Two gates in one pipeline cannot name the same `form` file; the factory loader rejects
  it, so a second gate never shows the first gate's restored form.

The form file:

```json
{
  "version": 1,
  "items": [
    {
      "id": "1",
      "label": "Failed sign-ins on the admin console",
      "choices": [
        { "value": "investigate", "label": "Investigate" },
        { "value": "note", "label": "Note only" },
        { "value": "tracked", "label": "Already tracked" }
      ],
      "default": "investigate",
      "note": "optional"
    }
  ]
}
```

| Field | Rule |
| --- | --- |
| `version` | Required, `1`. Any other value fails the run. |
| `items` | 0 to 100 items. |
| `id` | Unique, `^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`. |
| `label` | Plain text, 1 to 300 bytes. Never rendered as HTML or Markdown. |
| `choices` | 2 to 10 entries. `value` uses the `id` pattern and is unique in the item; `label` is plain text, 1 to 80 bytes. |
| `default` | Required. One of the item's `choices` values: the step's proposed answer. |
| `note` | `none` (default), `optional` or `required`. A note is plain text, at most 500 bytes. `required` applies only when the answer differs from `default`. |

The control plane validates the form when the run reports `waiting` (the engine's waiting
path). An invalid form fails the run with the file, item and field, for example
`gate form review-form.json: item "3": default "close" is not one of its choices`, rather
than parking a job nobody can approve correctly. Unknown fields are rejected so typos
surface at once. One validator, in its own small package, serves both this check and the
approval check below.

### 3. Approving with answers

`POST /api/v1/tickets/{id}/approve`, `POST /machinist/jobs/{id}/approve` and the MCP tool
`approve_job` accept an `answers` map next to `reason`:

```json
{
  "reason": "Load test explains item 1.",
  "answers": {
    "1": { "choice": "note", "note": "Planned load test, ops-123" }
  }
}
```

- On a gate with a form, `answers` is **required**; `{}` means "accept every proposed
  answer". Omitting it fails with `400`, so an older frontend, an MCP agent or a script
  that does not know about forms cannot approve proposals nobody looked at.
- Omitted items keep their `default`; the approver only sends what changes.
- The request fails with `400` and names the item when an id is unknown, a choice is not
  offered, a required note is missing or a note is longer than 500 bytes. Notes are
  rejected, never truncated. Nothing is recorded and the job keeps waiting.
- `answers` on a gate without a form, or on deny, fails with `400` instead of being
  silently dropped.
- Answers are validated against the stored `gate_form`, not the reloaded factory, inside
  `ApproveGate`'s transaction, which already locks the waiting ticket and records the
  decision. As today, that transaction sets the job back to `working` with its resume
  step; the run is queued afterwards.

`gate-response.json` then lists every item, in form order, so a script never has to
merge defaults itself:

```json
"answers": [
  { "id": "1", "choice": "note", "default": "investigate", "changed": true, "note": "Planned load test, ops-123" },
  { "id": "2", "choice": "note", "default": "note", "changed": false }
]
```

The timeline entry summarizes changes for people and agents reading `prompt.md`:
`Approved gate "approve" with 1 change: 1 → note ("Planned load test, ops-123")`. It lists
at most 10 changes, then `and N more`; `gate-response.json` always has all of them.

### 4. Web UI

The Gate panel shows the form between the details and the Approve/Deny bar:

- One row per item: its label, the choices as a segmented control or a select when there
  are more than four, the proposed answer preselected and marked, and a note field when
  the item allows one.
- The sticky bar counts changes (`2 changed`) and offers **Reset**. Approve sends only
  changed items. A server validation error appears in the bar and highlights the item.
- Viewers see the form read-only with the proposed answers.
- A decided gate shows its answers in the decision summary.

### 5. Data model

Two columns on `tickets`, `TEXT NOT NULL DEFAULT ''` like the existing gate columns, added
to the SQLite migration and `postgres.go`:

- `gate_form`: the validated form JSON while the job waits. Cleared with the other wait
  fields on any decision, like `gate_details`.
- `gate_answers`: the resolved answers of the latest approval, with each item's label and
  choice labels so the decision summary can show them after `gate_form` is cleared. Like
  `gate_reason`, it is cleared by a new wait or a retry; `gate-response.json` is the
  record the pipeline relies on.

`GET /api/v1/tickets/{id}`, `GET /machinist/jobs/{id}` and MCP `get_job` expose
`gate.form` while waiting and `gate.answers` once approved, under the same `read` scope
as `gate.details`.

## Security and privacy

- Form labels, choice labels and notes are untrusted text from a step or a person. The UI
  renders them as text only, never as HTML or Markdown.
- `notify.webhook`, GitHub Issues and Linear comments never include the form or the
  answers, as for `details`. The audit log keeps recording `gate.approved` as today,
  without answer content.
- Deciding still requires `run` scope (`admin`/`member` users, `full`/`run` tokens).
- Size limits (64 KiB form, 100 items, 500-byte notes) bound storage, the checkpoint and
  the request body.

## Compatibility

- A gate without `form` behaves as today, except that the resumed run also gets
  `gate-response.json` with `answers: []`.
- Factories that parse `prompt.md` keep working; the timeline entry is unchanged for
  approvals without answers.
- A newer frontend against an older control plane shows no form. An older frontend
  against a newer control plane cannot approve a form gate: the request has no `answers`
  and fails with `400`. The frontend is embedded in the binary, so this only happens with
  a stale cached page, which a reload fixes.
- **Rollback.** After reverting the form slice, `gate_form` stays in the database,
  unread; jobs waiting at a form gate can be approved without answers, so every item keeps
  its proposed answer. Pipelines that need answers should deny those jobs instead.

## Worked example: daily security review

Today, `render` writes `review.md` with numbered findings and instructions for writing a
reason. `adjust` extracts the reason with a regular expression and asks an agent to work
out the verdict changes.

With a form:

1. `render` also writes `review-form.json`: one item per finding, the verdicts as
   choices, the qualified verdict as `default`, and `note: optional` so the approver can
   name an existing ticket.
2. The approver changes item 2 to **Note only** in the Gate panel and approves.
3. `adjust` reads `gate-response.json`. For each `changed` answer it applies the new
   verdict, and reads a ticket number from the note when the choice is **Already
   tracked**. No regular expression and no model call are needed to know what changed.
4. `review.md` drops its "approve with a reason that names the number" instructions.

## Delivery

Two slices. Each is useful on its own, ships behind no flag, and updates
`docs/factory.md`, the Run API and MCP docs, and [TERMINOLOGY.md](../../TERMINOLOGY.md) in
the same pull request.

1. **`gate-response.json` on every approval.** The engine adds the file to the resumed
   run's checkpoint; it joins `protocol.CheckpointControlFiles`. Tests: resumed run sees
   the file; retry from a step after the gate still sees it; a second gate keeps the first
   gate's entry. Lets existing pipelines drop timeline parsing.
2. **Gate forms.** `gate.form` in the factory schema and loader (with the duplicate-name
   rule), runner capture into the gate checkpoint, the shared validator, fail-closed
   checks, `gate_form`/`gate_answers` columns (SQLite and PostgreSQL), required `answers`
   on approve in the Run API, `/api/v1` and MCP, answers in `gate-response.json`, and the
   Gate panel form (rows, change count, reset, inline errors, read-only view, decision
   summary) with desktop and mobile verification. API and UI ship together because the API
   requires answers on form gates. Terminology: **gate form** (questions a step asks the
   approver) and **gate answers** (what the approver chose).

## Open questions

1. Is a choice plus an optional note enough for v1? This design says yes: no known
   pipeline needs a free-text-only item, and the gate's reason already covers free text.
2. Should `gate-response.json` also be written after a denial, for a pipeline with a
   cleanup step? Today nothing runs after a denial, so this design says no.
3. Should an item be able to point at a `##` section of the details, so the Gate panel can
   link a question to its evidence?
