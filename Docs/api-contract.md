# API contract (living mirror of Phase 9 §5)

Authoritative source: **Phase 9 §5** + `history/phase-9-contract-and-doc-completions.md`.
This file mirrors the served surface and is verified by the CI `contract_drift` gate
against the Control's registered routes.

## Auth domains (never share a credential)

- **Domain A** — platform-facing (`quote`/`run`/`report`/`describe`): B7 (Phase 9 contract
  completion) — this surface is called **only by the platform**, service-to-service, over the
  **private network**. Authentication is the **platform service token**,
  `Authorization: Bearer <token>`, stored hashed (bcrypt), constant-time compared, issued/rotated
  by the platform's own service-identity mechanism (out of band to this module). It is **not
  exposed to end users or the public internet** — a control-plane channel between the platform and
  the module, distinct from the operator admin key (CLAUDE.md Rule 6). *(Built in Phase 3 — the
  minimal send path; see the Phase 3 routes below. The surface only mounts when
  `PLATFORM_TOKEN_HASHES` is configured, fail-closed.)*
- **Domain B** — operator (`/v1/admin/*`, incl. `GET /v1/admin/health`): the operator
  `platform_admin` bearer key (Phase 2 §4), env-configured, stored hashed, constant-time compared.
  *(Built in Phase 2 — accounts/pools/config + lifecycle; see the Phase 2 routes below. The Phase 0
  health stub (`/healthz`,`/readyz`) remains unauthenticated.)*
- **Separation invariant (already true, now stated per B7):** the two domains never share a
  credential and never cross-serve — a platform service token cannot reach `/v1/admin/*` and an
  operator key cannot drive `quote`/`run`/`report`/`describe`. Both use the identical
  two-vocabulary error envelope; a missing/invalid credential on either → `401 unauthenticated`.

## The error envelope + the full `error.code` enum (both domains)

Every non-2xx response, on EITHER domain, is exactly this shape — never SQL/SQLSTATE, an internal
reason, a credential, ciphertext, a key id, a stack trace, or an internal hostname:

```json
{ "error": { "code": "validation_failed", "message": "One or more fields are invalid.",
             "details": [ { "field": "smtp_port", "issue": "out_of_range" } ],
             "request_id": "req_01J..." } }
```

`details[]` accompanies field-level rejections — every `validation_failed`, and those
`unprocessable` refusals that can name the field or flag responsible (an immutable field on a
`PATCH`, an illegal account lifecycle transition). It is always optional and always additive:
a client must not require it, and its absence never changes the meaning of `code`.
`details[].issue` ∈ `{required, out_of_range, malformed, not_found, conflict, forbidden_value}`.

**One vocabulary across every surface (the rule a client can build generic per-field messaging on).**
The issue slug distinguishes *why* a field was rejected, and the three rejection classes are never
collapsed into one slug:

| The field was… | `issue` | Example |
|---|---|---|
| absent, `null`, or empty | `required` | `POST /v1/run` with no `user_id`; `POST /v1/quote` with no `recipient_count` |
| present but the wrong TYPE or shape | `malformed` | `user_id: "not-a-uuid"`; `recipient_count: "7"` (a string) |
| present, right type, VALUE outside the allowed domain | `out_of_range` | `recipient_count: -5`; `smtp_port: 99999`; `daily_limit` below the live counter |

A caller must be able to tell "you forgot this field" from "the value you sent is not allowed" — so a
field that WAS supplied is never reported as `required`. A wrong-type value inside an otherwise
well-formed body names the offending field (it is the one class where the JSON parses and exactly one
field is at fault); an UNKNOWN field deliberately gets NO `details[]` entry, because its name is
caller-supplied text and echoing it into a structured field a UI renders is the two-vocabulary hazard
(the `code`/`message`/status are unaffected — still `400 validation_failed`).
*(Both `/v1/quote` behaviours above were fixed 2026-07-28 — before that a negative count reported
`required` and a wrong type reported an empty `details[]`. `details[]` being optional and additive
means neither fix changed the contract's meaning, only its diagnosability.)*

The first row applies to a **required** field. An **optional** field that is absent is not a rejection
at all — but if it is SUPPLIED it is still validated, and a bad value gets the same slug it would get
on a required field. `quote`'s `user_id` is the reference case (fix-plan item 5): omitted → `200`,
`"not-a-uuid"` → `400` with `[user_id:malformed]`. Optional means "you need not send it", never
"anything you send is accepted" — a caller that supplied a typo must be told, not silently given an
answer computed without it.

The full, additive-only `error.code` enum:

| HTTP | `error.code` | When |
|---|---|---|
| 400 | `validation_failed` | Body/query failed field validation (see `details[]`). |
| 400 | `config_ordering_violation` | A config `PUT` would break one of the two ordering invariants (`Docs/config-reference.md`) — enforced at the `PUT` boundary itself (rejected before the value lands) AND independently re-checked at config-LOAD as a defense-in-depth backstop (`Docs/history/open-decisions.md` P9-OD-2, RULED-AND-CLOSED). |
| 401 | `unauthenticated` | Missing/invalid API key/token, either domain. |
| 403 | `forbidden` | Reserved for future scoped roles; unused in V1's single-scope model. |
| 404 | `not_found` | Resource id / config key does not exist, OR belongs to another tenant (no existence disclosure — never `403`). Also an unrouted path, on either domain and on the root mux. |
| 405 | `method_not_allowed` | The path exists but does not serve the request's method. Carries an `Allow` header listing the verbs it does serve. Decided by the mux, so it is answered **before** auth and is credential-independent. |
| 409 | `conflict` | State/RI conflict (delete pool with accounts; duplicate within pool; limit-below-counter; system user unprovisioned; duplicate active campaign for a user). |
| 409 | `job_item_cancelled` | **Additive (ADR-0018).** `POST /v1/run` named a job item the PLATFORM has marked `public.job_items.status = 'cancelled'` (its terminal marker on an item that was never submitted when its job expired, was cancelled or failed). The request is well-formed and the item is the caller's own, but the item is dead: no job row is written, and retrying the same request will keep failing, because the marker is never moved back. Same status as `conflict` (a well-formed request that conflicts with the current state of what it names), a code of its own because the caller must tell "do not retry, ever" from `conflict`'s `user_campaign_active` ("another campaign of yours is running; retry later"). Envelope `{code, message, request_id}` only, no `details[]`. Answered ONLY for an item of the caller's own tenant: another tenant's cancelled item is the plain `404 not_found` of an unknown id. See "A job item the platform has cancelled" below. |
| 422 | `unprocessable` | Well-formed but semantically illegal (illegal state transition, fallback cycle, owner-rule violation). |
| 429 | `rate_limited` | Admin rate limit — off by default in V1. |
| 500 | `internal_error` | Unexpected. Generic message only; reason in logs. |
| 503 | `paused` | The dispatch rung is at `refuse_new` or `stopped`, so `POST /v1/run` will not accept new work (fix-plan item 12, `send_managed_0025`). Distinct from `409 conflict`: a conflict is about THIS request (a duplicate, a limit, an already-active campaign) and retrying it unchanged will keep failing; `paused` is about the MODULE's current condition and the identical request succeeds once an operator raises the rung. That is why it is `503` and not `409` or `422` — it is the status whose retry semantics are "later, unchanged". The two deeper rungs are the only ones that refuse; `serving` and `accept_and_defer` both still accept (`accept_and_defer` deliberately keeps intake open while sending stops, so a halt loses no submissions). `/v1/quote` is NEVER gated by the rung. |

### The envelope covers ROUTING failures too, not only handler failures

`request_id` is mandatory on every error — including the two the HTTP router decides before any
handler or credential check runs. Until 2026-08-04 that clause was false: `net/http.ServeMux`
answered a wrong verb and an unrouted path with its own `405 Method Not Allowed` / `404 page not
found` as `text/plain`, with no `code` and no `request_id`, so a client branching on
`body.error.code` for every non-2xx nil-deref'd depending on which path or verb it got wrong.
No gate noticed, because the route probes call each path with its method-appropriate verb only.
Both now leave through the same envelope as every other error (fix-plan item 7b / audit D17):

| Request | Reply |
|---|---|
| a verb the path does not serve | `405 method_not_allowed` + `Allow: <verbs>` |
| a path no surface serves | `404 not_found`, no `Allow` |
| a documented path whose surface is unmounted (its credential unconfigured, fail-closed) | `404 not_found` — the root mux answers, since the surface is absent |

Properties a client may rely on:

- **Both are unauthenticated**, exactly as the plain-text replies were. The router decides before the
  credential is inspected, so the answer is identical with a valid key, an invalid one, or none. This
  discloses no more than the surface already did (a mounted route answers `401`, a missing one `404`);
  only the SHAPE of the reply changed. It is unrelated to the cross-tenant rule, which is about DATA:
  another tenant's job id is still `404`, never `403`.
- **`Allow` appears on a `405` and never on a `404`** — a `404` must not imply the path exists under
  some other verb. `Allow` advertises `HEAD` wherever `GET` is served, because a `GET` route answers
  `HEAD`.
- **The path is never echoed** into the body, and a wrong verb on a wildcard route reports the
  *pattern* internally, never the caller's id. The message is the fixed sentence for the code.
- **Trailing slashes and case are not routes.** `POST /v1/quote/` and `/v1/QUOTE` are `404`, not
  `405`: `/v1/quote` is the served path and neither of those is it.

## Phase 0 served routes (SKELETON only)

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET | `/healthz` | none (Phase 0 stub) | liveness |
| GET | `/readyz` | none (Phase 0 stub) | readiness: DB reachable AND singleton lock held (true state) |

Both answer `200` with `{"status":…,"at":"<rfc3339>"}`. `/readyz` adds the platform's readiness
envelope — `{"status":"ready"|"not_ready","checks":{"<dependency>":bool},"at":"<rfc3339>"}` — and
answers `503` when any check is false. This module's checks are `db` and `singleton_lock`; the names
live inside `checks{}` precisely so a cross-module consumer can walk the map without knowing which
module it is talking to. The same two booleans are ALSO present at the top level, unchanged, because
`operator-runbook.md#monitoring-and-alerting` §2 tells a live uptime monitor to alert on them there; both copies derive from the
same values. `/healthz` carries no `checks` — it checks nothing, and is 200 even with every
dependency down.

Worker-link channel (mTLS, client cert required; token is the authorization authority):

| Method | Path | Auth | Purpose |
|---|---|---|---|
| POST | `/v1/worker/register` | mTLS client cert + registration token | worker registers (id + one-time token) |
| POST | `/v1/worker/heartbeat` | mTLS client cert + prior registration | worker heartbeat |

> Two-vocabulary rule: error envelopes carry only `{code}` (Phase 0) — no internal reason,
> SQL, credential, or hostname. Additive-only: these routes never rename; later phases add.

## Phase 2 served routes — operator admin API (Domain B)

All under `/v1/admin/*`; every route requires the operator `platform_admin` bearer key
(`Authorization: Bearer <key>`, hashed + constant-time compared). Missing/invalid key →
`401 unauthenticated`. The surface only mounts when `ADMIN_API_KEY_HASHES` is configured
(fail-closed). Error envelopes carry ONLY `{code, message, details[], request_id}` — never an
internal reason, SQL, SQLSTATE, credential, ciphertext, key-id, or internal hostname (§1.2 of
`history/phase-2-account-management.md`). Additive-only: these routes never rename; later phases add.

**Accounts** (`send_managed.accounts`; `smtp_secret` is write-only — reads expose only `has_credential`):

| Method | Path | Purpose |
|---|---|---|
| POST | `/v1/admin/accounts` | create an account (encrypt-on-write credential intake) |
| GET | `/v1/admin/accounts` | list (cursor paginated, see "Pagination cursors"; filters `pool_id`/`paused`/`quarantined`/`disabled`/`user_id`) |
| GET | `/v1/admin/accounts/{id}` | read one |
| PATCH | `/v1/admin/accounts/{id}` | update (omit `smtp_secret` = unchanged, structural) |
| DELETE | `/v1/admin/accounts/{id}` | hard delete → `204`. The audit row survives: `send_managed.job_events` and `send_managed.account_events` rows for the account are KEPT, with their `account_id` set to NULL by the FK and every other column byte-unchanged (`send_managed_0024`, ADR-0012). Deleting a **worker** behaves the same way (`box_id` → NULL). *Historical note: from Phase 1 through Phase 10 this returned `500` for any account that had ever been assigned a job — `job_events`' two `ON DELETE SET NULL` FKs were blocked by its unconditional append-only trigger. Fixed 2026-07-29 by `send_managed_0024`; nothing was ever dropped or corrupted, the delete simply aborted atomically. If you see a `500` here, check that migration `0024` is applied* |
| GET | `/v1/admin/accounts/{id}/events` | read the account audit trail (cursor paginated) |

### `POST /v1/admin/accounts` request body

The admin surface decodes **strictly** (`DisallowUnknownFields`) — an unrecognised or misspelled
field name is a hard `400 validation_failed`, not a silently ignored key. So the field set matters:

| Field | Required | Type | Notes |
|---|---|---|---|
| `pool_id` | **yes** | uuid | The account's pool. `user_id` is *derived* from the pool — never sent |
| `smtp_host` | **yes** | string | |
| `smtp_username` | **yes** | string | |
| `smtp_secret` | **yes** | string | **Write-only.** Encrypted on write; never returned by any read. Reads expose `has_credential` only |
| `from_address` | **yes** | string | |
| `smtp_port` | no | int | Defaults per the module's port handling (587/25 STARTTLS, 465 implicit TLS) |
| `from_name` | no | string | |
| `daily_limit` | no | int | Defaults to `daily_limit_default`; capped by the `DailyLimitCeiling` bound |

`PATCH /v1/admin/accounts/{id}` takes the same fields, all optional — and **omitting `smtp_secret`
leaves the stored credential unchanged**, which is structural rather than a convenience: there is no
way to read a credential back, so a partial update cannot round-trip one.

`POST /v1/admin/pools` takes `kind` (**required**, `shared`\|`dedicated`) and `name` (**required**),
plus optional `owner_user_id`, `routing_strategy`, `fallback_pool_id`, `enabled`. `kind` and
`owner_user_id` are immutable after creation.

**Account lifecycle transitions** (manual, audited — one `account_events` row each; `actor='admin'`):

| Method | Path | Purpose |
|---|---|---|
| POST | `/v1/admin/accounts/{id}/quarantine` | `quarantined = true` |
| POST | `/v1/admin/accounts/{id}/unquarantine` | `quarantined = false` |
| POST | `/v1/admin/accounts/{id}/disable` | `disabled = true` |
| POST | `/v1/admin/accounts/{id}/enable` | `disabled = false` |
| POST | `/v1/admin/accounts/{id}/pause` | `paused = true, pause_reason = 'manual'` |
| POST | `/v1/admin/accounts/{id}/unpause` | clears only a `pause_reason='manual'` pause |

A refused transition is `422 unprocessable` with **no** `account_events` row written (the
precondition is checked before the write). The refusal is diagnosable without a log dive: the
`message` is a curated sentence specific to the precondition that failed, and `details[]` carries
one entry naming the blocking flag (`quarantined`/`disabled`/`paused`, or `pause_reason` when the
pause exists but is not `manual`) with `issue: "conflict"`. The seven refusals are mutually
distinct — asserted behaviorally, not by convention. Flag names are already public in the account
read model's `status` object, so this discloses nothing new and the two-vocabulary rule still holds:
the internal reason (`already_in_state:*`, `not_in_state:*`, `not_manual_pause`) stays log-only.

**Pools** (`send_managed.pools`; `user_id` derived from `kind`, never a request field):

| Method | Path | Purpose |
|---|---|---|
| POST | `/v1/admin/pools` | create (shared/dedicated; owner rules; fallback cycle check) |
| GET | `/v1/admin/pools` | list (cursor paginated, see "Pagination cursors"; filters `kind`/`owner_user_id`/`enabled`/`user_id`) |
| GET | `/v1/admin/pools/{id}` | read one |
| PATCH | `/v1/admin/pools/{id}` | update (`kind`/`owner_user_id` immutable) |
| DELETE | `/v1/admin/pools/{id}` | delete (RESTRICT if it still has accounts → clean 409) |

**Config** (`send_managed.config`; JSONB `{"v": …}` unwrapped/rewrapped; only `value` writable).

The `PUT` request body is `{"value": <v>}` — the bare JSON value at `value`, **not** the stored
`{"v": …}` envelope, which is an internal storage detail the API unwraps on read and re-wraps on
write. `<v>` is typed per the key's `value_type` (`integer` → a JSON number, `boolean` → `true`/
`false`, `string`/`enum` → a JSON string, `json` → an object). A value of the wrong type is
`400 validation_failed`; the key's `value_type` and legal range are in
[`config-reference.md`](./config-reference.md), which is the only place values are documented:

| Method | Path | Purpose |
|---|---|---|
| GET | `/v1/admin/config` | read all keys |
| GET | `/v1/admin/config/{key}` | read one (unknown → 404) |
| PUT | `/v1/admin/config/{key}` | update one (`value_type` + semantic validation). **Config-ordering invariants (`Docs/history/open-decisions.md` P9-OD-2, RULED-AND-CLOSED):** for the four keys with a documented ordering counterpart (`smtp_operation_timeout_sec`/`job_max_processing_time_sec`, `box_outcome_buffer_ttl_sec`/`startup_reconnect_window_sec`), this `PUT` validates the RESULTING pair against the counterpart's LIVE current value BEFORE writing — a write that would invert either invariant is rejected with `400 config_ordering_violation`, naming the conflicting counterpart key, its current value, and the required relation; the bad value never lands. Read-check-write happens in ONE transaction under an advisory lock that serializes all config writes, so two *concurrent* PUTs to the two halves of one pair cannot both pass (one succeeds, one is rejected) — see `Docs/config-reference.md`. The config-LOAD path independently re-checks the same invariant on every tick as a defense-in-depth backstop. Widening BOTH keys of a pair upward requires ordering the two `PUT`s (raise the boundary key first). |

## Phase 9.5 served routes — observability (Domain B)

Same operator admin auth as the routes above (`Authorization: Bearer <admin key>`).

| Method | Path | Purpose |
|---|---|---|
| GET | `/v1/admin/health` | read-only operability snapshot (§3 B3): dispatch cadence/pause state, queue counts by state, worker liveness, per-account-status summary, per-pool eligibility headroom, error-class counts over a rolling window, the auto-quarantine shadow-mode summary, and active alert conditions (§4 B4) — all derived from existing tables, no new persisted state |

### `GET /v1/admin/health` response fields

The authoritative field list (`internal/adminapi/health_handler.go`'s `healthResponse`). Every
top-level block is always present; `errors_last_window` always carries all six `error_class` keys
even when a class did not fire, so a poller can index it by name unconditionally.
`oldest_active_heartbeat_age_sec` is the one omittable field (absent when no worker is active).
For how to *interpret* these numbers, see [`operator-runbook.md`](./operator-runbook.md).

| Field | Type | Notes |
|---|---|---|
| `generated_at` | string (RFC 3339 UTC) | when the snapshot was computed |
| `window_sec` | int | the rolling window all `*_last_window` fields cover (`health_metrics_window_sec`) |
| `dispatch.dispatch_paused` | bool | **RETAINED (Rule 5), meaning widened by fix-plan item 12 (`send_managed_0025`): "the effective rung is not `serving`"** — true when `dispatch_enabled=false` OR `dispatch_mode` is any of the three paused rungs. Every input that made it true before still does; what changed is that it no longer reads `false` while the Control is halted by the newer dial |
| `dispatch.dispatch_rung` | string | **ADDITIVE, fix-plan item 12 (`send_managed_0025`).** `serving` \| `accept_and_defer` \| `refuse_new` \| `stopped` — the rung the Control is ACTUALLY at, i.e. the composition of both dials (max severity, with `dispatch_enabled=false` acting as a FLOOR of `accept_and_defer`), never the raw value of the `dispatch_mode` row. An unrecognized mode is reported as `accept_and_defer` because that is what the Control does with it; echoing a garbage string back would tell an operator their pull landed when it did not. Three of the four rungs are "paused" and they differ in whether intake and the reclaim sweep still run, which is exactly what `dispatch_paused` alone cannot express. The two fields can never disagree — `dispatch_paused == (dispatch_rung != "serving")` is asserted directly. **This endpoint fails CLOSED on an unreadable `dispatch_mode`** (`500`, not a guessed rung): a surface whose entire job is stating the system's condition must not invent one field, since an operator acts on what it says — the deliberate opposite of `/v1/run`'s fail-open intake gate |
| `dispatch.ticks_per_min` | float | observed dispatch cadence |
| `dispatch.sends_last_window` | int | sends completed inside `window_sec` |
| `dispatch.send_rate_per_min` | float | derived from the two above |
| `queue.{queued,assigned,sending,sent,failed,bounced,cancelled}` | int | `COUNT(*) GROUP BY state` over `send_managed.jobs` — one field per `job_state` (`cancelled` added with `send_managed_0027`, additive) |
| `queue.waiting_for_capacity` | int | queued jobs whose resolved pool chain has ZERO eligible accounts. **Not an error state** |
| `workers.{active,stale,disabled}` | int | counts by `box_status` |
| `workers.oldest_active_heartbeat_age_sec` | int, **omitted** when no active worker | staleness of the least-recently-heard-from active worker |
| `accounts.{healthy,paused,quarantined,disabled,at_daily_limit}` | int | per-status summary; `at_daily_limit` is derived, not a status |
| `pools[]` | array | `{pool_id, kind, eligible_accounts, headroom}` — `headroom` is a word, not a number |
| `errors_last_window` | object | `{bounce_permanent, transport_4xx, auth_failure, throttle, timeout, unknown}` → int. Always all six keys. Counts **error transitions only** — see the note below |
| `shadow.autoquarantine_mode` | string | `off` \| `shadow` \| `enforce` |
| `shadow.would_quarantine_count` | int | shadow-mode decisions inside the window |
| `shadow.recent[]` | array | `{account_id, score, threshold, at}` |
| `active_conditions[]` | array | `{condition, severity, detail{}, since}` — empty array, never null. `severity` is `critical` for all three V1 conditions |

**`errors_last_window` counts one failure once.** It counts `send_managed.job_events` rows in the window
that are *error transitions* — a terminal `failed` or `bounced`, or a **requeue** (a non-genesis
transition back to `queued`). Forward progress (`queued→assigned`, `assigned→sending`) and success
(`sending→sent`) are never counted, so the number is a count of *failures*, not of rows that happen to
carry a class. Read it as incident size: one failing send contributes exactly 1, no matter how many
times that job is later retried and eventually succeeds.

> Until `send_managed_0022` this was not true. `send_managed_0008`'s triggers copied the job row's **sticky**
> `last_error_class` onto every event, so a single requeue tagged four rows — the requeue plus the
> `queued→assigned`, `assigned→sending`, and `sending→sent` that followed — and this field reported
> `{"unknown": 4}` for one failure. `send_managed_0022` gates the trigger; `queryErrorsInWindow` also filters
> on the transition shape, so the count is correct even over rows an older trigger already wrote
> (`job_events` is append-only and was deliberately not rewritten). Note the two-sided consequence: a
> database still carrying pre-`send_managed_0022` rows returns the correct count from this endpoint, but a
> **hand-written** `COUNT(*) WHERE error_class IS NOT NULL` against `job_events` will still over-count
> on those old rows. Filter on the transition shape in ad-hoc queries too. Pinned by
> `TestHealth_ErrorsLastWindowCountsOnlyErrorTransitions` and
> `TestJobEvents_ErrorContextOnlyOnErrorTransitions`.

### Alert webhook payload (outbound, `alert_webhook_url`)

Not a served route — an outbound POST across a trust boundary, listed here because it is a contract
a receiver depends on. Fires on the **rising edge** of a condition, deduped by
`(condition, subject.id)` until it clears; there is no all-clear POST. Shape:
`internal/adminapi/health_alerts.go`'s `webhookPayload`.

| Field | Type | Notes |
|---|---|---|
| `condition` | string | `pool_exhausted` \| `account_quarantined` \| `worker_death` |
| `severity` | string | `critical` |
| `subject` | object | `{type, id}` — the id of the pool / account / worker the condition is about |
| `detail` | object | condition-specific counts and ids only |
| `fired_at` | string (RFC 3339 UTC) | rising-edge timestamp |
| `module` | string | constant module identifier, so a shared receiver can route |

Deliberately absent, per CLAUDE.md Rule 5 (the webhook is untrusted outbound egress): no message
content, no recipient address, no credential, no internal reason string, no SQL/SQLSTATE, no
internal hostname. A receiver gets condition codes, subject ids, and timestamps — nothing else.
Transport bounds (a 5-second client timeout, 3 attempts, then dropped) are code constants, not
config keys: see `config-reference.md`'s hardcoded-bounds note.

## Phase 3 served routes — platform-facing API (Domain A)

The end-user surface for the minimal send path. Every route requires the platform service token
(`Authorization: Bearer <token>`, hashed + constant-time; distinct from the operator key).
Missing/invalid token → `401 unauthenticated`. The surface only mounts when `PLATFORM_TOKEN_HASHES`
is configured (fail-closed). Error envelopes carry ONLY `{code, message, details[], request_id}` —
never SMTP text, the worker's `error_reason`, an internal reason, SQL/SQLSTATE, a credential, or an
internal hostname (two-vocabulary rule). Additive-only: these routes never rename; later phases add.

> **Per-tenant isolation is ENFORCED (OD-25, RULED option b).** Every platform request carries an
> explicit tenant selector — `user_id` (a UUID): `run` in the body, `report` in the query. The
> module scopes every `send_managed.jobs` read/write `WHERE user_id = <tenant>`. A `run` for a
> `job_item_id` **owned by another tenant**, or a `report` for a `job_id`/`job_item_id` belonging to
> another tenant, returns the SAME `404 not_found` as a non-existent id (never `403`) — so a caller
> can neither read nor confirm the existence of another tenant's jobs. "The same" means the same
> `code`, `message`, AND `details[]`: `report`'s not-found names **the selector the caller sent**
> (`job_id` for a `?job_id=` lookup, `job_item_id` for a `?job_item_id=` lookup), which echoes back
> the caller's own input and so discloses nothing about the row — a cross-tenant miss and a wholly
> nonexistent id remain byte-identical apart from `request_id`. Both halves are asserted together
> behaviorally, since making the error more specific is exactly how existence disclosure gets
> introduced. A missing/malformed
> `user_id` → clean `400 validation_failed`. This is module-level defense-in-depth: even a
> platform-side bug that passes the wrong `user_id` cannot cross tenant boundaries here.

| Method | Path | Purpose |
|---|---|---|
| POST | `/v1/quote` | recipient count → cost (Phase 9 §1, finalized: `cost = recipient_count × unit_price_credits`, unit read LIVE from `send_managed.config`) — response adds the additive `unit_price_credits`/`tier` fields so the platform's preview/confirm-cost step can show the caller why the number is what it is; pure, side-effect-free, idempotent — reserves nothing and creates no job. **`recipient_count` rejections are distinguishable** (see the `details[]` note above): absent/`null` → `required`; present-but-negative → `out_of_range`; wrong JSON type → `malformed` naming the field. `0` is a VALID count (`cost: 0`), not a rejection. **`user_id` is OPTIONAL, ACCEPTED, AND IGNORED** (additive request field, audit finding **D4**/fix-plan item 5): this module's cost is `recipient_count × unit_price_credits` with no tenant term, so `user_id` cannot and must not change the answer — supplying it returns a **byte-identical** response to omitting it, which is pinned by a test rather than merely documented. It exists so ONE request body works against both senders: module 3's `quote` REQUIRES `user_id` (its answer is a per-user feasibility assessment), both modules decode with `DisallowUnknownFields`, and before this field there was no body both accepted. **Validated if present, never required:** a well-formed-but-unknown UUID is accepted (no tenant lookup — `quote` must not become an existence oracle), a malformed one is `400 validation_failed` with `details[]` = `[user_id:malformed]`, the same slug module 3 and this module's own `run`/`report` use; `""` is treated as absent. Making it required would break existing callers, which additive-only forbids |
| POST | `/v1/run` | accept a job — body `{job_item_id, user_id}` (both UUIDs; `user_id` = owning tenant, REQUIRED) → create one `send_managed.jobs` row, return `202` immediately (async kickoff; never blocks on the send). The `job_item_id` must belong to `user_id` (else `404 not_found`). Duplicate `job_item_id` for the same tenant → clean `200` with the existing job (idempotent; never a raw `23505`). **A job item the platform has marked cancelled (`public.job_items.status = 'cancelled'`, ADR-0018) is refused with `409 job_item_cancelled` and creates ZERO job rows** — unless it already has a job, in which case the replay above wins (see "A job item the platform has cancelled"); any other status runs exactly as before. **One active campaign per user (Phase 4 §8, P4-7):** if `user_id` already has a DIFFERENT campaign active (any non-terminal job), the run is rejected outright with `409 conflict` (internal reason `user_campaign_active`) and creates ZERO job rows — enforced under a per-user Postgres advisory lock so concurrent attempts are genuinely serialized, not racy. **Fix-plan item 12 (`send_managed_0025`) — the dispatch rung gates intake at the two DEEPEST rungs only:** at `refuse_new` or `stopped` this route returns `503 paused` and creates ZERO job rows; at `serving` and `accept_and_defer` it accepts normally. Keeping intake open at `accept_and_defer` is the point of that rung existing — an operator halting sending should not also start losing customer submissions. The gate sits AFTER field validation, so a malformed body still gets its `400 validation_failed` rather than being masked by the pause (a caller must be able to fix their request during a halt), and BEFORE job creation, so a refusal is genuinely lossless rather than a row written then rejected. It fails **OPEN**: an unreadable, absent, or unrecognized `dispatch_mode` accepts the submission and logs at `level=error`, because refusing a submission may lose customer work permanently while accepting one that then sits queued is recoverable — the opposite disposition from `/v1/admin/health`, which fails closed (see its field table below). Note the asymmetry with the Control: a paused rung stops the dispatch loop from CLAIMING, so accepted work waits rather than sends |
| GET | `/v1/report` | reflect a job's state — `?user_id=<uuid>` (REQUIRED tenant selector) plus `?job_id=` or `?job_item_id=`: returns `state`, `provider_message_id` (when `sent`), `completed_at`, `attempt_count`, and — additive, M2-G1 — **`reason`** and **`error_class`** (see "Why an item is in its state" below) — clean external state only. **`provider_message_id`/`completed_at` are OMITTED (key absent, not `null`) until set** — a UI must check for key presence, not for `null`, on this single-job shape. A job owned by another tenant → `404 not_found` (no existence disclosure). **Phase 5 (§5.4):** a job WAITING for capacity — its only accounts self-recovering (throttle/daily-limit paused), or an unconfigured shared-pool chain — reads as clean pending `state:"queued"` (never `failed`, never an error, even if it waits until the next daily reset); a job whose entire resolved pool is truly exhausted (all accounts quarantined/disabled/manual-paused) reads `state:"failed"` with `reason:"pool_exhausted"`; a job that has failed its SMTP attempts `job_max_failed_attempts` times (or whose first failed attempt is `job_failed_max_age_sec` old) also reads `state:"failed"`, with `reason:"attempts_exhausted"` — **`failed` has TWO writers since `send_managed_0028`, and `reason` is how a caller tells them apart.** Only the vocabulary NAME is surfaced: which accounts, the SMTP text and every other internal detail are NEVER surfaced — two-vocabulary rule. **Phase 6 (§2):** a job RECLAIMED from a dead/hung worker (heartbeat-miss or lease-expiry) returns to clean pending `state:"queued"` with an incremented `attempt_count` (saturating) — the internal reclaim reason (`worker heartbeat missed`/`lease expired`, `actor='reclaim_loop'`) stays internal and is never surfaced; a reclaim of a job that was `sending` counts as a failed SMTP attempt toward the attempt cap (`job_max_failed_attempts`), so a persistently-reclaimed job now ends `failed`/`attempts_exhausted`; the reclaim of a job that was only `assigned` (never reached a worker) counts for nothing. **B8 (Phase 9 contract completion) — `?campaign_id=<uuid>` mode:** when `campaign_id` is present (instead of `job_id`/`job_item_id`), `report` returns the CAMPAIGN-scoped aggregate shape below rather than the single-job shape. |
| POST | `/v1/cancel` | **stop a campaign** (M2-G3) — body `{campaign_id, user_id}` (both UUIDs; `user_id` = owning tenant, REQUIRED, exactly as on `run`/`report`). Every **not-yet-claimed** item (`state:"queued"`) of that tenant's campaign becomes the new TERMINAL state **`cancelled`** (one `job_events` row each, `completed_at` set); items already `assigned`/`sending` are NOT touched in state — they **finish and report truthfully (sent / bounced / their failure path) exactly once**, and if their attempt fails they end `cancelled` instead of returning to `queued`. Response `200` `{"campaign_id","cancelled": n, "in_flight": m, "already_terminal": k}`: the campaign's position AFTER the call — `cancelled` = items in state cancelled, `in_flight` = assigned + sending (still finishing), `already_terminal` = sent + failed + bounced. **Idempotent:** a repeat call finds nothing left to cancel, changes and writes nothing, and answers the same numbers. A campaign that is **foreign or unknown** answers the SAME empty `200` `{cancelled:0, in_flight:0, already_terminal:0}` as one with nothing in it (the campaign report's own rule; never a cross-tenant existence signal). Errors as the sibling routes: `400 validation_failed` (`details[]` = `campaign_id`/`user_id` with `required`/`malformed`), `401 unauthenticated`, `405 method_not_allowed` (`Allow: POST`). **Not gated by the dispatch rung** — a tenant can stop its campaign at every rung, `stopped` included. A cancelled item can never be claimed again and never re-run under the same `job_item_id` (a repeat `run` answers the existing job, now `cancelled`). Acts on the items that exist when it runs: a `job_item` submitted for the same campaign afterwards is new work. Implemented in `internal/platformapi/cancel.go`; design in ADR-0016. **A cancel also ENDS a pause** (below): after it flags and cancels the campaign's items it deletes the campaign's pause, so a cancelled campaign is never `paused`. |
| POST | `/v1/pause` | **hold one campaign** (send_managed_0031, additive) — body `{campaign_id, user_id}` exactly as on `/v1/cancel`. While a campaign is paused its **unclaimed** (`queued`) items are not claimed by any worker; **no item changes state** (pending stays pending, no `job_events` row), items already `assigned`/`sending` **finish and report once** as usual, and a resume lets the campaign continue where it stopped. Response `200` `{"campaign_id","paused","changed","state","queued","in_flight","terminal"}`; **idempotent**; foreign/unknown campaign = the same empty `200` as cancel's. Full answers, the cancelled/finished cases and the guarantees: [Pause and resume a campaign](#pause-and-resume-a-campaign-post-v1pause-post-v1resume--send_managed_0031-additive). Implemented in `internal/platformapi/pause.go`; design in ADR-0017. |
| POST | `/v1/resume` | **let a paused campaign continue** (send_managed_0031, additive) — same body and response shape as `/v1/pause`. Deletes the stored pause; the dispatcher claims the campaign's queued items on its next tick. A resume of a campaign that is not paused is a `200` no-op (`changed:false`) that writes nothing. Never changes an item's state: it **cannot un-cancel anything**. Not gated by the dispatch rung. |

**B8 — the campaign-scoped `report` response** (`GET /v1/report?campaign_id=<uuid>&user_id=<uuid>`),
derived ENTIRELY from `send_managed.jobs` state counts + existing per-job fields — no new state, no
schema change:

```jsonc
{
  "campaign_id": "…",
  // B1, WIDENED by fix-plan item 12 (send_managed_0025): "the effective dispatch rung is not
  // `serving`", which is the union of BOTH dials — `dispatch_enabled=false` OR a `dispatch_mode` of
  // `accept_and_defer`/`refuse_new`/`stopped`. Before item 12 this read the boolean alone, so it
  // reported `false` (i.e. "sending normally") while the Control was halted by the newer dial — a
  // field that says nothing is wrong during an outage. RETAINED and never removed (Rule 5); the
  // boolean simply cannot name WHICH of the three paused rungs is pulled, and this campaign shape
  // deliberately does not add the string (that is the operator surface's job — see
  // `dispatch.dispatch_rung` in the health field table) — a tenant does not administer the
  // module's rung.
  "dispatch_paused": false,

  // ADDITIVE (send_managed_0031): THIS campaign's own pause — true from a POST /v1/pause until a POST /v1/resume or a
  // POST /v1/cancel. A DIFFERENT thing from `dispatch_paused` above, which is the OPERATOR-wide dispatch rung and says
  // nothing about one campaign; the two are independent and both can be true at once. `paused` is the stored flag, read the
  // same way (false) for a foreign or unknown campaign. Nothing else in this response changes meaning when it is true: the
  // campaign's queued items still read `pending` (or `waiting_for_capacity`) — see "Pause and resume a campaign".
  "paused": false,

  "totals": {
    "total": 5000,
    "sent": 4100,
    "bounced": 210,                   // terminal, recipient-fault, billable
    "failed": 3,                      // terminal: pool exhaustion OR the attempt cap (see item reason); not charged
    "in_flight": 20,                  // assigned + sending
    "pending": 667,                   // queued and currently dispatchable
    "waiting_for_capacity": 0,        // queued but zero eligible account right now
    "cancelled": 0                    // terminal; stopped by POST /v1/cancel (send_managed_0027) — never charged
  },

  "progress": {
    "terminal": 4313,                 // sent + bounced + failed + cancelled
    "fraction_complete": 0.8626,      // terminal / total
    "is_complete": false              // true iff terminal == total
  },

  "items": {                          // paginated per-job detail, cursor-paginated
    "results": [
      { "job_item_id": "…", "state": "sent",
        "provider_message_id": "…", "completed_at": "…", "attempt_count": 0,   // a send that succeeded at the first try reports 0 (see "What `attempt_count` counts")
        "reason": null, "error_class": null },        // M2-G1: ALWAYS present, null when empty
      { "job_item_id": "…", "state": "failed",
        "provider_message_id": null, "completed_at": "…", "attempt_count": 3,
        "reason": "attempts_exhausted", "error_class": "unknown" }
    ],
    "next_cursor": "opaque-cursor-or-null",
    "page_size": 100
  }
}
```

The three-way billing-relevant distinction a UI can render WITHOUT reading internal state-machine
docs: `waiting_for_capacity` (still pending, no eligible account right now — a job here is
`state:"queued"` at the per-item level, **never** shown as failed), `failed` (terminal — true pool
exhaustion or the attempt cap; the message never reached the world, so not charged; the item's
`reason` says which), `bounced` (terminal, recipient-permanent 550 — billable), `cancelled`
(terminal, stopped by `POST /v1/cancel` — never charged). `waiting_for_capacity` is an AGGREGATE count distinction on top of the same
`state:"queued"` per-job value (§6.4's rule that a waiting job renders as clean pending) — never a
new per-job state. A `campaign_id` that belongs to another tenant, or does not exist, returns a
clean EMPTY report (`total:0`) rather than `404` — a `campaign_id` is not a single-resource
identity the module allocates (the platform mints it), so "zero jobs under this id for this
tenant" is the honest answer regardless of whether the id is foreign or simply not yet run; no
cross-tenant existence signal either way (OD-25's principle, extended). Implemented in
`internal/platformapi/campaign_report.go`.

**Items presence semantics (differs from the single-job shape above):** in `items.results`,
`provider_message_id`/`completed_at` are **ALWAYS present as JSON keys**, valued `null` until set
— unlike the single-job `report` shape, where the same two keys are omitted entirely until set. A
UI integrating against both modes must check for `null` here but for key-absence there. (The two additive keys **`reason`** and **`error_class`** are the exception that proves the rule the other way: they are ALWAYS present as keys on BOTH shapes — `null` when there is nothing to say — so a client checks `null`, never absence, for them everywhere.)

**Pagination request parameters** (`items`, cursor-paginated on `(created_at, id)`, same keyset
pattern as the admin list endpoints, §5.1): `?campaign_id=<uuid>&user_id=<uuid>&cursor=<opaque,
from a previous response's next_cursor>&page_size=<int>`. `page_size` defaults to **100** and
clamps to a max of **200**; a missing, zero, negative, or non-numeric `page_size` silently falls
back to the default (never a `400`). `cursor` is opaque (base64) — pass back exactly what
`next_cursor` returned; a bad, malformed or forged `cursor` returns `400 validation_failed` (see "Pagination cursors" below), never a `500`. `next_cursor:null`
means the last page. **The cursor names the LAST item the page returned** (M2-G5): the query fetches `page_size+1` rows only to learn whether another page exists, and the next page starts strictly after the last returned item. Until `send_managed_0028`'s release the cursor was built from the extra row instead, so the item at **every page boundary was skipped** — silently, for any campaign larger than `page_size`; a client that paged a larger campaign before this fix should re-read it. Walking `next_cursor` to `null` now returns exactly the campaign's items, once each, in `(created_at, id)` order (pinned by a multi-page exact-set test with a paired control that reproduces the old behaviour).
| GET | `/v1/describe` | module self-description (Phase 9 §2, finalized): `capabilities` (honest — `sequences:false`, no tracking, `content_variation:true`, and — additive, Phase 3 close-out B3 — **`plain_text_alternative:true`**: the module sends a `multipart/alternative` message when the platform supplies a plain-text part, see "The optional plain-text part" below, and — additive, send_managed_0031 — **`campaign_pause_resume:true`**: the module serves `POST /v1/pause` and `POST /v1/resume` and the campaign report carries `paused`; a client that does not find the key must not call the routes, and — additive, Phase 5 S4, `send_managed_0032` — **`list_unsubscribe:true`**: the module puts `List-Unsubscribe` and `List-Unsubscribe-Post` on the message of a job item that carries an `unsubscribe_url`, see "The per-recipient unsubscribe link" below) + `pricing` (`unit_price_credits` — the SAME live value `quote` multiplies by — and `tiers` — `shared`/`dedicated`, the one real V1 axis, **identical unit price in V1**; dedicated is isolation, not a premium — plus **`cost_fields_inert`** (bool, additive, audit finding **D22**/fix-plan item 5b): `true` when `unit_price_credits` is `0`, i.e. when `quote`'s `cost` is structurally zero rather than computed, so a cost-preview UI can tell "this module does not charge per recipient" from "the price lookup returned 0" — both are `200` with `cost:0` otherwise. Normally `false` here (this module charges, seeded `1`), but `unit_price_credits` is live-retunable with no redeploy, so an operator CAN put this module in that state — and under a declared `flat_per_recipient` model a `0` contradicts the model, which makes the declaration more load-bearing here, not less. **DERIVED from the live value on every request, never hardcoded**; the `unitprice_test.go` zero-retune block is the control that a literal `false` cannot pass) + **`model`** (`"flat_per_recipient"` — this module's own answer, unchanged; now emitted from the same constant the declared set below is built from, so the reported model and the declared set cannot be edited apart) + **`models[]`** (fix-plan item 6 — the platform's whole declared set of pricing models, `{flat_per_recipient, flat_subscription, free}`, ADDITIVE-ONLY per Rule 5; `model` above is always a MEMBER of it. `free` is declared though neither sender reports it, deliberately: the point of publishing the set is that a client writes its branch once and handles a module it has not met yet, so declaring only today's two values would make a third module's launch a client-side code change) + **`vocabularies{}`/`error_codes[]`** (fix-plan item 8 — see the dedicated note below) |

**`GET /v1/describe`'s `vocabularies{}` and `error_codes[]`** (fix-plan item 8) — `capabilities` and
`pricing` told a caller what this module can DO and what it CHARGES, but never which VALUES its
responses can carry, so every UI hardcoded `job_state`, the tier ids, and the `details[].issue` slugs
out of prose documentation. That is the per-module special-casing the alignment effort exists to
remove, and worse: a module ADDING an enum value broke those clients silently, which is the exact
failure additive-only versioning was meant to prevent.

- **`vocabularies{}`** — one entry per value set a Domain A response can carry, keyed by the
  vocabulary's name, each `{source, values[], fields[]}`. `source:"db_enum"` entries are read from
  `pg_enum` **LIVE on every request**, in the type's own `enumsortorder` (the order is part of the
  contract — a client rendering a legend of `queued→assigned→sending→sent` sees it): an operator who
  runs `ALTER TYPE … ADD VALUE` changes what `describe` publishes with **no code edit and no
  redeploy**. Three are published: `job_state` (the only enum both `report` modes put in a body; seven values since `send_managed_0027` — `cancelled` is appended LAST, the six originals keep their places), `error_class`
  (published since M2-G1: the report's items now carry it) and
  `pool_kind` (the tier axis IS the pool-kind axis — `quote.tier` and `pricing.tiers[].id` — so
  `db_enum` is the truthful description of where those ids come from; a test pins both directions
  against the live type, since `describeTiers` writes them as Go literals).
  `source:"module_constant"` entries are the sets with no DB enum behind them (`details[].issue`,
  `pricing.model` and — M2-G1 — **`item_reason`**, the closed set `reason` takes on every report item; a
  test pins it BOTH directions against what the mapping can actually emit, and another against every real
  dispatcher/outcome/reclaim/exhaustion/cancel path), and their `values[]` reference the SAME Go constants the emitting code path uses —
  never a re-typed literal. `fields[]` names the response paths that carry the value; every leaf is
  asserted to be a real JSON field in the production source, so a renamed response field cannot leave
  a dangling path.
  **FOUR of this module's seven schema enums are DELIBERATELY absent**, each with a recorded reason —
  the exclusion list is the bulk of the accounting here, not a footnote on it, because module 2's
  users own neither accounts, pools, nor workers, so most of the schema's vocabularies describe
  infrastructure a tenant can neither see nor act on: `box_status` (worker-fleet state, operator-only),
  `event_actor` (no Domain-A events route in this module),
  `pause_reason` (its OUTCOME is published, as the `waiting_for_capacity` count; the reason is not —
  a tenant cannot unpause an account it does not own), `routing_strategy` (operator-owned pools, so
  there is no per-user settings object to carry it). The accounting is gated in both directions —
  every `send_managed` enum type must be either published or excluded, never both and never neither,
  and an exclusion must carry a substantive reason — so a NEW user-facing enum cannot ship undeclared.
  `details[].issue` declares **FOUR** slugs here, not the six in the union table above: `conflict` and
  `forbidden_value` are `internal/adminapi`'s (config `PUT`s), and `describe` publishes what THIS
  surface can emit, pinned in both directions against the production emission sites.
- **`error_codes[]`** — every code this module can emit with the HTTP status it maps to
  (`[{code, http_status}]`, sorted by status then code), **DERIVED by walking the same `codeStatus`
  map `writeError` resolves a status from**. It therefore cannot list a code the module cannot emit,
  nor omit one it can. This surface emits **eight** (`validation_failed`, `unauthenticated`,
  `not_found`, `method_not_allowed`, `conflict`, `job_item_cancelled`, `internal_error`, `paused`) — a subset of the union
  table above, which also carries
  `adminapi`'s `config_ordering_violation` and the reserved `forbidden`/`unprocessable`/
  `rate_limited`. *(This literal is not left to rot: `contract_drift` reads the number out of this
  sentence and compares it to `codeStatus`, so a ninth code cannot ship without this line moving.
  The count moved five → six on 2026-08-04 when item 7b added `method_not_allowed`, and nothing
  would have caught it staying at five; it moved six → seven on 2026-08-05 when fix-plan item 12
  added `paused` (the dispatch rung ladder, `send_managed_0025`), and the gate went red at the exact
  moment the new code landed; it moved seven → eight on 2026-11-26 when ADR-0018 added `job_item_cancelled`.)* Module 3 emits **nine** at the same `/v1`; the two sets
  differ legitimately (it has a batch endpoint and a rate-limited test button, so it adds
  `unprocessable` and `rate_limited`), and a client that can read both lists needs no
  per-module knowledge to handle either. The status is what makes the list actionable for a client
  meeting an unrecognised code: it degrades by status. The fixed **message is deliberately NOT
  published** — it is operator-facing English rather than a branchable value, and publishing it would
  invite clients to match on message text, the coupling the coded envelope exists to eliminate.
- **`describe` FAILS CLOSED on a vocabulary error**, returning `internal_error` rather than a partial
  set — the deliberate opposite of `unit_price_credits`, which falls back to its seeded default. A
  tunable integer has an honest default; a vocabulary does not, since the only fallback available is a
  hardcoded list, which is precisely the stale-declaration failure this field exists to remove. A
  client told "these are the values" would be misinformed rather than merely unserved, and `describe`
  is a discovery call, not the send path. Per the two-vocabulary rule the offending type name appears
  only in the internal reason logged against the `request_id`, never on the wire.

> The worker↔Control send channel is a THIRD, internal machine-to-machine channel (mTLS, worker-initiated
> persistent stream on the workerlink stream port) carrying
> `register`/`register_ack`/`heartbeat`/`push_job`/`report`/`report_ack`. It is not a platform-facing
> HTTP route and is not part of this contract surface; its security properties are covered by the
> Phase 3 spec (§2/§3) and the behavioral suite.
>
> **Phase 7 (§1.3, P7-4) — the outcome persist-ack contract (additive frame `report_ack`).** The
> Control sends `report_ack {job_id, request_id, accepted}` back to the worker ONLY AFTER the reported
> outcome is durably committed to the DB (or determined a clean idempotent no-op the Control already
> owns). Until it receives that ack, the worker RETAINS the outcome and replays it on (re)connection,
> bounded by `box_outcome_buffer_ttl_sec`. One mechanism covers stream-drop, Control-restart, and
> DB-outage recovery: no outcome is lost to a blip, and idempotency (`provider_message_id UNIQUE` +
> the pre-persist check) makes a replay a no-op, never a duplicate. Two-vocabulary: the ack carries
> only `{job_id, request_id, accepted}` — never an internal reason. The Control NEVER acks an outcome
> it did not persist (Rule 5).
>
> **Phase 8 Chunk 1 (P7-OD-6) — per-attempt identity (additive wire field `attempt_token`).** Both
> `push_job` and `report` carry an additive integer `attempt_token`. The Control mints it inside the
> guarded `assigned → sending` transition (`send_managed.jobs.attempt_token`, migration `send_managed_0020`:
> monotonic, NON-saturating, one increment per dispatched attempt) and the worker echoes it back
> VERBATIM — the worker never mints, defaults, or increments one. The Control REJECTS a report whose token
> is a PROVABLE mismatch with the job's current attempt (both values non-zero and different): the report
> is acked (so the worker stops replaying a permanently-inapplicable outcome) but applies NOTHING — no
> state change, no `send_logs` row, no `job_events` row, no account scoring. This closes the case the
> Phase 7 worker-attribution guard could not decide: a stale buffered outcome from attempt 1 replayed
> after the job was reclaimed and re-dispatched to the SAME worker. An absent or zero token on either
> side is treated as UNKNOWN, never a mismatch, so a worker or job row that predates the field degrades
> to exactly Phase 7 behavior rather than having legitimate outcomes discarded. Two-vocabulary is
> unchanged: the token is an internal machine-to-machine identifier on the worker channel and is never
> surfaced on any client boundary (`/v1/report` still returns only clean external state).
>
> **Phase 8 Chunk 2 (§2.2, P8-2/P8-3) — the additive `variation` block on `push_job`.** `push_job`
> gains one optional field, `variation`: the Control's RESOLVED content-variation toggle snapshot
> (plain booleans/strings/arrays — no `send_managed.config` shape, no logic) for the worker's MIME-assembly
> pipeline to apply. It is per-job-fresh (the Control builds it fresh for every `push_job`, never
> cached) and GLOBAL in V1 (one operator-owned toggle set applied to every send, §3). The block is
> ABSENT, or present with every field at its documented neutral default, exactly when Phase 3
> behavior is intended: the worker's variation layer is then the IDENTITY FUNCTION and the bytes it
> puts on the wire are byte-for-byte the Phase 3 output (the headline safety property, §4). The worker
> never reads `send_managed.config` and holds no variation state across jobs — it applies exactly the
> values this block carries. Two-vocabulary is unchanged: the block carries no credential, no
> internal reason string, and never appears on any client-facing boundary. Chunk 2 shipped the wire
> shape and the worker-side identity-function pipeline with the Control stamping a literal Phase-3-neutral
> snapshot (no `send_managed.config` row existed yet for these keys); Chunk 5 seeded the toggle/intensity
> keys into `send_managed_0020` and switched the Control to read them for real — this wire contract did not
> change when it did. **Amended 2026-07-26 (P8-OD-1 RULED-WIDEN):** the block gained three additional
> fields (`css_magnitude_px`, `zero_width_rate`, `user_agent_rate`), promoting what were fixed-in-code
> rates/magnitudes to operator-tunable parameters; those three fields deliberately omit `omitempty`
> so an operator-set value of exactly `0` reaches the worker as a real `0` rather than collapsing to the
> worker's own internal default via the omitted-field fallback. Growing `send_managed_0020` from fourteen keys
> to seventeen.
>
> **Amended 2026-07-26 (Phase 9.5 S11, §2.4, P9.5-OD-3 RULED) — two more additive fields:**
> `comment_intensity_rates` (object `{low,medium,high}`, percent 0–100 — the per-bucket comment-
> injection rate table, replacing the worker's own hardcoded `{low:5,medium:15,high:30}`) and
> `css_skip_below_px` (integer, `omitempty` — the px value below which `css_micro` leaves a
> padding/margin declaration untouched, replacing the worker's own hardcoded `<3px`). **P9.5-OD-3**
> (recorded in `Docs/history/open-decisions.md`): `send_managed_0021`'s `variation_zero_width_rate_pct` and
> `variation_css_micro_params.delta_px` are documented DUPLICATES of the already-wired
> `variation_zero_width_rate`/`variation_css_magnitude_px` (P8-OD-1) under a different unit/shape —
> ruled to wire only the two genuinely-new sub-values (the rate table, the skip-below threshold) onto
> the existing keys' already-established delivery mechanism, and leave the two duplicate parameters
> unconsumed rather than introduce a second, competing source of truth for the same worker behavior.

## Pagination cursors — every paginated route, and what a bad cursor answers (Phase 3 close-out B2)

Four routes page: `GET /v1/report?campaign_id=` (Domain A, `page_size`) and, on Domain B, `GET /v1/admin/accounts`, `GET /v1/admin/pools`
and `GET /v1/admin/accounts/{id}/events` (`limit`). All four use the same keyset `(created_at, id)` and the same opaque
`next_cursor`: pass back exactly what the previous page returned.

**A bad, malformed or forged `cursor` is never a server error.** On every one of the four routes, a `cursor` that is not base64url
(no padding), is not a keyset position (`<RFC 3339 timestamp>|<canonical UUID>` in one of the two shapes below), is longer than
512 bytes, or was minted for a different route, user or campaign, is answered `400` with the standard envelope, before any query runs:

```json
{ "error": { "code": "validation_failed", "message": "One or more fields are invalid.",
             "details": [ { "field": "cursor", "issue": "malformed" } ], "request_id": "req_..." } }
```

The code is the existing `validation_failed` (no new code), `details` is exactly `[{field:"cursor", issue:"malformed"}]`, the message is
the one fixed sentence of the code, and the body carries no item. (Until the close-out a value that was well-formed base64 with a `|` in
it but not a timestamp and a UUID — for example `base64url("x|y")` — passed the check, reached the SQL cast and answered `500
internal_error`; the contract had always said 400.) An empty `cursor=` is "no cursor": the first page.

**A cursor is bound to the scope it was minted for.** Report: this route, this `user_id` and this `campaign_id`. Admin lists: this route
(and, for the events list, this account id). A cursor of another scope — campaign A's cursor on campaign B, one tenant's on another's (even
with the right campaign id), `/accounts`' on `/pools`, one account's events cursor on another account's — is refused with the SAME `400`,
indistinguishable from a malformed one, and nothing of the other scope's data is read or returned. The binding is a short hash carried inside
the opaque value; it is a check against mix-ups, not authentication: a cursor a caller writes by hand for its OWN scope is accepted and can only
name a position inside that caller's own, tenant-scoped result set. Cursor format (opaque to clients, stated for the record): v1 is
`base64url("v1|<created_at>|<id>|<scope tag>")`; the older `base64url("<created_at>|<id>")` (every cursor minted before the close-out) is still
accepted, validated as strictly, so a walk that is in progress across a deploy does not break — it carries no scope, so it cannot be refused for the
wrong one.

## The optional plain-text part (`rendered_text`, Phase 3 close-out B3)

The message body has never entered this module through an API field: the platform writes the rendered message into its own table
`public.job_items` and calls `POST /v1/run` with only `{job_item_id, user_id}`, and the module copies the row into `send_managed.jobs`.
The optional plain-text alternative follows the same path, so **there is no `text` field on `POST /v1/run`** (the run body is unchanged and is still
decoded strictly) and **no new route**:

| Where | What |
|---|---|
| `public.job_items.rendered_text` | **platform-owned**, `text`, **nullable, no default**. The platform adds the column in its own migration (before this module is deployed against that schema: the migration pre-flight `db/preflight/check_platform_tables.sql` refuses to run without it) and writes it. The module only reads it. |
| `send_managed.jobs.rendered_text` | `text` NULL (migration `send_managed_0030`). `POST /v1/run` copies `public.job_items.rendered_text` into it **verbatim**, in the same statement that copies `rendered_body`. Existing rows read as NULL. At most **1 MiB** (1,048,576 bytes; CHECK `jobs_rendered_text_size_check`): a larger text is refused by `POST /v1/run` with `400 validation_failed` (no `details`) and no job row is written. The HTML body has no such limit (unchanged). |
| worker wire: `push_job.send.text` | the same string, only when it is a real text part; the key is OMITTED otherwise, so such a frame is the one an older Control sent. |

**What counts as "no text part".** `rendered_text` NULL, the empty string, and a string with no non-whitespace character (spaces, tabs, CR, LF, no-break and other
Unicode spaces) are ONE meaning — *absent* — and the message is then the **single-part `text/html` message exactly as before, byte for byte** (a golden test of the previous
bytes covers the neutral message and every content-variation profile). Anything else is a text part, kept verbatim: no trimming, no re-wrapping.

**What the message is when a text part is present.** `multipart/alternative`, parts in RFC 2046 order (least to most faithful): `text/plain` FIRST, `text/html` LAST. The outer
headers are the single-part ones (From, To, Subject, Reply-To, Message-ID, Date, MIME-Version) with `Content-Type: multipart/alternative; boundary="----=_Alt_<24 hex>"` in place of the
single-part `Content-Type`/`Content-Transfer-Encoding` (a multipart entity carries no transfer encoding). Each part states `Content-Type: text/plain; charset="utf-8"` /
`text/html; charset="utf-8"` and `Content-Transfer-Encoding: 8bit` — the encoding the HTML part has always had; when the `variation_encoding_rotation` toggle is on both parts use
the same rotated encoding (quoted-printable or base64) and decode back to the originals, and `variation_mime_boundary_rotation` only changes the boundary's style (the type stays
`multipart/alternative`, the parts and their order are untouched). The text part's line endings are normalised to CRLF; the HTML part is exactly the body that was sent. The
content-variation stages (minify, comment injection, ...) act on the HTML part only.

**The duplicate guarantee holds.** The boundary is a hash of the **job id** — the identity every retry of one item shares — and nothing else: no random value and no clock is
read. A retry of the same item renders byte-identical bytes (and the Control's own `Message-ID` is still `<job id@sending domain>`), a different item has a different boundary, and
if the boundary line ever occurred inside a part the next deterministic candidate is used. The message's `Date` header is, as it has always been, the Control's send-time input
and is the one thing that differs between two attempts. There is no DKIM or other signing code in this module: whatever the sending account's provider signs, it signs the bytes the
worker hands to `DATA`, which a test proves are exactly the assembled message (dot-stuffing undone), nothing appended after it.

**Not carried.** `send_logs` (the 7-day debug record) keeps recording the HTML body only; the text part is not stored there. The reports and `describe` never return the text.

## The per-recipient unsubscribe link (`unsubscribe_url`, Phase 5 S4) — send_managed_0032, additive

Mailbox providers require `List-Unsubscribe` and `List-Unsubscribe-Post: List-Unsubscribe=One-Click` (RFC 8058) from a bulk sender. The link follows the same path the plain-text part took, so **there is no new field on
`POST /v1/run`** (the body is unchanged and still decoded strictly) and **no new route**:

| Where | What |
|---|---|
| `public.job_items.unsubscribe_url` | **platform-owned**, `text`, **nullable, no default**: a single https URL (at most 2000 characters; no whitespace, control character, `<` or `>`) or NULL. The platform adds the column in its migration `platform_0017`, which runs **before** this module's migrations: the pre-flight `db/preflight/check_platform_tables.sql` refuses to migrate without it, with a message that names the column. The module only reads it. |
| `send_managed.jobs.unsubscribe_url` | `text` NULL (migration `send_managed_0032`). `POST /v1/run` copies the platform's value into it **verbatim**, in the same statement (the freeze, label J2) that copies `rendered_text`; the read (J1) is unchanged. CHECK `jobs_unsubscribe_url_check`: NULL, or `https://` + at least one character, no whitespace, no `<` or `>`, no control character, at most 2000 characters in all. A value that breaks it is refused by `POST /v1/run` with `400 validation_failed` (no `details`) and no job row is written. Existing rows read as NULL. |
| worker wire: `push_job.send.headers` | two more entries, only for a job whose column is set: `List-Unsubscribe` = `<URL>` (one pair of angle brackets) and `List-Unsubscribe-Post` = `List-Unsubscribe=One-Click` (the one value RFC 8058 defines; it never depends on the URL). A job whose column is NULL carries **neither**, so its frame and its message are exactly what they were. |
| `GET /v1/describe` | `capabilities.list_unsubscribe: true` (additive). A client that does not find the key must not assume the headers are sent. |

**What the message carries.** For a job with a link: the header block holds each of the two headers **exactly once**, the URL byte for byte, with the other headers and the body unchanged (a header-style
variation may move a header and never rewrites or repeats it; the content stages act on the body only). For a job without one: neither header appears anywhere in the message. `send_logs.headers` records the pair for
the job that carried it. The Control composes the headers; the worker writes what it is handed. There is no DKIM or other signing code in this module (see the plain-text section): the headers are part of the bytes
handed to `DATA`, and whether the sending provider's signature covers them is the provider's choice.

**The header-safe builder.** The URL goes through `dispatch.listUnsubscribeHeaders` before it is allowed near a header. It REFUSES, and then emits no header at all (never half of the pair, never an edited value): an
empty value, a value that does not start `https://` or is nothing but that, any byte outside printable ASCII (so CR, LF, NUL, tab, space, any other control character, DEL and anything non-ASCII), `<` and `>`, and a
value so long the header line would exceed RFC 5322's 998 octets (the URL may be at most 978). The CHECK already forbids the first group of those at run time; the builder is the second, independent line of defence and
is stricter about what one header LINE can carry. A refused job is requeued under the existing `header_injection:<field>` reason family (`header_injection:unsubscribe_url`, logged with the job id and a slug and never
the URL, reported as `unknown`; no new error code, status, enum value or `describe` vocabulary entry) **before** an account is consumed, and is never sent without its link or with an edited one. **Known gap, flagged
not fixed (`future-work.md` M2-FW-9):** the platform's bound (2000 characters, non-ASCII not excluded by its pattern) is looser than one header line can carry, so a stored value between the two passes the CHECK and
is then retried every tick until the campaign ends or the platform fixes the link.

**Why one column and no header map.** The platform decided it (a single URL, never a free header map: no header-injection surface from the platform's side either). The retention clearing of `public.job_items.unsubscribe_url`
after seven days is the platform's; this module's frozen copy is not swept (like `rendered_body`).

## Pause and resume a campaign (`POST /v1/pause`, `POST /v1/resume`) — send_managed_0031, additive

The platform can hold ONE campaign and let it continue, without cancelling it. Both routes take the body of `/v1/cancel` (`{campaign_id, user_id}`, both UUIDs, `user_id` the
owning tenant, REQUIRED), the same Domain A service token, the same envelope and the same error codes (`400 validation_failed` with `details[]` = `campaign_id` / `user_id`
and `required` / `malformed`, `401 unauthenticated`, `405 method_not_allowed` with `Allow: POST`, `500 internal_error`). **No new error code, status or enum value.**

```jsonc
// POST /v1/pause   {"campaign_id": "…", "user_id": "…"}      (POST /v1/resume answers the same shape)
// 200
{ "campaign_id": "…",
  "paused":  true,        // the stored pause AFTER this call
  "changed": true,        // true iff THIS call changed it (and so wrote exactly one campaign_events row)
  "state":   "paused",    // paused | running | cancelled | complete | empty  (see below)
  "queued":   7,          // items waiting to be claimed — unchanged by either call
  "in_flight": 1,         // assigned + sending: finishing, reported once as usual
  "terminal":  4 }        // sent + failed + bounced + cancelled
```

**What a pause does.** While the campaign has a stored pause, **its unclaimed (`queued`) items are not claimed by any worker**. The check is in the SAME statement that claims
(`dispatch` `claimQuery` / `claimForUserQuery`, an anti-join on the pause table) and is backed by a re-check inside the claim transaction under a shared advisory lock, so **no
claim commits after a pause has returned**: a claim already in progress when the pause arrives either finishes first (its items are then `in_flight` in the pause's own answer)
or is rolled back and claims nothing. **No item changes state** — a pending item stays `queued` and the report keeps counting it as `pending` (or `waiting_for_capacity`), no
`job_events` row is written for any item, and nothing new is invented for the platform to read. Items **already `assigned`/`sending` finish and report once** as usual; if such an
attempt FAILS it returns to `queued` as it always did and **stays there, unclaimed, until the resume**. A **resume** deletes the pause and the dispatcher claims the queued items on its
next tick: sending continues from where it stopped, and **every item is sent exactly once overall** (a sent item is terminal; pause and resume re-send nothing). An item submitted
to `POST /v1/run` for a paused campaign is accepted (`202`, `queued`) and held with the rest — the pause is the campaign's, not the items' that existed when it was made. A paused
campaign still holds its tenant's one active-campaign slot (`409 user_campaign_active` for a different campaign): paused is not finished — cancel it to free the slot.

**It is stored, not remembered.** The pause is a row in `send_managed.campaign_pauses` (migration `send_managed_0031`); a restart of the Control, of the worker, or of both leaves the
campaign paused. Every change writes **exactly one** row to the append-only `send_managed.campaign_events` (`action` `pause`, `resume` or `released_by_cancel`, `actor` `system`, the
`request_id` of the call); a no-op writes none. (`job_events` is per-item state transitions and a pause changes none; this is the campaign-level sink.)

**The answers.** All `200` unless the request is invalid. "Live work" = items that are `queued`/`assigned`/`sending` and have not been flagged by a cancel.

| Request | Campaign | `paused` | `changed` | `state` | Writes |
|---|---|---|---|---|---|
| pause | has live work, not paused | `true` | `true` | `paused` | one pause row, one event |
| pause | already paused | `true` | `false` | `paused` | nothing |
| pause | foreign tenant's, or unknown, or no items for this tenant | `false` | `false` | `empty` | nothing (the SAME answer for foreign and unknown, apart from the id the caller sent) |
| pause | every item final (`sent` / `failed` / `bounced`), no cancel involved | `false` | `false` | `complete` | nothing |
| pause | cancelled (a cancel reached it and no live work is left, in-flight items may still be finishing) | `false` | `false` | `cancelled` | nothing — a pause never un-cancels anything |
| resume | paused | `false` | `true` | `running` (or `complete` / `cancelled` if no live work is left) | deletes the pause, one event |
| resume | not paused (any of the above) | `false` | `false` | as derived | nothing |

A campaign with nothing to hold is a no-op on purpose: a stored pause for it would hold nothing and would silently hold the **next** item the platform submits under that id.
`state` is **derived from facts the module already holds, never stored, and is not an item state**: `paused` (a pause is stored) > `empty` (no items for this tenant) >
`cancelled` (a cancel reached the campaign and no live work remains) > `complete` (no live work remains) > `running`. Its five words are a closed set and additive-only.

**Cancel and pause.** `POST /v1/cancel` of a paused campaign cancels its unclaimed items exactly as it cancels any queued item (response and every item effect unchanged), and then
**releases the pause** (one `released_by_cancel` event; nothing when the campaign was not paused). A cancelled campaign is therefore never `paused`, and an item submitted under the same
campaign id afterwards is new work, as cancel has always documented. A resume after a cancel is the `cancelled` no-op above.

**`paused` is not `dispatch_paused`.** The campaign report carries both and they are independent. **`dispatch_paused`** is the OPERATOR-wide dispatch rung (`dispatch_mode` /
`dispatch_enabled`, the whole module, every tenant), set and cleared by the operator; **`paused`** is ONE campaign's stored pause, set and cleared by the platform. Either can be true
without the other, both can be true together, and a resume clears only the campaign's own flag — it never raises the operator's rung, and the operator raising the rung never clears a campaign's pause.
Neither pause/resume is gated by the rung (like cancel, a tenant must be able to hold and release its own campaign at every rung, `stopped` included).

**Concurrency.** Pause, resume and cancel's release take an exclusive advisory lock on the campaign (`send_managed.fn_campaign_pause_lock_key`, registered in
[`architecture.md`](./architecture.md#advisory-lock-key-registry)) before they read, so two concurrent pauses answer exactly one `changed:true` and write one event, and a pause that
raced a cancel cannot leave a stale pause behind. They read job rows without locking them and so take no job or account lock (CLAUDE.md Rule 9).

## A job item the platform has cancelled (`job_item_cancelled`) — ADR-0018, additive

The platform writes a terminal marker on an item that was **never submitted** to a module when its job expires, is cancelled or fails before submission: `public.job_items.status =
'cancelled'` (the column is the platform's: `text`, `NOT NULL`, default `'pending'`; the platform writes the marker and never moves it back). No module may act on such a row, so
`POST /v1/run` **refuses** it. Nothing about the run body changes (`{job_item_id, user_id}`, decoded strictly) and **no route, field, enum value or `details[].issue` slug is added**; the only
addition is the error code below.

| A run of an item whose `status` is… | Answer |
|---|---|
| anything except `cancelled` — the old default `pending`, any other value the platform's table allows, and NULL where a fixture table has no default | exactly what it was: `202` `queued` (or the `200` replay, or the existing refusals) |
| `cancelled`, and the item is the caller's | **`409 job_item_cancelled`**, envelope `{code, message, request_id}` only (no `details[]`); **no `send_managed.jobs` row, no `job_events` row**; the item is not touched |
| `cancelled`, and the item belongs to another tenant | the plain **`404 not_found`** (`details[]` = `job_item_id` / `not_found`) of an id that does not exist — the code is never an existence signal across tenants |
| any status, and the item **already has a module job** | the **replay**, `200` with the existing job and its current state — see below |

**The guard is one exact value.** The marker is the string `cancelled` and nothing else (`canceled`, a different case or a prefix are not it): there is no list of statuses that are allowed to
run. The test is NULL-safe (`IS [NOT] DISTINCT FROM`), so an item with no status at all runs.

**Which wins: the replay.** A job the module accepted before the marker keeps answering `200` with its current state however the item is marked afterwards: it already ran, the marker is the
platform's record of work it never submitted and is not a lock, and a job the module holds is stopped by `POST /v1/cancel`, never by the marker. The module reads the marker only to refuse to
CREATE a job. (The same holds in the one interleave where a first run created the job while a second waited behind it.)

**Why it is atomic with the creation.** `run` touches the item in two statements (platform-statement labels `J1` and `J2` in the platform's `db/module-statements.txt`): the read of the item
(`SELECT campaign_id, status IS NOT DISTINCT FROM 'cancelled' …`) and the `INSERT … SELECT` that freezes it into `send_managed.jobs`. **Both carry the exclusion**, and the insert's is a
predicate of its own `SELECT` (`ji.status IS DISTINCT FROM 'cancelled'`): the status test and the creation are ONE statement with ONE snapshot, so a marker the platform commits between the
two statements is seen by the insert and the run is refused (when it then finds the item cancelled it says so with `409`, not `404`). A marker committed after the insert's snapshot is ordered after the run:
the module cannot lock a row of the platform's table (it holds `SELECT` only and gains no grant), so that ordering is the platform's to close (stop the job through `POST /v1/cancel`). The module adds
no column, trigger or write to the platform's tables; its pre-flight (`db/preflight/check_platform_tables.sql`) now also refuses a `public.job_items` without a `status` column, for the reason it refuses one
without `rendered_text` (every run would answer `500`).

**The status is `409`**, the status this route already uses for a well-formed request that conflicts with the current state of what it names (`user_campaign_active`); `400 validation_failed` is for a
request whose fields are wrong, and `404` is reserved for "not yours or not there". An unknown-code client degrades by status (`describe.error_codes[]`, `{code: job_item_cancelled, http_status: 409}`) to its
`conflict` handling, which for this route is "do not retry unchanged" — right, since the marker is permanent. At the `refuse_new` / `stopped` rungs the intake gate still answers first (`503 paused`):
it sits before job creation and before the item is read, as it always did.

## What `attempt_count` counts (Phase 3 close-out B4)

`attempt_count` (on `GET /v1/report`, single job and campaign items) is **not the number of SMTP attempts.** It is a `SMALLINT` that starts at **0** and is raised by
**one, saturating at 3** (`max_attempts`; it never reads above 3, whatever happens), by exactly three kinds of event:

1. **a worker-reported classified failure** of an attempt (`transport_4xx`, `auth_failure`, `throttle`, `timeout`, `unknown`) — whether the job is then requeued or ends
   `failed`/`attempts_exhausted` or `cancelled`;
2. **a reclaim** — the Control taking back a job whose lease expired or whose worker went silent — of a job that was `assigned` **or** `sending`;
3. **a dispatcher-side requeue of a job that never reached SMTP**: `no_eligible_account`, `no_worker_available`, `push_failed`, or the header-injection guard.

It does **not** change on: a claim (`queued` → `assigned`), `assigned` → `sending`, a successful send, a bounce, a cancel, pool exhaustion, a worker reconnect re-delivering an
outcome the Control already applied (a duplicate or stale report is a no-op), or a dispatch pause. So **a send that succeeds at the first try reports `0`**, a job that waited for a
worker or an account can read 1-3 without ever having been tried, and a job that failed ten times reads 3. **Never bill, retry or reason on it.** The real count of failed SMTP attempts is
`failed_attempt_count` (the failures of kind 1 and the reclaims of a `sending` job — never kind 3 or a reclaim of an `assigned` job): it drives the attempt cap and is **not exposed**; no
field is added. The meaning is pinned by `internal/dispatch/attempt_count_meaning_test.go` (the rules above, each with its "unchanged" control) and `internal/platformapi/attempt_count_report_test.go`
(the report returns the stored value verbatim).

## Why an item is in its state — `reason` and `error_class` (M2-G1, additive)

Every item of the single-job report and of the campaign report carries two keys, **always present**
(`null` when there is nothing to say): **`reason`**, a name from the closed vocabulary below (published live
as `describe.vocabularies.item_reason`), and **`error_class`**, the class of the item's last failed attempt —
an existing `send_managed.error_class` value (published live as `describe.vocabularies.error_class`:
`bounce_permanent`, `transport_4xx`, `auth_failure`, `throttle`, `timeout`, `unknown`) or `null`.
**Nothing but those names ever crosses the wire**: no SMTP text, no account, no pool, no worker, no hostname
(two-vocabulary rule; pinned by a test that stuffs the stored error text with all of them and greps both
responses).

```jsonc
// GET /v1/report?job_id=…&user_id=…   (single-job shape; the two optional keys are still omitted until set)
{ "job_id": "…", "state": "failed", "attempt_count": 3, "completed_at": "…",
  "reason": "attempts_exhausted", "error_class": "unknown" }
{ "job_id": "…", "state": "sent", "attempt_count": 0, "provider_message_id": "…", "completed_at": "…",   // 0: sent at the first try
  "reason": null, "error_class": null }
```

| state | `reason` | `error_class` |
|---|---|---|
| `sent` | `null` | `null` — always, even when an earlier attempt failed |
| `bounced` | `bounce_permanent` | `bounce_permanent` |
| `failed` | `pool_exhausted` (the pool had no usable account) or `attempts_exhausted` (the attempt cap: `job_max_failed_attempts` failed attempts, or `job_failed_max_age_sec` since the first one) | the last failed attempt's class, or `null` if it never reached SMTP |
| `cancelled` | `cancelled` | the class of an attempt that failed while the cancel was landing, else `null` |
| `assigned` / `sending` | `null` | the previous attempt's class, or `null` |
| `queued` | why it is **still** queued, most immediate cause first: `dispatch_paused` (the effective rung is not `serving`), `waiting_for_capacity` (the tenant has no eligible account right now — the same predicate as `totals.waiting_for_capacity` — or the last handoff found no worker / failed to push), `no_eligible_account` (the dispatcher'"'"'s last attempt found no account for this item), else the last failed attempt'"'"'s class (`transport_4xx`, `auth_failure`, `throttle`, `timeout`, `unknown`), else `null` (it has not been tried) | the last failed attempt'"'"'s class, or `null` |

The vocabulary, in contract order, is `pool_exhausted`, `attempts_exhausted`, `bounce_permanent`,
`cancelled`, `transport_4xx`, `auth_failure`, `throttle`, `timeout`, `unknown`, `no_eligible_account`,
`waiting_for_capacity`, `dispatch_paused`. **Additive-only**: a reason is appended, never renamed or removed.
A queued item'"'"'s reason reflects the LIVE database at the moment of the read, in both shapes, so the same
item can read `dispatch_paused` during a pause and `transport_4xx` after it; a settled item'"'"'s reason never
changes. A `failed` row written before `send_managed_0028` (whose only writer was pool exhaustion) reads
`pool_exhausted`.

**The attempt cap and what it counts** (`job_max_failed_attempts`, default 6; `job_failed_max_age_sec`,
default 86400 — `Docs/config-reference.md`). A *failed attempt* is a worker-reported classified failure or the
reclaim of a job that was `sending`; a dispatcher-side requeue that never reached SMTP (no account, no worker,
the push failed, the header-injection guard) is **never** counted — those mean *waiting*, not *failed*. The
6th failed attempt (not the 5th) moves the job to `failed`/`attempts_exhausted` with `completed_at` and an
event row; the message never reached the world, so the platform does not charge for it. Before this, `failed`
had exactly one writer (pool exhaustion) and a persistent 554 requeued forever.

> **Phase 3 close-out B1 — the worker never gives up (additive `register_ack` fields).** `register_ack` gains `reconnect_base_ms`, `reconnect_cap_ms` and
> `reconnect_jitter_pct` (integers, each OMITTED when the seeded row is unreadable or outside its range; `reconnect_jitter_pct: 0` is a real value and is sent), the three
> `worker_reconnect_*` config dials (`Docs/config-reference.md`). The worker reconnects for ever with a capped exponential backoff plus jitter and adopts them for every wait after its
> next registration. It no longer exits after ~30 failed attempts and no longer exits when its `register` is refused. Work claimed before or during an outage is unchanged: a produced outcome
> stays buffered and is replayed (bounded by `box_outcome_buffer_ttl_sec`); a job pushed but never reported is reclaimed by the Control's lease / heartbeat rules.
>
> **Phase 3 close-out B3 — the optional plain-text part (additive `push_job.send.text`).** A string, present only when the job has a real plain-text part (see "The optional plain-text part");
> the worker then builds `multipart/alternative`. Absent, the frame and the message are exactly what they were.
>
> **Phase 5 S4 — the List-Unsubscribe pair (additive entries of `push_job.send.headers`).** For a job whose unsubscribe link is set, `headers` carries `List-Unsubscribe` (`<URL>`) and `List-Unsubscribe-Post`
> (`List-Unsubscribe=One-Click`), each once; otherwise neither (see "The per-recipient unsubscribe link"). The worker writes one line per entry and needed no change.

## What is NOT part of the public REST contract

The worker↔Control protocol (mTLS channel, `register`/`register_ack`/`heartbeat`/`push_job`/`report`/
`report_ack`, including the additive `variation`/`attempt_token`/`smtp.operation_timeout_sec`
fields documented above) is internal machine-to-machine wire format. It is **not** part of either
public surface (Domain A or Domain B) and evolves independently of the additive-only REST
versioning rule — a wire field can be added the moment the Control and worker images that use it are
both deployed, with no coordination against `quote`/`run`/`report`/`describe` or `/v1/admin/*`.
None of `quote`/`run`/`report`/`describe`/`/v1/admin/*` ever return a worker-protocol field verbatim.

## S9 — `send_logs` at-rest governance (Phase 9 contract completion, documentation only)

`send_logs` retains full email bodies + recipients in **plaintext** for the retention window
(default 7d, `debug_log_retention_days`) — **accepted for V1**, with rationale: it is the user's
own campaign material (the body/recipient list they themselves supplied), not a secret the module
holds on their behalf (unlike an SMTP credential, which is the module's custody and stays
encrypted). It is retention-bounded (TTL-swept, Phase 7 §3) and reachable only via
**access-controlled direct DB** — **no operator or platform API returns `send_logs` content**;
this document's every endpoint above confirms that (no route selects from `send_logs`). At-rest
encryption of `send_logs.body`/`recipient` is a named **post-V1 hardening item**, not built now.
This is a documentation ruling only — no behavior, schema, or endpoint change.
