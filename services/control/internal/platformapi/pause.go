package platformapi

// pause.go — POST /v1/pause and POST /v1/resume: the platform holds ONE campaign, and lets it continue.
//
// THE GAP. cancel is terminal and the dispatch rung is operator-wide; there was no way to stop a single
// tenant's campaign from being claimed and then let the SAME campaign carry on where it stopped. A user who
// pauses a running send must be able to do exactly that, and know that nothing is lost and nothing goes out twice.
//
// THE CONTRACT (additive; Domain A auth; same envelope, tenant selector and error codes as /v1/cancel):
//
//	POST /v1/pause   {"campaign_id": <uuid>, "user_id": <uuid>}
//	POST /v1/resume  {"campaign_id": <uuid>, "user_id": <uuid>}
//	200  {"campaign_id": …, "paused": bool, "changed": bool, "state": "...",
//	      "queued": n, "in_flight": m, "terminal": k}
//
//   - user_id is the TENANT selector, exactly as on /v1/cancel, /v1/run and /v1/report: every statement here is
//     scoped to (campaign_id, user_id). A campaign of another tenant, and a campaign id that does not exist, are
//     the SAME thing — "no items under this id for this tenant" — and answer the SAME 200
//     {paused:false, changed:false, state:"empty", queued:0, in_flight:0, terminal:0}, never an existence signal.
//   - THE SEMANTICS OF A PAUSE. While the campaign has a row in send_managed.campaign_pauses its UNCLAIMED items
//     (state queued) are not claimed by the dispatcher: the claim statements refuse them (dispatch.go claimQuery,
//     loop.go claimForUserQuery) and the claim transaction re-checks the pause under a shared advisory lock before
//     it commits (see "THE LOCK"). Nothing about any item changes: a pending item stays queued, no job_events row
//     is written, and items already assigned/sending FINISH and report once, exactly as before. If an in-flight
//     attempt FAILS it returns to queued as it always did — and stays there, unclaimed, until the resume. A
//     resume deletes the row; the dispatcher claims the queued items on its next tick and the campaign continues
//     where it stopped. Every item is claimed once per attempt, as ever: pausing creates no second claim path and
//     resume re-sends nothing that was sent (a sent item is terminal).
//   - THE STATE IS STORED, in the module's own schema (send_managed_0031), so a restart of the Control or of a
//     worker leaves the campaign paused.
//   - IDEMPOTENT. A pause of a paused campaign, and a resume of a campaign that is not paused, answer 200 with the
//     campaign's current state, change nothing and write no event (changed:false). An actual change writes exactly
//     ONE send_managed.campaign_events row, in the same transaction as the change.
//   - WHAT THERE IS NOTHING TO PAUSE. A pause needs unclaimed or in-flight work that is still the campaign's to
//     do ("live": queued/assigned/sending and NOT flagged by a cancel). A campaign with no items for this tenant
//     (state "empty"), one whose items are all final ("complete") and one a cancel has settled ("cancelled") are a
//     no-op 200 that stores nothing — a pause row for them would hold nothing and, worse, would silently hold the
//     NEXT item the platform submits under that id. A pause never un-cancels anything: it cannot touch a
//     cancelled item, and a resume never changes an item's state.
//   - CANCEL ENDS A PAUSE. POST /v1/cancel flags every live item and then releases the campaign's pause (cancel.go
//     releasePauseForCancel, one released_by_cancel event). So "a cancelled campaign is not paused": its queued
//     items are cancelled, nothing is left to hold, and an item the platform submits under the same campaign id
//     afterwards is new work, as cancel has always documented.
//   - NOT GATED BY THE DISPATCH RUNG, like cancel: a tenant can pause and resume at every rung, `stopped`
//     included. Resume clears the campaign's own flag only; at a paused rung nothing is claimed anyway, and the
//     report's dispatch_paused says so — a DIFFERENT thing from this campaign's `paused`.
//
// `state` is derived, never stored: paused (a row exists) | cancelled (a cancel flagged items and no live work is
// left) | complete (every item final, none cancelled) | running (live work, not paused) | empty (no items). It is
// a summary of facts the module already holds, not a new item state.
//
// THE LOCK. pause, resume and cancel's release take a transaction-scoped EXCLUSIVE advisory lock on
// send_managed.fn_campaign_pause_lock_key(campaign, user) BEFORE they read anything, and the claim transaction
// takes the SHARED lock for each campaign it claimed from and then re-reads campaign_pauses with a fresh
// snapshot before it commits (dispatch.go claimedCampaignPausedNow). That is what makes "no claim commits after
// a pause has returned" true instead of probable; the interleave is forced, not hoped for
// (internal/dispatch/pause_test.go, CLAUDE.md Rule 10). The same lock serializes a pause against a concurrent
// cancel, so the cancel's release cannot run before a pause that read pre-cancel state and then leave a stale
// row. Nothing here holds an account or a job row lock while it waits (Rule 9): pause and resume read job rows
// without locking them.

import (
	"context"
	"log"
	"net/http"
)

// campaignPauseLockSQL takes the EXCLUSIVE form of the campaign's pause lock for the rest of the transaction.
// The key comes from the schema function, the one definition both this package and internal/dispatch use.
const campaignPauseLockSQL = `SELECT pg_advisory_xact_lock(send_managed.fn_campaign_pause_lock_key($1::uuid, $2::uuid))`

// campaignFactsSQL reads, in ONE statement and so one snapshot, everything the decision and the answer need.
// `live` is the work that is still the campaign's to do: queued/assigned/sending and NOT flagged by a cancel.
// `flagged` is whether a cancel ever reached this campaign. `paused` is the stored flag.
const campaignFactsSQL = `
SELECT COUNT(*),
       COUNT(*) FILTER (WHERE state = 'queued'),
       COUNT(*) FILTER (WHERE state IN ('assigned', 'sending')),
       COUNT(*) FILTER (WHERE state IN ('sent', 'failed', 'bounced', 'cancelled')),
       COUNT(*) FILTER (WHERE state IN ('queued', 'assigned', 'sending') AND cancel_requested_at IS NULL),
       COUNT(*) FILTER (WHERE cancel_requested_at IS NOT NULL),
       EXISTS (SELECT 1 FROM send_managed.campaign_pauses WHERE campaign_id = $1::uuid AND user_id = $2::uuid)
  FROM send_managed.jobs
 WHERE campaign_id = $1::uuid AND user_id = $2::uuid`

const campaignPauseInsertSQL = `
INSERT INTO send_managed.campaign_pauses (campaign_id, user_id) VALUES ($1::uuid, $2::uuid)
ON CONFLICT (campaign_id, user_id) DO NOTHING`

const campaignPauseDeleteSQL = `
DELETE FROM send_managed.campaign_pauses WHERE campaign_id = $1::uuid AND user_id = $2::uuid`

// campaignEventInsertSQL writes the audit row. actor is 'system', the actor every platform-API write uses
// (cancel sets the same GUC); request_id is the id the caller's response carries, or NULL when there is none.
const campaignEventInsertSQL = `
INSERT INTO send_managed.campaign_events (campaign_id, user_id, actor, action, request_id)
VALUES ($1::uuid, $2::uuid, 'system'::send_managed.event_actor, $3::text, NULLIF($4::text, ''))`

// The campaign summary states. A closed set, documented in Docs/api-contract.md.
const (
	campaignStateEmpty     = "empty"
	campaignStateRunning   = "running"
	campaignStatePaused    = "paused"
	campaignStateCancelled = "cancelled"
	campaignStateComplete  = "complete"
)

// The campaign_events actions this package writes (the CHECK in send_managed_0031 admits exactly these).
const (
	campaignActionPause            = "pause"
	campaignActionResume           = "resume"
	campaignActionReleasedByCancel = "released_by_cancel"
)

// campaignFacts is what campaignFactsSQL returns.
type campaignFacts struct {
	Total    int
	Queued   int
	InFlight int
	Terminal int
	Live     int  // queued/assigned/sending and not flagged by a cancel
	Flagged  int  // items a cancel reached
	Paused   bool // the stored flag
}

// campaignStateOf derives the summary state. Pure, so the whole table is asserted without a database.
// The stored flag wins: a campaign that has a pause row reads `paused` whatever its items look like, because
// the row is what the claim obeys and what a resume clears; cancel releases the row, so paused+cancelled is
// only ever a transient between cancel's flag step and its release step.
func campaignStateOf(f campaignFacts) string {
	switch {
	case f.Paused:
		return campaignStatePaused
	case f.Total == 0:
		return campaignStateEmpty
	case f.Live == 0 && f.Flagged > 0:
		return campaignStateCancelled
	case f.Live == 0:
		return campaignStateComplete
	default:
		return campaignStateRunning
	}
}

// campaignControlReq is the POST /v1/pause and POST /v1/resume body: the same two fields as /v1/cancel.
type campaignControlReq struct {
	CampaignID string `json:"campaign_id"` // the campaign to pause / resume
	UserID     string `json:"user_id"`     // the owning tenant (OD-25 option b), REQUIRED
}

// campaignControlResult is the 200 body of both routes.
type campaignControlResult struct {
	CampaignID string `json:"campaign_id"`
	Paused     bool   `json:"paused"`    // the stored flag AFTER the call
	Changed    bool   `json:"changed"`   // true iff THIS call changed it (and therefore wrote one campaign_events row)
	State      string `json:"state"`     // campaignStateOf, AFTER the call
	Queued     int    `json:"queued"`    // items waiting to be claimed (unchanged by either call)
	InFlight   int    `json:"in_flight"` // assigned + sending: finishing, reported once as usual
	Terminal   int    `json:"terminal"`  // sent + failed + bounced + cancelled
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	s.handleCampaignControl(w, r, campaignActionPause)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	s.handleCampaignControl(w, r, campaignActionResume)
}

// handleCampaignControl is the shared handler: validation identical to /v1/cancel's (required vs malformed are
// reported distinctly, the vocabulary run and report use for the same two fields), then the locked operation.
func (s *Server) handleCampaignControl(w http.ResponseWriter, r *http.Request, action string) {
	var req campaignControlReq
	if e := decodeStrict(r.Body, &req); e != nil {
		s.fail(w, r, e)
		return
	}
	if req.CampaignID == "" {
		s.fail(w, r, newErr(codeValidationFailed, "campaign_id_required").
			withDetails(fieldDetail{Field: "campaign_id", Issue: issueRequired}))
		return
	}
	if !uuidRe.MatchString(req.CampaignID) {
		s.fail(w, r, newErr(codeValidationFailed, "campaign_id_malformed").
			withDetails(fieldDetail{Field: "campaign_id", Issue: issueMalformed}))
		return
	}
	if req.UserID == "" {
		s.fail(w, r, newErr(codeValidationFailed, "user_id_required").
			withDetails(fieldDetail{Field: "user_id", Issue: issueRequired}))
		return
	}
	if !uuidRe.MatchString(req.UserID) {
		s.fail(w, r, newErr(codeValidationFailed, "user_id_malformed").
			withDetails(fieldDetail{Field: "user_id", Issue: issueMalformed}))
		return
	}

	ctx, cancel := dbCtx(r.Context())
	defer cancel()

	res, err := s.controlCampaign(ctx, action, req.CampaignID, req.UserID)
	if err != nil {
		// The database error stays in the log, keyed by the request id the caller's envelope carries; the
		// caller gets the fixed internal_error sentence (two-vocabulary rule).
		log.Printf("platformapi: %s failed request_id=%s: %v", action, requestIDFrom(ctx), err)
		s.fail(w, r, newErr(codeInternalError, action+"_failed"))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// controlCampaign runs one pause or resume in a single transaction: lock, read the facts, decide, write the
// change and its event, commit. The answer is built from the facts read under the lock plus the change just
// made, so it describes the campaign as this call left it.
func (s *Server) controlCampaign(ctx context.Context, action, campaignID, userID string) (campaignControlResult, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return campaignControlResult{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, campaignPauseLockSQL, campaignID, userID); err != nil {
		return campaignControlResult{}, err
	}
	var f campaignFacts
	if err := tx.QueryRow(ctx, campaignFactsSQL, campaignID, userID).
		Scan(&f.Total, &f.Queued, &f.InFlight, &f.Terminal, &f.Live, &f.Flagged, &f.Paused); err != nil {
		return campaignControlResult{}, err
	}

	changed := false
	switch action {
	case campaignActionPause:
		// Only a campaign with live work is worth a row (see the file header): a no-op for empty / complete /
		// cancelled, and for a campaign that is already paused.
		if !f.Paused && f.Live > 0 {
			tag, err := tx.Exec(ctx, campaignPauseInsertSQL, campaignID, userID)
			if err != nil {
				return campaignControlResult{}, err
			}
			if tag.RowsAffected() == 1 {
				if _, err := tx.Exec(ctx, campaignEventInsertSQL, campaignID, userID, campaignActionPause, requestIDFrom(ctx)); err != nil {
					return campaignControlResult{}, err
				}
				f.Paused, changed = true, true
			}
		}
	case campaignActionResume:
		if f.Paused {
			tag, err := tx.Exec(ctx, campaignPauseDeleteSQL, campaignID, userID)
			if err != nil {
				return campaignControlResult{}, err
			}
			if tag.RowsAffected() == 1 {
				if _, err := tx.Exec(ctx, campaignEventInsertSQL, campaignID, userID, campaignActionResume, requestIDFrom(ctx)); err != nil {
					return campaignControlResult{}, err
				}
				f.Paused, changed = false, true
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return campaignControlResult{}, err
	}
	return campaignControlResult{
		CampaignID: campaignID,
		Paused:     f.Paused,
		Changed:    changed,
		State:      campaignStateOf(f),
		Queued:     f.Queued,
		InFlight:   f.InFlight,
		Terminal:   f.Terminal,
	}, nil
}

// releasePauseForCancel is the third step of POST /v1/cancel (cancel.go): once every live item of the campaign
// has been flagged (step 1) and the queued ones cancelled (step 2), a pause on the campaign holds nothing and is
// ended — one released_by_cancel event when a row was actually deleted, nothing otherwise. It runs AFTER the
// flag step on purpose: releasing first would open a window in which the dispatcher could claim an item that is
// not yet flagged. It takes the same exclusive lock as pause and resume, which is what stops a pause that read
// pre-cancel facts from committing a row after this has run.
func (s *Server) releasePauseForCancel(ctx context.Context, campaignID, userID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, campaignPauseLockSQL, campaignID, userID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, campaignPauseDeleteSQL, campaignID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		if _, err := tx.Exec(ctx, campaignEventInsertSQL, campaignID, userID, campaignActionReleasedByCancel, requestIDFrom(ctx)); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// readCampaignPaused is the report's `paused`: the stored flag, nothing derived. Tenant-scoped like every
// other read of the report, so a foreign or unknown campaign reads false.
func (s *Server) readCampaignPaused(ctx context.Context, campaignID, userID string) (bool, error) {
	var paused bool
	err := s.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM send_managed.campaign_pauses WHERE campaign_id = $1::uuid AND user_id = $2::uuid)`,
		campaignID, userID).Scan(&paused)
	return paused, err
}
