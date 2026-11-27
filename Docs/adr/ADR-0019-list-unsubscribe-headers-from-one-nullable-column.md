# ADR-0019: the per-recipient unsubscribe link becomes `List-Unsubscribe` and `List-Unsubscribe-Post`, carried by one nullable column

<!-- file: ADR-0019-list-unsubscribe-headers-from-one-nullable-column.md -->

- **Status:** accepted
- **Date:** 2026-11-27
- **Supersedes:** —
- **Superseded-by:** —

This ADR is also the research note for the change.

## Context

The platform now gives every send a per-recipient unsubscribe link and writes it, as one more column of its own table, into `public.job_items.unsubscribe_url` (a single https URL, or NULL; platform
decisions 5 to 7 of its Phase 5 spec, binding here). Mailbox providers require a bulk sender's messages to carry `List-Unsubscribe` (RFC 2369) and `List-Unsubscribe-Post: List-Unsubscribe=One-Click`
(RFC 8058); today this module can only put what the platform rendered into the *body*. Facts in play: the module reads the platform's tables with `SELECT` only and never writes them (ADR-0007); the
platform is the only source of the link (it holds the signing secret); contracts are additive-only (Rule 5); a header is the Control's to build, the worker writes what it is handed (§8.1); an internal
reason is never serialized to a client (Rule 5); no tunable is involved (Rule 1: a header name, RFC 8058's one fixed value and RFC 5322's line limit are protocol constants, not operator choices).

What the specifications say that matters here: RFC 8058 defines the one-click POST and requires the sender's DKIM signature to cover both headers; RFC 2369 puts each URL in angle brackets (several may share
one header, which is exactly why a `>` inside a value is dangerous); RFC 5322 section 2.1.1 limits a line to 998 octets and a header is 7-bit text (section 2.2). This module has no signer: the sending
account's provider signs the bytes the worker hands to `DATA` (`Docs/api-contract.md`, "The optional plain-text part"), so whether its signature covers the two headers is the provider's choice, which this
repository cannot observe (it is on the real-provider smoke test, `go-live-checklist.md`).

## Decision

1. **One additive nullable column, copied at run.** `send_managed_0032` adds `send_managed.jobs.unsubscribe_url text` (no default) with `jobs_unsubscribe_url_check`: NULL, or `https://` followed by at least
   one character with no whitespace, `<`, `>` or control character, at most 2000 characters in all. `POST /v1/run`'s freeze statement (J2) copies `ji.unsubscribe_url` beside `ji.rendered_text`; J1 (the read)
   is unchanged. PostgreSQL refuses a repetition count above 255, so the platform's `{1,N}` form is written `+` plus `char_length(...) <= 2000`. A value that breaks the CHECK is a `23514` and so the existing
   `400 validation_failed` (`job_item_invalid`): nothing is written and nothing new is serialized.
2. **The Control builds the pair; there is no free header map.** `dispatch.listUnsubscribeHeaders` returns NOTHING for NULL, and for a value exactly `List-Unsubscribe: <URL>` and
   `List-Unsubscribe-Post: List-Unsubscribe=One-Click`. It REFUSES (no header at all, never half, never a cleaned value) anything that is not an https URL of printable ASCII without `<` or `>` whose header line
   fits 998 octets (URL at most 978). The CHECK is the first line of defence; the builder, at the place that composes the header, is the second, and it is stricter about what a *line* can carry.
3. **A refusal is a requeue before an account is consumed**, under the existing `header_injection:<field>` reason family (`header_injection:unsubscribe_url`; the report maps it to `unknown`, the log names the job
   and a slug, never the URL). It is placed before account selection because consuming an account spends a daily slot even when the job requeues (`eligibility.go`).
4. **The worker needs no change.** It already writes every Control-supplied header, once per key; a test runs the pair through every golden variation profile, with and without the text part, and through the
   real worker to a real SMTP server: each header exactly once, the value byte for byte, every other header and the body unchanged. `send_logs.headers` records the pair for the job that carried it.
5. **Discovery and ordering.** `describe.capabilities.list_unsubscribe: true`. The migration pre-flight refuses a `public.job_items` without `unsubscribe_url` (message names the column): the platform's
   `platform_0017` runs BEFORE this module's migrations.

## Consequences

- J2's text changes by two tokens (`unsubscribe_url`, `ji.unsubscribe_url`); the platform's `db/module-statements.txt` must carry the new text after the pin.
- **A mismatch to rule on (M2-FW-9, `future-work.md` §7b).** The platform's bound (2000 characters, non-ASCII allowed by its pattern) is looser than what one header can carry (978 octets, ASCII). A stored value
  between the two passes the CHECK and is then refused at dispatch: the job stays `queued` and is retried every tick (the existing behaviour of the header-injection family, which has no terminal state). The
  platform's own URLs are far shorter, so this is a corner; the fix is one number on the platform's side (or a second CHECK here that turns the corner into a clean `400` at run).
- The frozen copy lives in `send_managed.jobs` like `rendered_body` does and is not swept (the retention sweep touches `send_logs` only); the platform's seven-day clearing of its own column does not reach it.
- A restart changes nothing: the link is frozen in the database before it is sent (SUITE 16 restarts the Control and the worker between the freeze and the send, and changes the platform's row in between).
- Not verified here: how any real mailbox provider treats the headers, and whether its DKIM signature covers them (owner: real-provider smoke test).

## Links

CLAUDE.md Rules 1, 3, 5; ADR-0007, ADR-0018; `Docs/api-contract.md` "The per-recipient unsubscribe link"; `db/migrations/send_managed_0032_jobs_unsubscribe_url.up.sql`;
`services/control/internal/dispatch/headers.go`, `dispatch.go`; `internal/dispatch/list_unsubscribe_test.go`, `internal/platformapi/unsubscribe_url_run_test.go`,
`tools/send-managed-migrate/unsubscribe_url_probe_test.go`, `services/worker/test/list-unsubscribe.test.mjs`, `tests/harness/phase16_list_unsubscribe.sh`.
