# ADR-0017: per-campaign pause and resume

<!-- file: ADR-0017-per-campaign-pause-and-resume.md -->

- **Status:** accepted
- **Date:** 2026-11-26
- **Supersedes:** —
- **Superseded-by:** —

## Context

The platform is the first caller of this module's Domain A, and it needs to **pause a running send job** and let it continue later. Before this, the only levers over accepted work were `POST /v1/cancel`
(terminal; it cannot be undone) and the operator-wide dispatch rung (`dispatch_mode` / `dispatch_enabled`: every tenant at once, set by an operator, not the platform). The owner ruled per-campaign pause and
resume in for this module and for module 3. Constraints in play: contracts are additive-only (Rule 5); no mocking of what the module owns (Rule 3); every concurrency claim is forced, not hoped for (Rule 10);
lock order account → job (Rule 9); `public.job_items` is the platform's and is never written; no tunable may be a constant (Rule 1 — and there is none here).

What "pause" has to mean, precisely: a paused campaign's **unclaimed** items are not claimed by any worker; **no item changes state** (the platform reads item states, and nothing new may be invented there); items already in
flight **finish and are reported once**; a resume lets sending **continue where it stopped**, every item sent exactly once overall; the state is **stored** (a restart of the Control or of a worker leaves the
campaign paused); every change writes an event row and a no-op writes none; and both calls are idempotent.

## Decision

### 1. Where the pause lives: a table keyed by the campaign, not a flag on the items

`send_managed.campaign_pauses (campaign_id, user_id, paused_at)`, primary key `(campaign_id, user_id)`; **the row's existence is the pause**. `POST /v1/pause` inserts it, `POST /v1/resume` deletes it. A column on
`send_managed.jobs` (as `cancel_requested_at` is) was rejected: cancel can flag every item because cancel is terminal and a one-off; a pause is a fact about the **campaign**, so an item submitted to a paused
campaign afterwards must be held too (with a per-item flag that is a second write racing the item's insert), and pausing a campaign of 100 000 items must not be an `UPDATE` of 100 000 rows. Nothing in `jobs`
changes: states, flags and `job_events` are exactly what they were, which is how "pending stays pending" is true by construction.

### 2. How the claim excludes it — and why one statement is not enough

The two claim statements (`claimQuery`, `claimForUserQuery`), the tick's active-user snapshot and `failExhaustedJobs` gain `AND NOT EXISTS (… campaign_pauses …)` — the check is in the **same statement** that claims
(and `failExhaustedJobs` is included because exhaustion moves a queued item to a terminal state, which a pause must not do either).

That alone is **not airtight under READ COMMITTED**: a claim statement that *started* before a pause committed holds an older statement snapshot, cannot see the pause row, and may lock and assign a row **after the
pause has returned 200**. (The cancel guard does not have this problem because cancel flags the *row*: the lock re-check of the claimed row sees the new row version, which carries the flag. A pause is a row in a different table, and that re-check looks only at the locked row's own columns, so it says
nothing about a pause that committed after the statement's snapshot.) So the claim **transaction** ends with a re-check, taken **after** it has acquired a transaction-scoped **shared** advisory lock on the campaign, with a **second statement**
(every statement has a fresh snapshot): if the pause is visible the whole claim transaction is rolled back — nothing was claimed, the items are exactly as they were; if not, this claim holds the shared lock until it
commits, and a pause (which takes the **exclusive** form first) waits for it, so the claimed items were *in flight before the pause returned*. Either way **no claim commits after a pause has returned**. The key comes
from one SQL function (`send_managed.fn_campaign_pause_lock_key`) that both Go packages call, so the two sides — which do not import each other (OD-7) — cannot drift. It joins the advisory-lock registry in
`architecture.md`.

**Lock order (Rule 9).** The claim waits for the advisory lock while holding job row locks. The only holders of the exclusive form are pause, resume and cancel's release step, and none of them locks a job row or an
account (they read job rows with a plain `SELECT`, which does not block on a row lock): there is no edge back into a claim, so no cycle. `internal/dispatch/pause_test.go` forces both orders against the real
claim code and the real handler, with a paired control (a shared lock alone does not block a claim; a *pending pause* does).

### 3. The routes and their answers

`POST /v1/pause` and `POST /v1/resume`, body `{campaign_id, user_id}` exactly as cancel, same auth/envelope/codes (no new code, status or enum). `200 {campaign_id, paused, changed, state, queued, in_flight,
terminal}`; a foreign campaign is indistinguishable from an unknown one (`state:"empty"`), as in cancel. Both are idempotent (`changed:false`, nothing written). A pause stores a row **only when the campaign has live work**
(queued/assigned/sending and not flagged by a cancel): for an empty, a finished or a cancelled campaign it is a `200` no-op, because a row that holds nothing would silently hold the *next* item submitted under that id.
`state` (`paused | running | cancelled | complete | empty`) is derived from facts the module already holds and is not an item state. Neither route is gated by the dispatch rung (like cancel).

### 4. Cancel ends a pause

`POST /v1/cancel` gains a third step, after it has flagged every live item and cancelled the queued ones: delete the campaign's pause (one `released_by_cancel` event, nothing when there was none). Releasing **after**
the flag step matters — releasing first would let the dispatcher claim an item that is not yet flagged. So a cancelled campaign is never `paused`, a resume after a cancel is a no-op that cannot un-cancel anything, and
cancel's response and every item effect are unchanged. The exclusive advisory lock makes a concurrent pause and cancel safe: a pause that read pre-cancel facts cannot commit a row after the release has run.

### 5. The audit sink: `campaign_events`

`job_events` is per-item state transitions (`job_id`, `to_state` NOT NULL) and a pause changes none; `account_events` is account-scoped. There was no campaign-level sink, so `send_managed.campaign_events` is added,
modelled on `account_events`: append-only (a `BEFORE UPDATE` reject trigger, no `UPDATE`/`DELETE` grant, no `BEFORE DELETE` trigger so the tenant FK's `ON DELETE CASCADE` can clean), `actor` from the existing
`event_actor` enum (`system` for the platform API), actions `pause | resume | released_by_cancel`, one row per change in the same transaction as the change.

### 6. Visibility

The campaign report gains the boolean `paused` (the stored flag; false for a foreign or unknown campaign). It is **not** `dispatch_paused`, which is the operator-wide rung; the contract states the difference and a
test shows both can be true independently. `describe` gains `capabilities.campaign_pause_resume: true`. Every other shape (quote, run, report, cancel) is unchanged apart from that field, asserted by test.

## Consequences

- One migration (`send_managed_0031`: two tables, one function; no column on `jobs`, nothing on `public.job_items`, no config key). Its down drops them and belongs to a source revert (the claim names the table).
- Every claim transaction that claimed something now makes two more round trips (shared lock, read) per distinct campaign it claimed from; a tick that claims nothing makes none.
- A paused campaign still holds its tenant's one active-campaign slot (`user_campaign_active`): paused is not finished. Cancel frees it.
- A paused campaign's queued items still read `pending` (or `waiting_for_capacity`) and their `reason` follows the existing rules; the campaign-level `paused` is the signal. A `campaign_paused` item reason is a
  possible additive follow-up (registered in `future-work.md`), deliberately not invented here: "nothing new is invented" was the brief.
- The campaign `state` word is documented, not yet published as a `describe` vocabulary (future-work).
- A pause has no expiry: it holds until resumed or cancelled. An automatic expiry is a product decision (future-work).
- Module 3 (`coldmail-send-byo`) is a separate repository with its own claim path and its own copy of this work.

## Links

CLAUDE.md Rules 3, 5, 9, 10; ADR-0010 (lock ordering), ADR-0015 (the MVCC re-check path), ADR-0016 (cancel and its guard); `Docs/api-contract.md` "Pause and resume a campaign";
`Docs/architecture.md` advisory-lock registry; `db/migrations/send_managed_0031_campaign_pause.up.sql`; `internal/platformapi/pause.go`; `internal/dispatch/pause_test.go`; `tests/harness/phase14_pause.sh`.
