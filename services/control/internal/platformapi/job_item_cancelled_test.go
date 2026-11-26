package platformapi

// job_item_cancelled_test.go — ADR-0018: POST /v1/run REFUSES a job item the platform has marked
// public.job_items.status = 'cancelled' (the terminal marker the platform gives a never-submitted item when its job
// expires, is cancelled or fails before submission), with 409 and the additive external code `job_item_cancelled`,
// and runs every other item exactly as it always did. Real Postgres, real HTTP against the production Server
// (CLAUDE.md Rule 3); the platform's write is a direct UPDATE on the clone's public.job_items as its superuser,
// which is what the platform's role does to that table in production.
//
// Each property has its paired control, so a route that refuses everything, or nothing, cannot pass:
//   - the refusal (409, no job row, no event) has the SAME campaign's unmarked item running 202 beside it, and the
//     marked item running 202 once the marker is taken off (so the refusal is the status and nothing else);
//   - "only cancelled is refused" is one table over every kind of value, the refused row among them;
//   - another tenant's cancelled item is the same 404 as an unknown id, while its owner gets the 409 in the same
//     database (so the 404 is the tenant scope, not a bug in the guard);
//   - a replay of an item that already has a job stays 200 after the item is marked, with a never-run marked item
//     refused beside it;
//   - the two statements that touch the item each carry the exclusion, proven by FORCED interleaves (CLAUDE.md
//     Rule 10): a marker committed between the read and the insert is caught by the insert alone; a marker committed
//     while the run waits for its per-user lock is honoured; a job that appears while the run waits wins over the
//     marker. Every interleave is shown to have happened (the run is observed blocked on the held lock), and each has
//     its no-marker control.
//
// What a refusal does to a RUNNING STACK (the sink holds nothing for the recipient; the control item of the same
// campaign is sent once) is tests/harness/phase15_item_cancelled.sh.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// --- helpers ---------------------------------------------------------------------------------------------------

// seedItemStatus inserts a public.job_items row with an explicit status: a non-nil status is written as it is, nil
// writes NULL, and omitColumn leaves the column out of the INSERT altogether (what module 3's test-send and the
// platform's own insert do when they rely on the table's default).
func (e *testEnv) seedItemStatus(t *testing.T, campaignID, userID, recipient string, status *string, omitColumn bool) string {
	t.Helper()
	var (
		id  string
		err error
	)
	if omitColumn {
		err = e.admin.QueryRow(bgctx(),
			`INSERT INTO public.job_items (campaign_id, user_id, recipient_email, rendered_subject, rendered_body, reply_to)
			 VALUES ($1, $2, $3, 'Subj', '<p>b</p>', 'reply@ourdomain.com') RETURNING id`,
			campaignID, userID, recipient).Scan(&id)
	} else {
		err = e.admin.QueryRow(bgctx(),
			`INSERT INTO public.job_items (campaign_id, user_id, recipient_email, rendered_subject, rendered_body, reply_to, status)
			 VALUES ($1, $2, $3, 'Subj', '<p>b</p>', 'reply@ourdomain.com', $4) RETURNING id`,
			campaignID, userID, recipient, status).Scan(&id)
	}
	if err != nil {
		t.Fatalf("seed job_item with status: %v", err)
	}
	return id
}

// setItemStatus is the platform's write: a direct UPDATE of public.job_items.status, committed.
func (e *testEnv) setItemStatus(t *testing.T, itemID, status string) {
	t.Helper()
	if _, err := e.admin.Exec(bgctx(), `UPDATE public.job_items SET status=$1 WHERE id=$2`, status, itemID); err != nil {
		t.Fatalf("mark job_item %s as %q: %v", itemID, status, err)
	}
}

// itemStatus reads the status back (the module must never have written it).
func (e *testEnv) itemStatus(t *testing.T, itemID string) *string {
	t.Helper()
	var s *string
	if err := e.admin.QueryRow(bgctx(), `SELECT status FROM public.job_items WHERE id=$1`, itemID).Scan(&s); err != nil {
		t.Fatalf("read job_item status: %v", err)
	}
	return s
}

// jobsForItem counts the send_managed.jobs rows frozen from one item.
func (e *testEnv) jobsForItem(t *testing.T, itemID string) int {
	t.Helper()
	var n int
	if err := e.admin.QueryRow(bgctx(), `SELECT count(*) FROM send_managed.jobs WHERE job_item_id=$1`, itemID).Scan(&n); err != nil {
		t.Fatalf("count jobs for item: %v", err)
	}
	return n
}

// totalJobEvents counts every job_events row in the clone: a refused run must write none.
func (e *testEnv) totalJobEvents(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.admin.QueryRow(bgctx(), `SELECT count(*) FROM send_managed.job_events`).Scan(&n); err != nil {
		t.Fatalf("count job_events: %v", err)
	}
	return n
}

// holdCampaignStartLock opens a transaction on the clone's admin connection that holds the per-user advisory lock
// createJob takes before it reads the item (the key expression is createJob's own). Every run for this tenant then
// waits for it, which is what lets a test write to the platform's table at a point the run has provably not yet
// reached. The caller commits it (releasing the lock) and must not use e.admin for anything else meanwhile: read
// through e.pool.
func (e *testEnv) holdCampaignStartLock(t *testing.T, userID string) pgx.Tx {
	t.Helper()
	tx, err := e.admin.Begin(bgctx())
	if err != nil {
		t.Fatalf("begin lock holder: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(bgctx()) }) // a no-op once committed
	if _, err := tx.Exec(bgctx(),
		`SELECT pg_advisory_xact_lock(hashtext('send_managed.campaign_start:' || $1::text))`, userID); err != nil {
		t.Fatalf("hold the campaign-start lock: %v", err)
	}
	return tx
}

// awaitAsyncAny is awaitAsync without the 200 requirement: these tests wait for 202, 200 and 409 alike.
func awaitAsyncAny(t *testing.T, ch <-chan asyncResp) resp {
	t.Helper()
	select {
	case out := <-ch:
		if out.err != nil {
			t.Fatalf("call failed: %v", out.err)
		}
		return out.r
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not return within 30s after the lock holder committed")
	}
	return resp{}
}

func runBody(itemID, userID string) map[string]any {
	return map[string]any{"job_item_id": itemID, "user_id": userID}
}

// --- unit: no database ------------------------------------------------------------------------------------------

// TestJobItemCancelled_CodeAndEnvelope_NeedNoDatabase — the code is registered the way the contract says (409, a fixed
// message, a published spelling) and leaves through the envelope as exactly {code, message, request_id}: no details
// (the detail vocabulary is closed and this adds no slug), and the INTERNAL reason (which says which statement saw
// the marker) is never serialized. The paired control is a different code through the same writer, so a writer that
// always answers 409 job_item_cancelled cannot pass.
func TestJobItemCancelled_CodeAndEnvelope_NeedNoDatabase(t *testing.T) {
	if codeJobItemCancelled != "job_item_cancelled" {
		t.Fatalf("the published spelling is part of the contract: got %q", codeJobItemCancelled)
	}
	if got := codeStatus[codeJobItemCancelled]; got != http.StatusConflict {
		t.Fatalf("codeStatus[job_item_cancelled] = %d, want 409 (the family run's state conflicts already answer in)", got)
	}
	if fixedMessages[codeJobItemCancelled] == "" {
		t.Fatal("job_item_cancelled has no fixed message — its envelope would carry an empty message")
	}
	if logLevelFor(codeJobItemCancelled) != "warn" {
		t.Fatalf("logLevelFor(job_item_cancelled) = %q, want warn (a refusal of the caller's request, not a module fault)", logLevelFor(codeJobItemCancelled))
	}

	render := func(e *apiError) (int, map[string]any, string) {
		rec := httptest.NewRecorder()
		writeError(rec, "req_unit", e)
		var env map[string]map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("the envelope is not JSON: %v: %s", err, rec.Body.String())
		}
		return rec.Code, env["error"], rec.Body.String()
	}

	for _, reason := range []string{"job_item_cancelled_at_read", "job_item_cancelled_before_insert"} {
		status, body, raw := render(newErr(codeJobItemCancelled, reason))
		if status != http.StatusConflict {
			t.Fatalf("HTTP %d, want 409: %s", status, raw)
		}
		if len(body) != 3 || body["code"] != codeJobItemCancelled || body["message"] != fixedMessages[codeJobItemCancelled] || body["request_id"] != "req_unit" {
			t.Fatalf("the envelope must be exactly {code, message, request_id} with the fixed message: %s", raw)
		}
		if strings.Contains(raw, "_at_read") || strings.Contains(raw, "before_insert") {
			t.Fatalf("the INTERNAL reason %q leaked into the client envelope (two-vocabulary rule): %s", reason, raw)
		}
	}

	// control: the same writer says something else for another code.
	status, body, _ := render(newErr(codeConflict, "user_campaign_active"))
	if status != http.StatusConflict || body["code"] != codeConflict {
		t.Fatalf("control: conflict rendered as HTTP %d code=%v", status, body["code"])
	}
	if body["code"] == codeJobItemCancelled {
		t.Fatal("control: conflict and job_item_cancelled are the same code — the new code is not distinct")
	}
}

// --- the refusal and the partition ------------------------------------------------------------------------------

// TestRunItemStatus_OnlyCancelledIsRefused — ONE table over every kind of status, each a fresh tenant with its own
// campaign (so the one-active-campaign rule never interferes). Everything runs exactly as before — 202, state
// queued, the row frozen from the item — except the single value `cancelled`, which is refused 409
// job_item_cancelled with NO job row. The values that must run include the ones a careless rewrite would exclude: the
// column omitted (the table's default), NULL (the fixture tables declare no default, and `status <> 'cancelled'`
// would be NULL, i.e. drop the row), another vocabulary value, and a near-miss spelling (the guard is one exact value,
// not a pattern).
func TestRunItemStatus_OnlyCancelledIsRefused(t *testing.T) {
	e := newTestEnv(t, "jicpartition")

	cases := []struct {
		name       string
		status     *string
		omitColumn bool
		wantStatus int
		wantCode   string // "" = accepted
	}{
		{name: "column omitted (the table's default)", omitColumn: true, wantStatus: 202},
		{name: "pending (what module 3 writes, the old default)", status: ptr("pending"), wantStatus: 202},
		{name: "NULL (the fixture tables declare no default): the exclusion is NULL-safe", status: nil, wantStatus: 202},
		{name: "another value the table allows (sent)", status: ptr("sent"), wantStatus: 202},
		{name: "a near-miss spelling (canceled) is not the marker", status: ptr("canceled"), wantStatus: 202},
		{name: "cancelled: the platform's terminal marker", status: ptr("cancelled"), wantStatus: 409, wantCode: codeJobItemCancelled},
	}

	refused, accepted := 0, 0
	for i, c := range cases {
		user := e.seedUser(t, "jicpart"+strings.Repeat("x", i)+"@example.com")
		recipient := "jicpart-" + strings.Repeat("x", i) + "@example.com"
		item := e.seedItemStatus(t, user, user, recipient, c.status, c.omitColumn)

		r := e.runItem(t, item, user)
		if r.status != c.wantStatus || r.errorCode() != c.wantCode {
			t.Fatalf("%s: run answered HTTP %d code=%q, want HTTP %d code=%q; body=%s", c.name, r.status, r.errorCode(), c.wantStatus, c.wantCode, r.raw)
		}
		if c.wantCode != "" {
			refused++
			if n := e.jobsForItem(t, item); n != 0 {
				t.Fatalf("%s: a refused run left %d job row(s) for the item, want 0", c.name, n)
			}
			continue
		}
		accepted++
		if r.str("state") != "queued" || r.str("job_id") == "" {
			t.Fatalf("%s: accepted run answered %s, want state queued and a job_id", c.name, r.raw)
		}
		var gotRecipient, gotState, gotUser string
		if err := e.admin.QueryRow(bgctx(),
			`SELECT recipient_email, state::text, user_id::text FROM send_managed.jobs WHERE id=$1`, r.str("job_id")).
			Scan(&gotRecipient, &gotState, &gotUser); err != nil {
			t.Fatalf("%s: read the frozen job: %v", c.name, err)
		}
		if gotRecipient != recipient || gotState != "queued" || gotUser != user {
			t.Fatalf("%s: the job froze recipient=%q state=%q user=%q, want %q queued %q", c.name, gotRecipient, gotState, gotUser, recipient, user)
		}
	}
	if refused != 1 || accepted != len(cases)-1 {
		t.Fatalf("the table exercised %d refusal(s) and %d acceptance(s): it must hold exactly one refusal and every other row accepted", refused, accepted)
	}
}

// TestRunCancelledItem_IsRefusedWithTheNewCode_AndWritesNothing — the refusal in detail. The item is the platform's
// (a real row marked by a real UPDATE) and the caller is its owner: the answer is 409 with the additive code, the
// fixed message, a request id and nothing else; no job row, no job_events row and no change to the item (the module
// never writes the platform's table); describe publishes the code with the status it really answers. CONTROLS in the
// same database: an unmarked item of the same campaign runs 202 (the route works, and the one-campaign rule is not
// what refused); and once the marker is taken off, the very same item runs 202 (the refusal was the status).
func TestRunCancelledItem_IsRefusedWithTheNewCode_AndWritesNothing(t *testing.T) {
	e := newTestEnv(t, "jicrefuse")
	user := e.seedUser(t, "jicrefuse@example.com")
	campaign := e.newCampaignID(t)
	dead := e.seedJobItemCampaign(t, campaign, user, "jic-dead@example.com")
	live := e.seedJobItemCampaign(t, campaign, user, "jic-live@example.com")
	e.setItemStatus(t, dead, "cancelled")

	desc := e.do(t, "GET", "/v1/describe", nil).requireStatus(t, 200)
	published := map[string]int{}
	for _, item := range desc.body["error_codes"].([]any) {
		m := item.(map[string]any)
		published[m["code"].(string)] = int(m["http_status"].(float64))
	}

	jobsBefore, eventsBefore := e.jobRowCount(t), e.totalJobEvents(t)
	r := e.runItem(t, dead, user)
	assertPublishedCode(t, published, r, codeJobItemCancelled)
	if r.status != 409 {
		t.Fatalf("HTTP %d, want 409; body=%s", r.status, r.raw)
	}
	errBody, _ := r.body["error"].(map[string]any)
	requestID, _ := errBody["request_id"].(string)
	if len(errBody) != 3 || errBody["message"] != fixedMessages[codeJobItemCancelled] || !strings.HasPrefix(requestID, "req_") {
		t.Fatalf("the envelope must be exactly {code, message, request_id}: %s", r.raw)
	}
	if strings.Contains(r.raw, "_at_read") || strings.Contains(r.raw, "before_insert") {
		t.Fatalf("an internal reason leaked into the client envelope: %s", r.raw)
	}
	if got := e.jobRowCount(t); got != jobsBefore {
		t.Fatalf("jobs: %d -> %d, a refused run must create none", jobsBefore, got)
	}
	if got := e.totalJobEvents(t); got != eventsBefore {
		t.Fatalf("job_events: %d -> %d, a refused run must write none", eventsBefore, got)
	}
	if s := e.itemStatus(t, dead); s == nil || *s != "cancelled" {
		t.Fatalf("the item's status is %v after the run: the module must not write the platform's table", s)
	}
	// nothing to report either: the refusal created no job to reflect.
	e.do(t, "GET", "/v1/report?job_item_id="+dead+"&user_id="+user, nil).requireStatus(t, 404)

	// CONTROL 1: the unmarked item of the SAME campaign runs.
	ok := e.runItem(t, live, user).requireStatus(t, 202)
	if ok.str("state") != "queued" || e.jobsForItem(t, live) != 1 {
		t.Fatalf("control: the unmarked item did not run normally: %s", ok.raw)
	}
	// CONTROL 2: the refusal was the status and nothing else. (The platform never moves the marker back; the test does,
	// to show the same item, same tenant, same campaign, runs the moment it is not marked.)
	e.setItemStatus(t, dead, "pending")
	again := e.runItem(t, dead, user).requireStatus(t, 202)
	if again.str("state") != "queued" || e.jobsForItem(t, dead) != 1 {
		t.Fatalf("control: the un-marked item did not run: %s", again.raw)
	}
}

// TestRunCancelledItem_AnotherTenantsItemIsAPlainNotFound — tenant B asks to run tenant A's cancelled item. The
// answer is byte-for-byte the answer for an id that does not exist and for A's UNMARKED item: 404 not_found with the
// job_item_id detail, and nothing in it that says "cancelled". Only the owner learns the item is cancelled (409), in the
// same database, which also shows B's 404 is the tenant scope and not a defect of the guard.
func TestRunCancelledItem_AnotherTenantsItemIsAPlainNotFound(t *testing.T) {
	e := newTestEnv(t, "jicxtenant")
	userA := e.seedUser(t, "jicxA@example.com")
	userB := e.seedUser(t, "jicxB@example.com")
	campaignA := e.newCampaignID(t)
	cancelledA := e.seedJobItemCampaign(t, campaignA, userA, "jicx-cancelled@example.com")
	pendingA := e.seedJobItemCampaign(t, campaignA, userA, "jicx-pending@example.com")
	e.setItemStatus(t, cancelledA, "cancelled")
	unknown := e.newCampaignID(t) // any uuid that is no item

	var reference resp
	for i, c := range []struct{ name, item string }{
		{"A's cancelled item", cancelledA},
		{"an id that does not exist", unknown},
		{"A's unmarked item", pendingA},
	} {
		r := e.runItem(t, c.item, userB)
		if r.status != 404 || r.errorCode() != codeNotFound {
			t.Fatalf("B running %s: HTTP %d code=%q, want 404 not_found; body=%s", c.name, r.status, r.errorCode(), r.raw)
		}
		if strings.Contains(strings.ToLower(r.raw), "cancel") {
			t.Fatalf("B running %s: the answer mentions the item's state, which is an existence signal across tenants: %s", c.name, r.raw)
		}
		if i == 0 {
			reference = r
			continue
		}
		if r.errorMessageOnly() != reference.errorMessageOnly() || strings.Join(r.errorDetailFields(), ",") != strings.Join(reference.errorDetailFields(), ",") {
			t.Fatalf("B running %s answered differently from B running A's cancelled item:\n got: %s\nwant: %s", c.name, r.raw, reference.raw)
		}
	}
	if d := reference.errorDetailFields(); len(d) != 1 || d[0] != "job_item_id:not_found" {
		t.Fatalf("the not-found must carry exactly the job_item_id detail, got %v", d)
	}
	if e.jobRowCount(t) != 0 {
		t.Fatalf("B's attempts created %d job row(s), want 0", e.jobRowCount(t))
	}

	// CONTROL: the owner, authenticated the same way, is told the truth about its own item, and its unmarked item runs.
	own := e.runItem(t, cancelledA, userA)
	if own.status != 409 || own.errorCode() != codeJobItemCancelled {
		t.Fatalf("A running its own cancelled item: HTTP %d code=%q, want 409 job_item_cancelled; body=%s", own.status, own.errorCode(), own.raw)
	}
	e.runItem(t, pendingA, userA).requireStatus(t, 202)
}

// TestRunCancelledItem_AReplayOfAnItemThatAlreadyRanStaysTheReplay — WHICH WINS: the replay. An item is run (202,
// job J); the platform then marks it cancelled; running it again is still the idempotent replay (200, the SAME job,
// its current state), not a 409: the job was accepted before the marker, it already ran, and the marker guards only
// the creation of a job. Only one job exists. CONTROL: a never-run item of the same campaign marked the same way is
// refused 409, so the replay's 200 is not "the guard is off".
func TestRunCancelledItem_AReplayOfAnItemThatAlreadyRanStaysTheReplay(t *testing.T) {
	e := newTestEnv(t, "jicreplay")
	user := e.seedUser(t, "jicreplay@example.com")
	campaign := e.newCampaignID(t)
	ran := e.seedJobItemCampaign(t, campaign, user, "jic-ran@example.com")
	neverRan := e.seedJobItemCampaign(t, campaign, user, "jic-neverran@example.com")

	first := e.runItem(t, ran, user).requireStatus(t, 202)
	job := first.str("job_id")
	if job == "" {
		t.Fatalf("the first run returned no job_id: %s", first.raw)
	}

	e.setItemStatus(t, ran, "cancelled")
	e.setItemStatus(t, neverRan, "cancelled")

	replay := e.runItem(t, ran, user)
	if replay.status != 200 || replay.str("job_id") != job || replay.str("state") != "queued" {
		t.Fatalf("replay of an item that already ran, after the marker: HTTP %d body=%s, want 200 with job %s in state queued", replay.status, replay.raw, job)
	}
	if n := e.jobsForItem(t, ran); n != 1 {
		t.Fatalf("%d jobs for the replayed item, want exactly 1", n)
	}
	e.do(t, "GET", "/v1/report?job_item_id="+ran+"&user_id="+user, nil).requireStatus(t, 200)

	refused := e.runItem(t, neverRan, user)
	if refused.status != 409 || refused.errorCode() != codeJobItemCancelled {
		t.Fatalf("control: the never-run marked item answered HTTP %d code=%q, want 409 job_item_cancelled", refused.status, refused.errorCode())
	}
	if n := e.jobsForItem(t, neverRan); n != 0 {
		t.Fatalf("control: the refused item has %d job row(s), want 0", n)
	}
}

// --- the atomicity: forced interleaves --------------------------------------------------------------------------

// TestRunCancelledItem_AMarkerBetweenTheReadAndTheFreezeIsCaughtByTheFreeze — the property the freeze statement's own
// predicate exists for. createJob reads the item (jobItemReadSQL) and then freezes it (jobItemFreezeSQL) in one module
// transaction; the platform can commit its marker in between, and a guard on the read alone would let that run
// through. This runs the module's two REAL statements, the very constants createJob executes, on the module's own
// role in one READ COMMITTED transaction, and commits the marker (as the platform) after the first and before the
// second. The read saw the item unmarked (so the interleave HAPPENED: it is asserted, not hoped for); the freeze then
// returns no row and nothing is written; a read taken afterwards says cancelled (what createJob's second look uses
// to name the refusal). CONTROL: the identical sequence with no marker freezes the item.
func TestRunCancelledItem_AMarkerBetweenTheReadAndTheFreezeIsCaughtByTheFreeze(t *testing.T) {
	e := newTestEnv(t, "jicfreeze")
	user := e.seedUser(t, "jicfreeze@example.com")
	campaign := e.newCampaignID(t)
	raced := e.seedJobItemCampaign(t, campaign, user, "jic-raced@example.com")
	control := e.seedJobItemCampaign(t, campaign, user, "jic-freezecontrol@example.com")

	// sequence runs read -> (marker, if asked) -> freeze -> read, in one transaction of the module's role, rolled back at
	// the end so the control leaves nothing behind either.
	sequence := func(item string, mark bool) (readSawCancelled bool, freezeErr error, freezeID string, readAfterCancelled bool) {
		tx, err := e.pool.Begin(bgctx())
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer tx.Rollback(bgctx())
		if _, err := tx.Exec(bgctx(), "SELECT set_config('send_managed.actor', 'system', true)"); err != nil {
			t.Fatalf("set actor: %v", err)
		}
		var campaignID string
		if err := tx.QueryRow(bgctx(), jobItemReadSQL, item, user).Scan(&campaignID, &readSawCancelled); err != nil {
			t.Fatalf("the read statement: %v", err)
		}
		if mark {
			e.setItemStatus(t, item, "cancelled") // committed on the admin connection, between the two statements
		}
		freezeErr = tx.QueryRow(bgctx(), jobItemFreezeSQL, item, user).Scan(&freezeID)
		if errors.Is(freezeErr, pgx.ErrNoRows) {
			// what createJob does next: look again, in the same transaction, to name the refusal
			var again string
			if err := tx.QueryRow(bgctx(), jobItemReadSQL, item, user).Scan(&again, &readAfterCancelled); err != nil {
				t.Fatalf("the read after the freeze: %v", err)
			}
		}
		return
	}

	sawCancelled, ferr, fid, afterCancelled := sequence(raced, true)
	if sawCancelled {
		t.Fatal("the read already saw the marker, so the interleave this test is about did not happen")
	}
	if !errors.Is(ferr, pgx.ErrNoRows) || fid != "" {
		t.Fatalf("the freeze after a marker committed between the two statements returned (%q, %v), want no row: the guard on the read alone lets this run through", fid, ferr)
	}
	if !afterCancelled {
		t.Fatal("a read after the marker did not report cancelled")
	}
	if n := e.jobsForItem(t, raced); n != 0 {
		t.Fatalf("%d job row(s) for the raced item, want 0", n)
	}

	sawCancelled, ferr, fid, _ = sequence(control, false)
	if sawCancelled || ferr != nil || fid == "" {
		t.Fatalf("control: with no marker the read said cancelled=%v and the freeze returned (%q, %v), want an unmarked read and a job id", sawCancelled, fid, ferr)
	}
}

// TestRunCancelledItem_AMarkerWrittenWhileTheRunWaitsIsHonoured — the same property through the real route. The tenant's
// campaign-start lock is held on a second connection, the run is fired and OBSERVED blocked on it (it has passed its
// existing-job lookup and has not yet read the item), and the platform's marker is committed in the same transaction
// that releases the lock. The run then reads the marked item and is refused 409 with no job. CONTROL, same shape: with
// nothing marked while the run waits, the run is accepted 202.
func TestRunCancelledItem_AMarkerWrittenWhileTheRunWaitsIsHonoured(t *testing.T) {
	e := newTestEnv(t, "jicwait")
	user := e.seedUser(t, "jicwait@example.com")
	campaign := e.newCampaignID(t)
	control := e.seedJobItemCampaign(t, campaign, user, "jic-waitcontrol@example.com")
	marked := e.seedJobItemCampaign(t, campaign, user, "jic-waitmarked@example.com")

	// control: nothing marked while the run waits.
	holder := e.holdCampaignStartLock(t, user)
	ch := e.doAsync("POST", "/v1/run", runBody(control, user))
	e.waitBlocked(t, "campaign_start", 1) // PROOF OF CONTENTION: the run is waiting on the held lock
	if err := holder.Commit(bgctx()); err != nil {
		t.Fatalf("release the lock: %v", err)
	}
	if r := awaitAsyncAny(t, ch); r.status != 202 {
		t.Fatalf("control: HTTP %d body=%s, want 202", r.status, r.raw)
	}

	// the marker lands while the run waits.
	holder = e.holdCampaignStartLock(t, user)
	ch = e.doAsync("POST", "/v1/run", runBody(marked, user))
	e.waitBlocked(t, "campaign_start", 1)
	if _, err := holder.Exec(bgctx(), `UPDATE public.job_items SET status='cancelled' WHERE id=$1`, marked); err != nil {
		t.Fatalf("write the marker: %v", err)
	}
	if err := holder.Commit(bgctx()); err != nil { // marker and lock release are one commit
		t.Fatalf("commit the marker and release the lock: %v", err)
	}
	r := awaitAsyncAny(t, ch)
	if r.status != 409 || r.errorCode() != codeJobItemCancelled {
		t.Fatalf("a marker committed while the run waited: HTTP %d code=%q, want 409 job_item_cancelled; body=%s", r.status, r.errorCode(), r.raw)
	}
	if n := e.jobsForItem(t, marked); n != 0 {
		t.Fatalf("%d job row(s) for the marked item, want 0", n)
	}
}

// TestRunCancelledItem_AJobThatAppearsWhileTheRunWaitsBeatsTheMarker — the one interleave in which the guard could
// contradict the replay rule: a first run created the job and committed, the platform marked the item, and a second run
// that had already passed its existing-job lookup (it was waiting for the tenant's lock) only now reads the item. The
// second run must answer the replay (200, the job that exists), not 409. The first run's committed job is stood in for
// by the same INSERT ... SELECT createJob runs, written by the admin connection in the same transaction as the marker,
// while the second run is observed blocked on the held lock. CONTROL: with the marker but NO job, the same wait
// ends in 409, so the 200 is the job's doing.
func TestRunCancelledItem_AJobThatAppearsWhileTheRunWaitsBeatsTheMarker(t *testing.T) {
	e := newTestEnv(t, "jicwinner")
	user := e.seedUser(t, "jicwinner@example.com")
	campaign := e.newCampaignID(t)
	withJob := e.seedJobItemCampaign(t, campaign, user, "jic-withjob@example.com")
	withoutJob := e.seedJobItemCampaign(t, campaign, user, "jic-withoutjob@example.com")

	// the job appears together with the marker.
	holder := e.holdCampaignStartLock(t, user)
	ch := e.doAsync("POST", "/v1/run", runBody(withJob, user))
	e.waitBlocked(t, "campaign_start", 1)
	var jobID string
	if _, err := holder.Exec(bgctx(), `SELECT set_config('send_managed.actor', 'system', true)`); err != nil {
		t.Fatalf("set actor: %v", err)
	}
	if err := holder.QueryRow(bgctx(),
		`INSERT INTO send_managed.jobs (job_item_id, campaign_id, user_id, recipient_email, rendered_subject, rendered_body, rendered_text, reply_to, state, next_attempt_at)
		 SELECT ji.id, ji.campaign_id, ji.user_id, ji.recipient_email, ji.rendered_subject, ji.rendered_body, ji.rendered_text, ji.reply_to, 'queued', NOW()
		 FROM public.job_items ji WHERE ji.id = $1 RETURNING id`, withJob).Scan(&jobID); err != nil {
		t.Fatalf("stand-in for the first run's job: %v", err)
	}
	if _, err := holder.Exec(bgctx(), `UPDATE public.job_items SET status='cancelled' WHERE id=$1`, withJob); err != nil {
		t.Fatalf("write the marker: %v", err)
	}
	if err := holder.Commit(bgctx()); err != nil {
		t.Fatalf("commit: %v", err)
	}
	r := awaitAsyncAny(t, ch)
	if r.status != 200 || r.str("job_id") != jobID || r.str("state") != "queued" {
		t.Fatalf("a job that appeared while the run waited: HTTP %d body=%s, want the replay 200 with job %s", r.status, r.raw, jobID)
	}
	if n := e.jobsForItem(t, withJob); n != 1 {
		t.Fatalf("%d jobs for the item, want 1", n)
	}

	// control: the marker alone, no job.
	holder = e.holdCampaignStartLock(t, user)
	ch = e.doAsync("POST", "/v1/run", runBody(withoutJob, user))
	e.waitBlocked(t, "campaign_start", 1)
	if _, err := holder.Exec(bgctx(), `UPDATE public.job_items SET status='cancelled' WHERE id=$1`, withoutJob); err != nil {
		t.Fatalf("write the marker: %v", err)
	}
	if err := holder.Commit(bgctx()); err != nil {
		t.Fatalf("commit: %v", err)
	}
	c := awaitAsyncAny(t, ch)
	if c.status != 409 || c.errorCode() != codeJobItemCancelled {
		t.Fatalf("control: the marker with no job: HTTP %d code=%q, want 409 job_item_cancelled; body=%s", c.status, c.errorCode(), c.raw)
	}
}
