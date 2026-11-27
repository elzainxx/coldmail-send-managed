package dispatch

// pause_test.go — POST /v1/pause and POST /v1/resume against the REAL dispatcher, outcome handler and platform
// handler, on one real Postgres clone (CLAUDE.md Rule 3). The API's own shape (validation, tenant scoping,
// idempotency, the event rows, the report field) is proven in internal/platformapi/pause_test.go. What can ONLY be
// proven here is what a pause does to work that is moving:
//
//   - the production Tick and TryDispatch claim NOTHING of a paused campaign, however many ticks run, while a
//     control campaign of another tenant in the same ticks IS claimed and sent (so the silence is the pause);
//   - items already in flight finish and are reported exactly once; an in-flight attempt that FAILS goes back to
//     queued and is not retried until the resume; resume sends every item exactly once, nothing twice;
//   - NO CLAIM CAN COMMIT AFTER A PAUSE HAS RETURNED, in either order of the race. Both orders are FORCED — one
//     side is held open on its own connection and the other is observed BLOCKED in pg_stat_activity before the
//     holder is released — never raced and hoped for (CLAUDE.md Rule 10). The first (a claim whose statement started
//     before the pause committed) is the case the statement-level anti-join cannot see and the shared-lock re-check
//     exists for; its control is the same claim, in the same lock state, with no pause pending: it commits at once;
//   - a pause outlives a Control restart (a second dispatcher on a fresh pool sees it);
//   - pool exhaustion does not fail a paused campaign's items.

import (
	"context"
	"testing"
	"time"

	"github.com/coldmail-send-managed/control/internal/workerproto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// --- platform client helpers ------------------------------------------------------------------------------------

// pause POSTs /v1/pause and requires a 200.
func (c *platformClient) pause(t *testing.T, campaignID, userID string) platformResp {
	t.Helper()
	r := c.do(t, "POST", "/v1/pause", map[string]any{"campaign_id": campaignID, "user_id": userID})
	if r.status != 200 {
		t.Fatalf("POST /v1/pause: status=%d, want 200; body=%s", r.status, r.raw)
	}
	return r
}

// resume POSTs /v1/resume and requires a 200.
func (c *platformClient) resume(t *testing.T, campaignID, userID string) platformResp {
	t.Helper()
	r := c.do(t, "POST", "/v1/resume", map[string]any{"campaign_id": campaignID, "user_id": userID})
	if r.status != 200 {
		t.Fatalf("POST /v1/resume: status=%d, want 200; body=%s", r.status, r.raw)
	}
	return r
}

// pauseAsync fires POST /v1/pause on its own goroutine and returns the channel its result arrives on.
func (c *platformClient) pauseAsync(campaignID, userID string) <-chan cancelOutcome {
	ch := make(chan cancelOutcome, 1)
	go func() {
		r, err := c.doErr("POST", "/v1/pause", map[string]any{"campaign_id": campaignID, "user_id": userID})
		ch <- cancelOutcome{resp: r, err: err}
	}()
	return ch
}

// awaitControl waits (bounded) for an async pause/resume to return and requires a 200.
func awaitControl(t *testing.T, ch <-chan cancelOutcome) platformResp {
	t.Helper()
	select {
	case out := <-ch:
		if out.err != nil {
			t.Fatalf("pause call failed: %v", out.err)
		}
		if out.resp.status != 200 {
			t.Fatalf("pause: status=%d, want 200; body=%s", out.resp.status, out.resp.raw)
		}
		return out.resp
	case <-time.After(30 * time.Second):
		t.Fatal("the pause did not return within 30s after the blocking lock was released — the lock was never released or a statement is wedged")
	}
	return platformResp{}
}

func (r platformResp) flag(key string) bool {
	b, _ := r.body[key].(bool)
	return b
}

// claimResult carries a claim's result back from the goroutine that ran it.
type claimResult struct {
	jobs []claimedJob
	err  error
}

// claimAsync runs the PRODUCTION per-user claim (claimForUser, the statement + the pause re-check + the commit) on
// its own goroutine.
func (e *dispatchEnv) claimAsync(userID string, grant int) <-chan claimResult {
	ch := make(chan claimResult, 1)
	go func() {
		jobs, err := e.d.claimForUser(context.Background(), userID, grant, 120)
		ch <- claimResult{jobs: jobs, err: err}
	}()
	return ch
}

func awaitClaim(t *testing.T, ch <-chan claimResult) []claimedJob {
	t.Helper()
	select {
	case out := <-ch:
		if out.err != nil {
			t.Fatalf("claim failed: %v", out.err)
		}
		return out.jobs
	case <-time.After(30 * time.Second):
		t.Fatal("the claim did not return within 30s — it is wedged on a lock nothing will release")
	}
	return nil
}

// holdSharedCampaignLock opens a transaction on its OWN connection that holds the campaign's SHARED pause lock —
// exactly what a claim transaction holds between its re-check and its commit. Released by Rollback.
func (e *dispatchEnv) holdSharedCampaignLock(t *testing.T, campaignID, userID string) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	conn := connect(t, e.moduleDSN)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin lock holder: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	if _, err := tx.Exec(ctx, campaignPauseLockSharedSQL, campaignID, userID); err != nil {
		t.Fatalf("hold the shared campaign lock: %v", err)
	}
	return tx
}

// tickAndSettle runs `ticks` real dispatch ticks, reporting every pushed job accepted (and freeing the workers)
// after each, as a worker completing its send would. Returns how many jobs the ticks pushed in total.
func (e *dispatchEnv) tickAndSettle(t *testing.T, ticks int) int {
	t.Helper()
	pushed := 0
	for i := 0; i < ticks; i++ {
		_, p, err := e.d.Tick(context.Background())
		if err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
		pushed += p
		e.settleAllSending(t)
	}
	return pushed
}

func (e *dispatchEnv) pushCountOf(jobID string) int {
	n := 0
	for _, id := range e.pushedJobIDs() {
		if id == jobID {
			n++
		}
	}
	return n
}

// requireUntouchedQueued asserts a job was never claimed: queued, no lease, no worker, no attempt, and exactly the
// genesis event.
func (e *dispatchEnv) requireUntouchedQueued(t *testing.T, what, jobID string) {
	t.Helper()
	state, hasPMID, leaseNull, _, attempt := e.jobState(t, jobID)
	chain := e.eventStates(t, jobID)
	if state != "queued" || hasPMID || !leaseNull || attempt != 0 || len(chain) != 1 || chain[0] != "->queued" {
		t.Fatalf("%s: job %s = state %s pmid=%v leaseNull=%v attempt=%d events=%v, want an untouched queued item with only its genesis event",
			what, jobID, state, hasPMID, leaseNull, attempt, chain)
	}
}

// requireSentOnce asserts the full life of an item that was sent exactly once, with no requeue.
func (e *dispatchEnv) requireSentOnce(t *testing.T, what, jobID string) {
	t.Helper()
	want := []string{"->queued", "queued>assigned", "assigned>sending", "sending>sent"}
	got := e.eventStates(t, jobID)
	if len(got) != len(want) {
		t.Fatalf("%s: job %s events = %v, want %v", what, jobID, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: job %s events = %v, want %v", what, jobID, got, want)
		}
	}
	if n := e.pushCountOf(jobID); n != 1 {
		t.Fatalf("%s: job %s was pushed to a worker %d times, want exactly 1", what, jobID, n)
	}
	if n := e.sendLogCount(t, jobID); n != 1 {
		t.Fatalf("%s: job %s has %d send_logs rows, want exactly 1", what, jobID, n)
	}
}

// --- the tests --------------------------------------------------------------------------------------------------

// TestPause_TheDispatcherClaimsNothingOfAPausedCampaign_ResumeSendsEveryItemExactlyOnce — the headline. Tenant A's
// campaign of 4 is paused; tenant B's campaign of 2 (the CONTROL) is not. Over several real ticks and a real
// TryDispatch the dispatcher pushes B's two items and not one of A's: A's items are untouched (queued, no lease,
// no attempt, only the genesis event), and the report says paused:true with the 4 still pending. After the resume
// every one of A's 4 items is pushed exactly once and ends sent with exactly one send_logs row and the full
// four-event life — nothing is lost and nothing goes out twice — and B's items were not sent a second time either.
func TestPause_TheDispatcherClaimsNothingOfAPausedCampaign_ResumeSendsEveryItemExactlyOnce(t *testing.T) {
	e := newDispatchEnv(t, "pauseclaim")
	ctx := context.Background()
	pool := e.seedPool(t)
	e.seedAccount(t, pool, "sec")
	e.addWorker(t) // three idle workers: one tick can push a tenant's whole lane grant (3), so no no_worker_available requeue muddies a chain
	e.addWorker(t)

	userA := e.seedUser(t, "pause-a@tenant.example")
	userB := e.seedUser(t, "pause-b@tenant.example")
	campA, jobsA := e.seedCampaignJobs(t, userA, 4)
	_, jobsB := e.seedCampaignJobs(t, userB, 2) // the control: never paused
	pc := e.newPlatformClient(t)

	res := pc.pause(t, campA, userA)
	if !res.flag("paused") || !res.flag("changed") || res.num("queued") != 4 || res.num("in_flight") != 0 {
		t.Fatalf("pause of a fully-queued campaign of 4: %s, want paused changed queued=4 in_flight=0", res.raw)
	}

	pushedWhilePaused := e.tickAndSettle(t, 5)
	if id, err := e.d.TryDispatch(ctx); err != nil || id != "" { // the Phase-3 claim path is a second way to claim; it must honour the pause too
		t.Fatalf("TryDispatch with only paused work queued = (%q, %v), want nothing pushed", id, err)
	}
	pushed := e.pushedJobIDs()
	for _, j := range jobsA {
		if contains(pushed, j) {
			t.Fatalf("job %s of the PAUSED campaign was pushed to a worker", j)
		}
		e.requireUntouchedQueued(t, "paused campaign", j)
	}
	// The control must have moved, or the silence above proves nothing.
	if pushedWhilePaused != 2 || len(pushed) != 2 {
		t.Fatalf("the control campaign pushed %d (recorded %v), want its 2 items — the dispatcher did not run, so 'nothing of A was claimed' proves nothing", pushedWhilePaused, pushed)
	}
	for _, j := range jobsB {
		if !contains(pushed, j) {
			t.Fatalf("control job %s was not pushed (pushed=%v)", j, pushed)
		}
	}

	rep := pc.campaignReport(t, campA, userA)
	if !rep.flag("paused") || rep.flag("dispatch_paused") {
		t.Fatalf("report paused=%v dispatch_paused=%v, want true/false: %s", rep.body["paused"], rep.body["dispatch_paused"], rep.raw)
	}
	if tot := rep.totals(t); tot["pending"] != 4.0 || tot["sent"] != 0.0 || tot["in_flight"] != 0.0 {
		t.Fatalf("a paused campaign's items must read pending, untouched: %v", tot)
	}

	// RESUME. TryDispatch first (the other claim path claims one), then the ticks (the rest).
	back := pc.resume(t, campA, userA)
	if back.flag("paused") || !back.flag("changed") {
		t.Fatalf("resume: %s, want paused:false changed:true", back.raw)
	}
	first, err := e.d.TryDispatch(ctx)
	if err != nil || !contains(jobsA, first) {
		t.Fatalf("TryDispatch after the resume = (%q, %v), want one of the campaign's items", first, err)
	}
	e.settleAllSending(t)
	e.tickAndSettle(t, 4)

	for _, j := range jobsA {
		if c := e.jobColsOf(t, j); c.State != "sent" || !c.HasPMID {
			t.Fatalf("after the resume job %s = %+v, want sent with a provider_message_id", j, c)
		}
		e.requireSentOnce(t, "resumed campaign", j)
	}
	for _, j := range jobsB {
		e.requireSentOnce(t, "control campaign", j) // never re-sent by the resume
	}
	rep = pc.campaignReport(t, campA, userA)
	if rep.flag("paused") || rep.totals(t)["sent"] != 4.0 || rep.body["progress"].(map[string]any)["is_complete"] != true {
		t.Fatalf("report after the resume and the sends = %s, want paused:false sent=4 complete", rep.raw)
	}
}

// TestPause_InFlightItemsFinishOnce_AFailedOneIsNotRetriedWhilePaused — five items; three are genuinely in flight
// (claimed and pushed through the real path) when the pause lands. One is then reported sent — twice, the second a
// REPLAY — and counts once (one send_logs row, one `sending>sent` event); one FAILS (451) and goes back to queued
// as it always does, and, although it is due, is NOT claimed while the campaign is paused; the third stays in
// flight through the pause window. The two never-claimed items stay untouched. After the resume the failed item
// is retried and all five end sent, each with exactly one sent event.
func TestPause_InFlightItemsFinishOnce_AFailedOneIsNotRetriedWhilePaused(t *testing.T) {
	e := newDispatchEnv(t, "pauseinflight")
	ctx := context.Background()
	pool := e.seedPool(t)
	e.seedAccount(t, pool, "sec")
	e.setConfigStr(t, "autoquarantine_mode", "off") // a failed attempt must not move the account in this test
	e.setConfigStr(t, "autopause_mode", "off")
	e.addWorker(t)
	e.addWorker(t)
	user := e.seedUser(t, "pause-inflight@tenant.example")
	camp, jobs := e.seedCampaignJobs(t, user, 5)
	pc := e.newPlatformClient(t)

	for _, j := range jobs[:3] {
		e.dispatchToSending(t, j)
	}
	res := pc.pause(t, camp, user)
	if res.num("queued") != 2 || res.num("in_flight") != 3 || !res.flag("changed") {
		t.Fatalf("pause with 3 in flight and 2 queued: %s, want queued=2 in_flight=3 changed", res.raw)
	}

	// jobs[0] finishes: reported twice, counted once.
	tok0 := e.jobAttemptToken(t, jobs[0])
	rep0 := workerproto.Report{JobID: jobs[0], AttemptToken: tok0, Outcome: workerproto.OutcomeAccepted, ProviderMessageID: "PMID-PAUSE-0", SMTPResponse: "250 ok"}
	if !e.oh.Handle(e.jobWorker(t, jobs[0]), rep0) {
		t.Fatal("the accepted report of the in-flight item was not resolved while the campaign was paused")
	}
	e.oh.Handle(e.jobWorker(t, jobs[0]), rep0) // the replay: a no-op
	if c := e.jobColsOf(t, jobs[0]); c.State != "sent" {
		t.Fatalf("in-flight item after its report: %+v, want sent", c)
	}
	if n := e.sendLogCount(t, jobs[0]); n != 1 {
		t.Fatalf("a replayed report left %d send_logs rows for the item, want exactly 1 (reported once)", n)
	}

	// jobs[1] fails: back to queued, due now, and STILL not claimed while paused.
	tok1 := e.jobAttemptToken(t, jobs[1])
	if !e.oh.Handle(e.jobWorker(t, jobs[1]), workerproto.Report{JobID: jobs[1], AttemptToken: tok1, Outcome: workerproto.OutcomeError, SMTPResponse: "451 4.7.1 try again later"}) {
		t.Fatal("the failure report of the in-flight item was not resolved")
	}
	if c := e.jobColsOf(t, jobs[1]); c.State != "queued" || c.FailedAttemptCount != 1 {
		t.Fatalf("failed in-flight item = %+v, want queued with one failed attempt", c)
	}
	if _, err := e.admin.Exec(ctx, `UPDATE send_managed.jobs SET next_attempt_at=NOW() WHERE id=$1`, jobs[1]); err != nil {
		t.Fatalf("make the retry due: %v", err)
	}
	e.px.freeAllWorkers()

	before := len(e.pushedJobIDs())
	for i := 0; i < 4; i++ {
		if _, _, err := e.d.Tick(ctx); err != nil {
			t.Fatalf("tick: %v", err)
		}
	}
	if after := len(e.pushedJobIDs()); after != before {
		t.Fatalf("pushes grew %d -> %d while the campaign was paused: %v — something was claimed", before, after, e.pushedJobIDs())
	}
	if c := e.jobColsOf(t, jobs[1]); c.State != "queued" {
		t.Fatalf("the failed item = %+v after ticks under a pause, want still queued (due, but held)", c)
	}
	for _, j := range jobs[3:] {
		e.requireUntouchedQueued(t, "never-claimed item of a paused campaign", j)
	}
	if c := e.jobColsOf(t, jobs[2]); c.State != "sending" {
		t.Fatalf("the third in-flight item = %+v, want still sending (a pause does not touch it)", c)
	}

	// The third finishes while paused; then the resume lets the rest go.
	tok2 := e.jobAttemptToken(t, jobs[2])
	if !e.oh.Handle(e.jobWorker(t, jobs[2]), workerproto.Report{JobID: jobs[2], AttemptToken: tok2, Outcome: workerproto.OutcomeAccepted, ProviderMessageID: "PMID-PAUSE-2", SMTPResponse: "250 ok"}) {
		t.Fatal("the third in-flight item's report was not resolved")
	}
	e.px.freeAllWorkers()
	pc.resume(t, camp, user)
	e.tickAndSettle(t, 4)

	for i, j := range jobs {
		if c := e.jobColsOf(t, j); c.State != "sent" {
			t.Fatalf("job %d (%s) = %+v after the resume, want sent", i, j, c)
		}
		// Delivered exactly once: one `sent` event and one send_logs row recording a 2xx. (A FAILED attempt writes a
		// send_logs row of its own, so the retried item has two rows in all — one failure, one delivery.)
		var sent, delivered int
		if err := e.admin.QueryRow(ctx, `SELECT count(*) FROM send_managed.job_events WHERE job_id=$1 AND to_state='sent'`, j).Scan(&sent); err != nil {
			t.Fatalf("count sent events: %v", err)
		}
		if err := e.admin.QueryRow(ctx, `SELECT count(*) FROM send_managed.send_logs WHERE job_id=$1 AND smtp_response LIKE '2%'`, j).Scan(&delivered); err != nil {
			t.Fatalf("count delivered logs: %v", err)
		}
		if sent != 1 || delivered != 1 {
			t.Fatalf("job %d (%s): %d sent events and %d delivery logs, want exactly one each (every item sent once overall)", i, j, sent, delivered)
		}
	}
	if n := e.pushCountOf(jobs[1]); n != 2 {
		t.Fatalf("the failed item was pushed %d times overall, want 2 (its failed attempt, then its retry after the resume)", n)
	}
}

// TestPause_ClaimRacingAPause_RollsBackAndNeverCommitsAfterThePauseReturned — THE forced interleave for the case the
// statement-level anti-join cannot see. A real claim statement that started BEFORE the pause committed holds an
// older snapshot, so it claims the rows; the pause, meanwhile, is waiting for the exclusive lock. The claim's
// re-check then waits behind the pause for the shared lock, and when the pause commits it SEES it and rolls the
// whole claim back. Both sides are the production code: the production pause handler over HTTP and the production
// claimForUser. The test only holds a lock (as a claim in progress would) and watches pg_stat_activity.
//
// The order of events is forced: a shared lock is held; the pause is fired and OBSERVED BLOCKED on it; the claim is
// then fired — its statement runs now, with a snapshot that predates the pause's commit, and locks the rows — and is
// OBSERVED BLOCKED on its re-check, queued behind the pending pause. The holder is released. The pause commits, the
// claim's re-check runs with a fresh snapshot and sees it: the claim returns NO jobs and the three items are exactly
// as they were (queued, no lease, only the genesis event), while the pause reports the three as still queued. A
// later plain claim also returns nothing, and after the resume the same items ARE claimed — the rollback lost nothing.
//
// PAIRED CONTROL (Rule 10, in the same lock state): with the shared lock held and NO pause pending, a claim does
// not block at all and commits its jobs — shared locks are compatible — so the block above is the pending pause,
// not the lock holder.
func TestPause_ClaimRacingAPause_RollsBackAndNeverCommitsAfterThePauseReturned(t *testing.T) {
	e := newDispatchEnv(t, "pauseraceclaim")
	ctx := context.Background()
	pool := e.seedPool(t)
	e.seedAccount(t, pool, "sec")
	pc := e.newPlatformClient(t)

	// CONTROL: no pause pending -> the held shared lock is no obstacle.
	ctrlUser := e.seedUser(t, "pause-race-ctrl@tenant.example")
	ctrlCamp, ctrlJobs := e.seedCampaignJobs(t, ctrlUser, 2)
	ctrlHold := e.holdSharedCampaignLock(t, ctrlCamp, ctrlUser)
	select {
	case out := <-e.claimAsync(ctrlUser, 3):
		if out.err != nil || len(out.jobs) != 2 {
			t.Fatalf("control claim under a held SHARED lock with no pause pending = (%d jobs, %v), want its 2 jobs — shared locks must not block a claim", len(out.jobs), out.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("control claim blocked behind a held SHARED lock with no pause pending — the re-check must only wait on an EXCLUSIVE holder")
	}
	_ = ctrlHold.Rollback(ctx)
	for _, j := range ctrlJobs {
		if c := e.jobColsOf(t, j); c.State != "assigned" {
			t.Fatalf("control job %s = %+v, want assigned (the claim committed)", j, c)
		}
	}

	// THE RACE.
	user := e.seedUser(t, "pause-race@tenant.example")
	camp, jobs := e.seedCampaignJobs(t, user, 3)
	hold := e.holdSharedCampaignLock(t, camp, user)

	pauseCh := pc.pauseAsync(camp, user)
	e.waitForBlockedBackend(t, "pg_advisory_xact_lock(send_managed.fn_campaign_pause_lock_key") // PROOF: the pause waits for the exclusive lock
	claimCh := e.claimAsync(user, 3)
	e.waitForBlockedBackend(t, "pg_advisory_xact_lock_shared") // PROOF: the claim has claimed, and waits behind the pending pause
	select {
	case out := <-pauseCh:
		t.Fatalf("the pause returned (%+v) while the lock holder was open — it did not wait, so the interleave was not what we think", out)
	case out := <-claimCh:
		t.Fatalf("the claim returned (%d jobs, %v) while the pause was pending — it did not wait behind it", len(out.jobs), out.err)
	default:
	}

	if err := hold.Rollback(ctx); err != nil {
		t.Fatalf("release the lock holder: %v", err)
	}
	res := awaitControl(t, pauseCh)
	claimed := awaitClaim(t, claimCh)

	if len(claimed) != 0 {
		t.Fatalf("the claim returned %d job(s) AFTER the pause committed — a claim slipped past a pause", len(claimed))
	}
	if !res.flag("paused") || !res.flag("changed") || res.num("queued") != 3 || res.num("in_flight") != 0 {
		t.Fatalf("pause = %s, want paused changed queued=3 in_flight=0 (the racing claim must not have been counted: it never committed)", res.raw)
	}
	for _, j := range jobs {
		e.requireUntouchedQueued(t, "the claim that lost the race", j)
	}
	if len(e.pushedJobIDs()) != 0 {
		t.Fatalf("something was pushed: %v", e.pushedJobIDs())
	}
	// A plain claim afterwards sees the pause in its own statement.
	if again := awaitClaim(t, e.claimAsync(user, 3)); len(again) != 0 {
		t.Fatalf("a claim after the pause returned %d job(s)", len(again))
	}
	// And the rolled-back claim lost nothing: after the resume the same three are claimable.
	pc.resume(t, camp, user)
	if after := awaitClaim(t, e.claimAsync(user, 3)); len(after) != 3 {
		t.Fatalf("after the resume a claim returned %d job(s), want the campaign's 3", len(after))
	}
}

// TestPause_APauseWaitsForAClaimInProgress_ThatClaimIsInFlightWhenThePauseReturns — the OTHER order, forced. A claim
// transaction (the production claim statement and the production re-check, held open on its own connection just
// before its commit) holds the campaign's shared lock; the production pause handler is fired and OBSERVED BLOCKED
// on the exclusive lock behind it. When the claim commits the pause proceeds, and its answer counts the claimed
// items as IN FLIGHT: a claim that committed before the pause returned is an item that was already in flight when
// the pause landed, and it finishes as any in-flight item does. The item the claim did not take stays queued and
// is not claimed by the next tick.
func TestPause_APauseWaitsForAClaimInProgress_ThatClaimIsInFlightWhenThePauseReturns(t *testing.T) {
	e := newDispatchEnv(t, "pausewaitsclaim")
	ctx := context.Background()
	pool := e.seedPool(t)
	e.seedAccount(t, pool, "sec")
	user := e.seedUser(t, "pause-waits@tenant.example")
	camp, jobs := e.seedCampaignJobs(t, user, 3)
	pc := e.newPlatformClient(t)

	// The claim, frozen mid-flight: statement run, re-check done (no pause yet), NOT committed.
	claimConn := connect(t, e.moduleDSN)
	claimTx, err := claimConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin claim tx: %v", err)
	}
	defer claimTx.Rollback(ctx)
	if _, err := claimTx.Exec(ctx, "SELECT set_config('send_managed.actor','dispatcher',true)"); err != nil {
		t.Fatalf("set actor: %v", err)
	}
	rows, err := claimTx.Query(ctx, claimForUserQuery, user, 2, 120)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	var won []claimedJob
	for rows.Next() {
		var j claimedJob
		if err := rows.Scan(&j.id, &j.userID, &j.campaignID, &j.recipient, &j.subject, &j.body, &j.text, &j.replyTo, &j.unsubscribeURL); err != nil {
			t.Fatalf("scan claimed: %v", err)
		}
		won = append(won, j)
	}
	rows.Close()
	if len(won) != 2 {
		t.Fatalf("the held claim won %d rows, want 2", len(won))
	}
	if paused, err := claimedCampaignPausedNow(ctx, claimTx, won); err != nil || paused {
		t.Fatalf("re-check with no pause = (%v, %v), want (false, nil)", paused, err)
	}

	pauseCh := pc.pauseAsync(camp, user)
	e.waitForBlockedBackend(t, "pg_advisory_xact_lock(send_managed.fn_campaign_pause_lock_key") // PROOF: the pause waits for the claim
	select {
	case out := <-pauseCh:
		t.Fatalf("the pause returned (%+v) while a claim held the shared lock — a claim in progress could then commit after it", out)
	default:
	}
	if err := claimTx.Commit(ctx); err != nil {
		t.Fatalf("commit claim: %v", err)
	}
	res := awaitControl(t, pauseCh)
	if !res.flag("paused") || !res.flag("changed") || res.num("in_flight") != 2 || res.num("queued") != 1 {
		t.Fatalf("pause after the claim committed = %s, want paused changed in_flight=2 queued=1 (the claim finished before the pause returned)", res.raw)
	}
	claimedIDs := map[string]bool{won[0].id: true, won[1].id: true}
	for _, j := range jobs {
		c := e.jobColsOf(t, j)
		if claimedIDs[j] {
			if c.State != "assigned" {
				t.Fatalf("a job the committed claim won = %+v, want assigned (in flight)", c)
			}
			continue
		}
		e.requireUntouchedQueued(t, "the item the claim did not take", j)
	}
	// The next real tick claims nothing more of the paused campaign.
	if _, _, err := e.d.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	for _, j := range jobs {
		if !claimedIDs[j] {
			e.requireUntouchedQueued(t, "after a tick", j)
		}
	}
}

// TestPause_ExhaustionLeavesAPausedCampaignsItemsQueued — pool exhaustion moves a queued item to the terminal
// `failed`; a pause keeps items exactly where they are, so it must not fire on a paused campaign's items. A tenant
// has two campaigns (seeded directly: the one-active-campaign rule is a /v1/run check) in a pool whose only account
// is quarantined: with one paused, failExhaustedJobs fails the other's items and leaves the paused one queued.
// CONTROL: after the resume the same call fails them, so the predicate is the pause and not a dead function.
func TestPause_ExhaustionLeavesAPausedCampaignsItemsQueued(t *testing.T) {
	e := newDispatchEnv(t, "pauseexhaust")
	ctx := context.Background()
	pool := e.seedPool(t)
	acct := e.seedAccount(t, pool, "sec")
	e.setAccountFlags(t, acct, true, false) // quarantined: a non-empty chain with no usable account
	user := e.seedUser(t, "pause-exhaust@tenant.example")
	campP, jobsP := e.seedCampaignJobs(t, user, 2)
	_, jobsN := e.seedCampaignJobs(t, user, 2)
	pc := e.newPlatformClient(t)
	pc.pause(t, campP, user)

	if err := e.d.failExhaustedJobs(ctx, user); err != nil {
		t.Fatalf("failExhaustedJobs: %v", err)
	}
	for _, j := range jobsN {
		if s := e.jobStateStr(t, j); s != "failed" {
			t.Fatalf("the un-paused campaign's job %s = %s, want failed (the control: exhaustion fires)", j, s)
		}
	}
	for _, j := range jobsP {
		e.requireUntouchedQueued(t, "paused campaign under pool exhaustion", j)
	}

	pc.resume(t, campP, user)
	if err := e.d.failExhaustedJobs(ctx, user); err != nil {
		t.Fatalf("failExhaustedJobs after the resume: %v", err)
	}
	for _, j := range jobsP {
		if s := e.jobStateStr(t, j); s != "failed" {
			t.Fatalf("after the resume job %s = %s, want failed (exhaustion applies to a resumed campaign again)", j, s)
		}
	}
}

// TestPause_ActiveUserSnapshotLeavesAPausedUserOut — the tick's list of users with claimable work excludes a user
// whose only queued items are paused (so a paused campaign costs the tick no claim/evaluate churn), and includes
// them again after the resume. CONTROL: the other tenant is in the list throughout.
func TestPause_ActiveUserSnapshotLeavesAPausedUserOut(t *testing.T) {
	e := newDispatchEnv(t, "pausesnapshot")
	ctx := context.Background()
	userA := e.seedUser(t, "pause-snap-a@tenant.example")
	userB := e.seedUser(t, "pause-snap-b@tenant.example")
	campA, _ := e.seedCampaignJobs(t, userA, 2)
	e.seedCampaignJobs(t, userB, 2)
	pc := e.newPlatformClient(t)

	asSet := func() map[string]bool {
		users, err := e.d.snapshotActiveUsers(ctx)
		if err != nil {
			t.Fatalf("snapshotActiveUsers: %v", err)
		}
		m := map[string]bool{}
		for _, u := range users {
			m[u] = true
		}
		return m
	}
	if got := asSet(); !got[userA] || !got[userB] {
		t.Fatalf("before the pause the active users = %v, want both tenants", got)
	}
	pc.pause(t, campA, userA)
	if got := asSet(); got[userA] || !got[userB] {
		t.Fatalf("while A is paused the active users = %v, want only B", got)
	}
	pc.resume(t, campA, userA)
	if got := asSet(); !got[userA] || !got[userB] {
		t.Fatalf("after the resume the active users = %v, want both tenants again", got)
	}
}

// TestPause_ASecondDispatcherOnAFreshPoolStillSeesThePause — nothing about a pause lives in memory: a Control that
// restarted is a new Dispatcher on a new connection pool, and it claims nothing of a campaign that was paused before
// it existed. (The stack-level proof — the real Control container stopped and started — is
// tests/harness/phase14_pause.sh.) CONTROL: after the resume the same new dispatcher pushes the items.
func TestPause_ASecondDispatcherOnAFreshPoolStillSeesThePause(t *testing.T) {
	e := newDispatchEnv(t, "pauserestart")
	ctx := context.Background()
	pool := e.seedPool(t)
	e.seedAccount(t, pool, "sec")
	user := e.seedUser(t, "pause-restart@tenant.example")
	camp, jobs := e.seedCampaignJobs(t, user, 2)
	pc := e.newPlatformClient(t)
	pc.pause(t, camp, user)

	pool2, err := pgxpool.New(ctx, e.moduleDSN)
	if err != nil {
		t.Fatalf("second pool: %v", err)
	}
	defer pool2.Close()
	d2 := NewDispatcher(pool2, e.dec, e.px)
	for i := 0; i < 3; i++ {
		if _, pushed, err := d2.Tick(ctx); err != nil || pushed != 0 {
			t.Fatalf("a fresh dispatcher's tick = (pushed %d, %v) on a paused campaign, want nothing", pushed, err)
		}
	}
	for _, j := range jobs {
		e.requireUntouchedQueued(t, "after a restart", j)
	}

	pc.resume(t, camp, user)
	if _, pushed, err := d2.Tick(ctx); err != nil || pushed == 0 {
		t.Fatalf("the fresh dispatcher's tick after the resume = (pushed %d, %v), want the campaign's items pushed", pushed, err)
	}
}
