# ADR-0018: `POST /v1/run` refuses a job item the platform has marked cancelled

<!-- file: ADR-0018-run-refuses-a-platform-cancelled-job-item.md -->

- **Status:** accepted
- **Date:** 2026-11-26
- **Supersedes:** —
- **Superseded-by:** —

## Context

The platform now gives the **never-submitted** items of a job a terminal marker when the job expires, is cancelled or fails before submission: `public.job_items.status = 'cancelled'`
(a `text NOT NULL DEFAULT 'pending'` column the platform owns; it writes the marker and never moves it back). Nothing in this module scans those rows, but `POST /v1/run` takes a bare
`job_item_id` and would still freeze a marked item into `send_managed.jobs` and send it. The owner's requirement is that **no module can act on such a row**.

Constraints in play: contracts are additive-only (Rule 5); the platform's tables are SELECT-only for this module and gain no column, trigger or write from it (ADR-0007, Rule 6); the
two-vocabulary rule (an internal reason is never serialized); every concurrency claim is forced, not hoped for (Rule 10); no tunable is involved (Rule 1).

## Decision

### 1. The guard is one exclusion, in both statements that touch the item

`run` touches `public.job_items` in two statements: the read of the item (`SELECT campaign_id …`, label J1 in the platform's `db/module-statements.txt`) and the `INSERT … SELECT` that freezes it (J2).
Both carry the exclusion, as named constants in `internal/platformapi/store.go` (`jobItemReadSQL`, `jobItemFreezeSQL`):

```sql
-- J1:  SELECT campaign_id, status IS NOT DISTINCT FROM 'cancelled' FROM public.job_items WHERE id = $1 AND user_id = $2
-- J2:  … FROM public.job_items ji WHERE ji.id = $1 AND ji.user_id = $2 AND ji.status IS DISTINCT FROM 'cancelled' RETURNING id
```

It is **one exact value**, not an allow-list: every other status the table permits runs as it always did, the old default `pending` included. It is **NULL-safe** on purpose (`IS [NOT] DISTINCT FROM`,
never `<>`): the fixture tables in this repository declare `status` without a default, and `status <> 'cancelled'` is NULL for them, which would silently drop the row. A table test runs every kind of value.

### 2. Why atomic with the creation, and where that stops

J2 evaluates the status and creates the row in **one statement with one snapshot**; there is no instant between the check and the insert for a marker to land in. J1 alone would not do: it is a
separate statement, and a marker the platform commits between J1 and J2 would slip through. A forced interleave tests exactly that (`TestRunCancelledItem_AMarkerBetweenTheReadAndTheFreezeIsCaughtByTheFreeze`:
the module's own two statements on the module's own role, the marker committed between them, the insert returns no row). When J2 returns no row after J1 found the tenant's item, `createJob`
looks again (a fresh statement in the same transaction) to say which refusal is true: cancelled gives `job_item_cancelled`, not found gives the old 404.

**What it cannot do.** The module cannot lock the platform's row (`SELECT … FOR UPDATE/SHARE` needs `UPDATE` privilege, which this module does not hold and must not gain), so a marker the platform commits
*after* J2's snapshot but before the module's transaction commits is ordered after the run: the job exists and so does the marker. That ordering is the platform's to close, with `POST /v1/cancel`,
which stops any job the module holds. It is the same ordering as "run, then mark", and the marker was only ever defined for items that were never submitted.

### 3. The refusal: a new code, status `409`, tenant-scoped

`409` with the additive external code **`job_item_cancelled`**, the module's envelope `{code, message, request_id}` only: no `details[]` (the closed `details[].issue` vocabulary gains no slug), the internal
reason (`job_item_cancelled_at_read` / `…_before_insert`: which statement saw the marker) logged against the request id and never serialized. `codeStatus` gains one entry, so `describe.error_codes[]`
publishes it with its status and the count in `api-contract.md` moves seven → eight (the `contract_drift` gate holds the number).

- **Why `409`.** The request is well-formed and names the caller's own item; what refuses it is the item's *state*. That is the family `run` already answers `409 conflict` for (`user_campaign_active`,
  `job_item_already_accepted`). `400 validation_failed` is for wrong fields, and `404` means "not yours or not there".
- **Why a new code and not an internal reason under `conflict`.** Callers cannot read internal reasons, and the two refusals call for opposite actions: `user_campaign_active` is "retry later", a
  cancelled item is "never retry". A client that does not know the code degrades by status to `conflict`, whose handling for this route is "do not retry unchanged": correct.
- **Tenant scoping is unchanged.** Both statements keep `user_id = $2`. Another tenant's cancelled item matches no row at J1: it is the plain `404 not_found` of an unknown id, with nothing in the
  answer that mentions the state. Only the owner learns the item is cancelled.
- **It is checked before the other-campaign rule.** A cancelled item is refused as such whatever else the tenant has running, so the answer is about the item.

### 4. Which wins when the item already has a job: the replay

The existing-job lookup is the first statement of `createJob` and returns before the item is read, so a job accepted before the marker keeps answering `200` with its current state however the item
is marked later: it already ran, and the marker guards the *creation* of a job, nothing else. A job the module holds is stopped by `POST /v1/cancel`, not by the marker, and the claim path does not
read `public.job_items` at all. The one interleave where the guard could contradict this (a first run created the job and committed while a second, past its own lookup, waited on the per-user lock,
and the platform marked the item in between) also answers the replay: `replayOrRefuseCancelled` looks for the job before it refuses. Both are tested (`…AReplayOfAnItemThatAlreadyRanStaysTheReplay`,
`…AJobThatAppearsWhileTheRunWaitsBeatsTheMarker`, each with its no-job control).

### 5. The pre-flight requires the column

`db/preflight/check_platform_tables.sql` now refuses a `public.job_items` without a `status` column, for the reason it already refuses one without `rendered_text`: every run would otherwise answer `500`.
The platform has had the column since its first migration, so this refuses only a wrong deployment order.

## Consequences

- No migration, no config key, no column, no grant, no new enum value, no route; one external code, one preflight check, two statements changed. Module 3 (`coldmail-send-byo`) is a separate repository
  with its own copy of this work.
- The platform's drift gate `db/module-statements.txt` must carry the new text of J1 and J2 after the pin (the module-side texts above are exact).
- `describe` gains no capability flag: the new code is discoverable in `error_codes[]`, which is derived from the same map the route answers from.
- The guard does not retroactively touch jobs created before it: none of them is looked at again.

## Links

CLAUDE.md Rules 2, 3, 5, 10; ADR-0007 (assumed platform table shapes), ADR-0016 (cancel); `Docs/api-contract.md` "A job item the platform has cancelled";
`internal/platformapi/store.go` (`createJob`), `internal/platformapi/errors.go`; `internal/platformapi/job_item_cancelled_test.go`; `tests/harness/phase15_item_cancelled.sh`.
