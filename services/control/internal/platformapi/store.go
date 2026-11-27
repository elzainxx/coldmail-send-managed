package platformapi

import (
	"context"
	"time"
)

// SQLSTATE constants (never surfaced; used to translate to clean codes).
const (
	sqlstateUniqueViolation     = "23505"
	sqlstateForeignKeyViolation = "23503"
	sqlstateCheckViolation      = "23514"
)

// The two statements `run` issues against the platform's public.job_items. They are named constants (and each is one
// literal, never built by concatenation) because the platform's drift gate (db/module-statements.txt, labels J1 and
// J2) holds their TEXT; the cancelled-item guard is the same single named exclusion in both.
//
// jobItemReadSQL (J1) reads the item for a run, scoped to the calling tenant: the campaign the item belongs to and
// whether the platform has marked it cancelled. `status IS NOT DISTINCT FROM 'cancelled'` is true only for that one
// value and is never NULL, so a NULL status (the fixture tables in this repository declare the column without a
// default) reads as "not cancelled" instead of poisoning the Scan; every other value the platform's table allows
// (the default 'pending', and any other) is "not cancelled" too.
//
// jobItemFreezeSQL (J2) freezes the item into send_managed.jobs and carries the SAME exclusion as a predicate of
// its own SELECT: `ji.status IS DISTINCT FROM 'cancelled'` (the negation of J1's test, NULL-safe in the same way, so
// a NULL status is not excluded). The predicate is not a repeat for show. J1 and J2 are two statements, and a marker
// the platform commits between them must not slip a run through; J2 evaluates the status and creates the row in ONE
// statement, one snapshot, so there is no instant between the check and the insert for a marker to land in.
const (
	jobItemReadSQL = `SELECT campaign_id, status IS NOT DISTINCT FROM 'cancelled' FROM public.job_items WHERE id = $1 AND user_id = $2`

	jobItemFreezeSQL = `INSERT INTO send_managed.jobs
	   (job_item_id, campaign_id, user_id, recipient_email, rendered_subject, rendered_body, rendered_text, unsubscribe_url, reply_to, state, next_attempt_at)
	 SELECT ji.id, ji.campaign_id, ji.user_id, ji.recipient_email,
	        ji.rendered_subject, ji.rendered_body, ji.rendered_text, ji.unsubscribe_url, ji.reply_to, 'queued', NOW()
	 FROM public.job_items ji
	 WHERE ji.id = $1 AND ji.user_id = $2 AND ji.status IS DISTINCT FROM 'cancelled'
	 RETURNING id`
)

// createJob creates one send_managed.jobs row in state 'queued' from the platform-owned job_item
// (SELECT-only on public.job_items, Phase 1), with the actor='system' GUC so the genesis event
// is written (§6.2). Returns (jobID, existing, err): existing=true when the job_item already has
// a send_managed job (the jobs_job_item_id_unique constraint) — the run is idempotent, never a raw 23505.
//
// THE CANCELLED-ITEM GUARD (ADR-0018). The platform gives a never-submitted item of a job that expired, was
// cancelled or failed the terminal marker public.job_items.status = 'cancelled'. No module may act on such a row,
// so a run of one is REFUSED with `job_item_cancelled` (409) and no job row is written. Both statements that touch
// the item carry the exclusion (see jobItemReadSQL / jobItemFreezeSQL above), the refusal is answered only for an
// item of the CALLER'S tenant (another tenant's cancelled item is the same 404 as an id that does not exist), and
// every other status runs exactly as before. WHICH WINS when an item already has a module job: THE REPLAY. The
// existing-job lookup is the first statement of this function and returns before the item is read at all, so a job
// that was accepted before the marker keeps answering 200 with its current state however the item is marked later —
// it already ran, the marker is the platform's record and not a lock, and a job the module accepted is stopped (if the
// platform wants it stopped) by POST /v1/cancel, never by the marker. The guard also yields to a replay in the one
// interleave where it could otherwise contradict it (a concurrent first run that created the job while this call
// waited for the per-user lock): see replayOrRefuseCancelled.
//
// TENANT-SCOPED (OD-25 option b): the caller's tenant (userID) is enforced. The job_item must
// BELONG to userID (`ji.user_id = userID`); a job_item owned by another tenant is treated as
// NOT FOUND — no existence disclosure across tenants. The idempotent-existing lookup is scoped
// the same way, so tenant B can never observe (nor collide with) tenant A's job for A's job_item.
//
// ONE-ACTIVE-CAMPAIGN-PER-USER (§8, P4-7, Phase 4 Chunk 5): the whole check-then-insert runs under
// a per-user PostgreSQL transaction-scoped advisory lock (released on commit/rollback), so two
// concurrent `run` calls for the SAME user cannot both pass the "is a different campaign already
// active" check. Starting a SECOND campaign for a user who already has one active is REJECTED
// outright — no queueing, NO job row created (409 conflict, internal reason
// 'user_campaign_active') — while a REPEAT `run` for the SAME campaign_id is unaffected (handled
// above by the idempotent existing-job lookup) and always passes this gate.
func (s *Server) createJob(ctx context.Context, jobItemID, userID string) (jobID string, existing bool, e *apiError) {
	// If a job for this job_item already exists FOR THIS TENANT, return it (idempotent, §6.2).
	// Same-campaign reruns therefore never reach the advisory-lock gate below.
	if existingID, ok := s.jobIDByItem(ctx, jobItemID, userID); ok {
		return existingID, true, nil
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", false, newErr(codeInternalError, "begin_tx_failed")
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, "SELECT set_config('send_managed.actor', 'system', true)"); err != nil {
		return "", false, newErr(codeInternalError, "set_actor_failed")
	}

	// Serialize concurrent campaign-start checks for THIS user (transaction-scoped: auto-released
	// on commit/rollback, no unlock call needed). hashtext() keeps the key namespace distinct from
	// both the Control singleton lock and the migration runner's lock (Docs/architecture.md#advisory-lock-key-registry).
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('send_managed.campaign_start:' || $1::text))`, userID); err != nil {
		return "", false, newErr(codeInternalError, "advisory_lock_failed")
	}

	// A DIFFERENT campaign already active for this user (any non-terminal job) → reject outright,
	// no job row written. This must run for THIS job_item's campaign_id, so read it first — a
	// cross-tenant job_item still resolves to job_item_not_found below via the same INSERT...
	// SELECT tenant scoping, never leaking whether it exists.
	var (
		campaignID string
		cancelled  bool
	)
	if err := tx.QueryRow(ctx, jobItemReadSQL, jobItemID, userID).Scan(&campaignID, &cancelled); err != nil {
		if isNoRows(err) {
			return "", false, newErr(codeNotFound, "job_item_not_found").
				withDetails(fieldDetail{Field: "job_item_id", Issue: issueNotFound})
		}
		return "", false, newErr(codeInternalError, "read_job_item_failed")
	}
	// The platform has marked this item cancelled: refuse BEFORE the other-campaign check, so the answer is about the
	// item and does not depend on what else the tenant has running. Nothing has been written yet.
	if cancelled {
		return s.replayOrRefuseCancelled(ctx, jobItemID, userID, "job_item_cancelled_at_read")
	}
	var otherCampaignActive bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM send_managed.jobs
		                WHERE user_id = $1 AND campaign_id <> $2
		                  AND state IN ('queued','assigned','sending'))`,
		userID, campaignID).Scan(&otherCampaignActive); err != nil {
		return "", false, newErr(codeInternalError, "campaign_check_failed")
	}
	if otherCampaignActive {
		return "", false, newErr(codeConflict, "user_campaign_active")
	}

	// Freeze the denormalized copy from public.job_items into send_managed.jobs (Phase 1 shape; rendered_text, the
	// optional plain-text alternative, since Phase 3 close-out B3; unsubscribe_url, the per-recipient link the dispatcher
	// turns into the List-Unsubscribe headers, since Phase 5 S4 / ADR-0019 — copied verbatim, NULL stays NULL, and a value
	// that breaks jobs_unsubscribe_url_check is a 23514 that lands in the job_item_invalid case below, writing nothing),
	// but ONLY if the job_item belongs to the calling tenant (`ji.user_id = $2`) AND the platform has not marked it
	// cancelled (jobItemFreezeSQL's last predicate: the status test and the insert are this ONE statement). A
	// cross-tenant job_item matches 0 rows → job_item_not_found (404-style), identical to a non-existent job_item — the
	// module never confirms another tenant's job_item exists.
	err = tx.QueryRow(ctx, jobItemFreezeSQL, jobItemID, userID).Scan(&jobID)
	if err != nil {
		switch pgCode(err) {
		case sqlstateUniqueViolation:
			// Raced with another run for the same job_item_id (same tenant): fetch + return it.
			if existingID, ok := s.jobIDByItem(ctx, jobItemID, userID); ok {
				_ = tx.Rollback(ctx)
				return existingID, true, nil
			}
			return "", false, newErr(codeConflict, "job_item_already_accepted")
		case sqlstateForeignKeyViolation, sqlstateCheckViolation:
			return "", false, newErr(codeValidationFailed, "job_item_invalid")
		}
		if isNoRows(err) {
			// The freeze matched nothing. The read above found this tenant's item a moment ago, so the likeliest cause
			// is the marker landing between the two statements; look again, in this transaction (a fresh statement,
			// so a fresh snapshot), to say WHICH refusal is true instead of guessing.
			var (
				campaign     string
				cancelledNow bool
			)
			rerr := tx.QueryRow(ctx, jobItemReadSQL, jobItemID, userID).Scan(&campaign, &cancelledNow)
			switch {
			case rerr == nil && cancelledNow:
				return s.replayOrRefuseCancelled(ctx, jobItemID, userID, "job_item_cancelled_before_insert")
			case rerr == nil:
				// The item exists, is the tenant's and is not cancelled, and yet the freeze returned no row: not a
				// state the table's vocabulary can produce (a marker is never moved back).
				return "", false, newErr(codeInternalError, "create_job_failed")
			case isNoRows(rerr):
				// No such job_item FOR THIS TENANT (unknown id, or owned by another tenant). Same
				// clean 404-style outcome either way — no cross-tenant existence disclosure.
				return "", false, newErr(codeNotFound, "job_item_not_found").
					withDetails(fieldDetail{Field: "job_item_id", Issue: issueNotFound})
			default:
				return "", false, newErr(codeInternalError, "read_job_item_failed")
			}
		}
		return "", false, newErr(codeInternalError, "create_job_failed")
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, newErr(codeInternalError, "commit_failed")
	}
	return jobID, false, nil
}

// replayOrRefuseCancelled is the answer for an item the platform has marked cancelled, and it is the one place the
// guard yields: if the item ALREADY has a module job (found on the pool, i.e. committed), that job is the answer and
// the run is the idempotent replay it has always been. That can only matter in one interleave: two first runs of the
// same item serialize on the per-user advisory lock above, the first creates the job and commits, the platform marks
// the item, and the second, which passed the existing-job lookup before the first committed, would otherwise report
// a cancelled item that does have a job. Otherwise nothing exists for this item and the run is refused, with the
// internal reason saying which of the two statements saw the marker (logged against the request id, never
// serialized).
func (s *Server) replayOrRefuseCancelled(ctx context.Context, jobItemID, userID, reason string) (string, bool, *apiError) {
	if existingID, ok := s.jobIDByItem(ctx, jobItemID, userID); ok {
		return existingID, true, nil
	}
	return "", false, newErr(codeJobItemCancelled, reason)
}

// jobIDByItem returns the existing send_managed job id for a job_item OWNED BY userID, if any.
func (s *Server) jobIDByItem(ctx context.Context, jobItemID, userID string) (string, bool) {
	var id string
	err := s.db.QueryRow(ctx,
		`SELECT id FROM send_managed.jobs WHERE job_item_id = $1 AND user_id = $2`, jobItemID, userID).Scan(&id)
	if err != nil {
		return "", false
	}
	return id, true
}

// jobStateByItem returns the current state for a job_item's send_managed job, scoped to userID.
func (s *Server) jobStateByItem(ctx context.Context, jobItemID, userID string) (string, bool) {
	var state string
	err := s.db.QueryRow(ctx,
		`SELECT state::text FROM send_managed.jobs WHERE job_item_id = $1 AND user_id = $2`, jobItemID, userID).Scan(&state)
	if err != nil {
		return "", false
	}
	return state, true
}

// reportRow is the clean per-job report shape (§6.3). The last four fields are INPUTS to the published
// `reason` / `error_class` (item_reason.go) and are never serialized as they stand.
type reportRow struct {
	jobID             string
	state             string
	providerMessageID *string
	completedAt       *time.Time
	attemptCount      int

	lastErrorClass   *string
	lastErrorMessage *string // read only to tell a dispatcher-side requeue from an SMTP failure; never serialized
	terminalReason   *string
}

// readReport fetches the clean state for a job by job_id OR job_item_id, SCOPED to the calling
// tenant (userID). Only the external-safe columns are selected (§6.3); the SMTP response / error
// reason / credential are never read here. A job that exists but belongs to another tenant matches
// 0 rows → (false) → the handler returns the SAME 404-style not-found as a non-existent job, so a
// caller cannot distinguish "not mine" from "does not exist" (no existence disclosure — OD-25).
func (s *Server) readReport(ctx context.Context, jobID, jobItemID, userID string) (reportRow, bool, error) {
	var (
		rr  reportRow
		err error
	)
	if jobID != "" {
		err = s.db.QueryRow(ctx,
			`SELECT id, state::text, provider_message_id, completed_at, attempt_count,
			        last_error_class::text, last_error_message, terminal_reason
			 FROM send_managed.jobs WHERE id = $1 AND user_id = $2`, jobID, userID).
			Scan(&rr.jobID, &rr.state, &rr.providerMessageID, &rr.completedAt, &rr.attemptCount,
				&rr.lastErrorClass, &rr.lastErrorMessage, &rr.terminalReason)
	} else {
		err = s.db.QueryRow(ctx,
			`SELECT id, state::text, provider_message_id, completed_at, attempt_count,
			        last_error_class::text, last_error_message, terminal_reason
			 FROM send_managed.jobs WHERE job_item_id = $1 AND user_id = $2`, jobItemID, userID).
			Scan(&rr.jobID, &rr.state, &rr.providerMessageID, &rr.completedAt, &rr.attemptCount,
				&rr.lastErrorClass, &rr.lastErrorMessage, &rr.terminalReason)
	}
	if err != nil {
		if isNoRows(err) {
			return reportRow{}, false, nil
		}
		return reportRow{}, false, err
	}
	return rr, true, nil
}
