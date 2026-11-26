package platformapi

// pause_test.go — POST /v1/pause and POST /v1/resume, the API half. Real Postgres, real HTTP against the
// production Server (CLAUDE.md Rule 3). What a pause does to WORK THAT IS MOVING — that the real dispatcher
// claims nothing of a paused campaign, that an in-flight item finishes once, that no claim can commit after a
// pause has returned — needs the real dispatcher and lives in internal/dispatch/pause_test.go; what a pause does to
// a RUNNING STACK (the sink's count, a restart of the Control while paused) is tests/harness/phase14_pause.sh.
//
// Every test pairs the property with its control: an idempotency assertion with a first call that DID change
// something, a tenant-scoping assertion with the owner succeeding in the same database, a "nothing to pause"
// assertion with a campaign that IS pausable beside it — so a route that does nothing, or does everything,
// cannot pass.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// --- unit: no database -----------------------------------------------------------------------------------------

// TestCampaignStateOf_Table — the summary state is a pure function of facts the module already holds; the whole
// table is asserted here without a database, including the precedence the doc states: the stored flag wins.
func TestCampaignStateOf_Table(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    campaignFacts
		want string
	}{
		{"no items at all", campaignFacts{}, campaignStateEmpty},
		{"live work, not paused", campaignFacts{Total: 5, Queued: 4, InFlight: 1, Live: 5}, campaignStateRunning},
		{"live work, paused", campaignFacts{Total: 5, Queued: 4, InFlight: 1, Live: 5, Paused: true}, campaignStatePaused},
		{"every item final, none cancelled", campaignFacts{Total: 3, Terminal: 3}, campaignStateComplete},
		{"a cancel settled it: cancelled items, nothing live", campaignFacts{Total: 5, Terminal: 5, Flagged: 5}, campaignStateCancelled},
		{"a cancel flagged an in-flight item that is still finishing", campaignFacts{Total: 3, InFlight: 1, Terminal: 2, Flagged: 3}, campaignStateCancelled},
		{"cancelled, then NEW unflagged work was submitted under the same id", campaignFacts{Total: 4, Queued: 1, Terminal: 3, Live: 1, Flagged: 3}, campaignStateRunning},
		{"the stored flag wins over a settled campaign (a resume clears it)", campaignFacts{Total: 2, Terminal: 2, Paused: true}, campaignStatePaused},
	} {
		if got := campaignStateOf(tc.f); got != tc.want {
			t.Errorf("%s: campaignStateOf(%+v) = %q, want %q", tc.name, tc.f, got, tc.want)
		}
	}
	// The closed set is exactly five words, and the table above reaches every one of them.
	seen := map[string]bool{}
	for _, f := range []campaignFacts{{}, {Total: 1, Live: 1}, {Total: 1, Live: 1, Paused: true}, {Total: 1, Terminal: 1}, {Total: 1, Terminal: 1, Flagged: 1}} {
		seen[campaignStateOf(f)] = true
	}
	want := []string{campaignStateEmpty, campaignStateRunning, campaignStatePaused, campaignStateComplete, campaignStateCancelled}
	for _, w := range want {
		if !seen[w] {
			t.Errorf("state %q is declared but no facts produce it", w)
		}
	}
	if len(seen) != len(want) {
		t.Errorf("campaignStateOf produced %d distinct states, want exactly %d: %v", len(seen), len(want), seen)
	}
}

// --- helpers ---------------------------------------------------------------------------------------------------

// pauseBody is the request body of pause, resume and cancel alike.
func pauseBody(campaignID, userID string) map[string]any { return cancelBody(campaignID, userID) }

// campaignEventRow is one send_managed.campaign_events row as the tests read it.
type campaignEventRow struct {
	Action    string
	Actor     string
	RequestID string // "" when NULL
}

// campaignEvents returns every campaign_events row of a campaign in seq order (the ground truth).
func (e *testEnv) campaignEvents(t *testing.T, campaignID string) []campaignEventRow {
	t.Helper()
	rows, err := e.admin.Query(bgctx(),
		`SELECT action, actor::text, COALESCE(request_id, '') FROM send_managed.campaign_events WHERE campaign_id=$1 ORDER BY seq`, campaignID)
	if err != nil {
		t.Fatalf("campaign events: %v", err)
	}
	defer rows.Close()
	var out []campaignEventRow
	for rows.Next() {
		var r campaignEventRow
		if err := rows.Scan(&r.Action, &r.Actor, &r.RequestID); err != nil {
			t.Fatalf("scan campaign event: %v", err)
		}
		out = append(out, r)
	}
	return out
}

func eventActions(rows []campaignEventRow) string {
	var a []string
	for _, r := range rows {
		a = append(a, r.Action)
	}
	return strings.Join(a, ",")
}

// pauseRow reports whether (campaign, user) has a stored pause.
func (e *testEnv) pauseRow(t *testing.T, campaignID, userID string) bool {
	t.Helper()
	var n int
	if err := e.admin.QueryRow(bgctx(),
		`SELECT count(*) FROM send_managed.campaign_pauses WHERE campaign_id=$1 AND user_id=$2`, campaignID, userID).Scan(&n); err != nil {
		t.Fatalf("pause row: %v", err)
	}
	return n > 0
}

func (e *testEnv) totalPauseRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.admin.QueryRow(bgctx(), `SELECT count(*) FROM send_managed.campaign_pauses`).Scan(&n); err != nil {
		t.Fatalf("count pause rows: %v", err)
	}
	return n
}

func (e *testEnv) totalCampaignEvents(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.admin.QueryRow(bgctx(), `SELECT count(*) FROM send_managed.campaign_events`).Scan(&n); err != nil {
		t.Fatalf("count campaign events: %v", err)
	}
	return n
}

// requireControlBody asserts the WHOLE body of a pause/resume answer: exactly these seven keys with exactly
// these values, so an extra or missing key fails as loudly as a wrong value.
func requireControlBody(t *testing.T, r resp, campaign string, paused, changed bool, state string, queued, inFlight, terminal int) {
	t.Helper()
	want := map[string]any{
		"campaign_id": campaign, "paused": paused, "changed": changed, "state": state,
		"queued": float64(queued), "in_flight": float64(inFlight), "terminal": float64(terminal),
	}
	if !reflect.DeepEqual(r.body, want) {
		t.Fatalf("body = %s\n want   %v", r.raw, want)
	}
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// doErr is do() for a goroutine OTHER than the test's: it returns a transport failure instead of calling
// t.Fatalf, which is only legal on the test goroutine.
func (e *testEnv) doErr(method, path string, body any) (resp, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return resp{}, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.baseURL+path, rdr)
	if err != nil {
		return resp{}, err
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return resp{}, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	m := map[string]any{}
	_ = json.Unmarshal(raw, &m)
	return resp{status: res.StatusCode, body: m, raw: string(raw)}, nil
}

type asyncResp struct {
	r   resp
	err error
}

func (e *testEnv) doAsync(method, path string, body any) <-chan asyncResp {
	ch := make(chan asyncResp, 1)
	go func() {
		r, err := e.doErr(method, path, body)
		ch <- asyncResp{r: r, err: err}
	}()
	return ch
}

// waitBlocked proves CONTENTION (CLAUDE.md Rule 10): it returns only once at least `want` backends running a
// statement that contains fragment are genuinely waiting on a lock, scoped to this clone (datname) AND to that
// statement (query ILIKE) — a datname-only filter could match an unrelated backend. The probe runs on the app
// pool, which can read the query text of its own role's sessions (the handlers' connections).
func (e *testEnv) waitBlocked(t *testing.T, fragment string, want int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := e.pool.QueryRow(bgctx(),
			`SELECT count(*) FROM pg_stat_activity
			  WHERE datname = current_database() AND pid <> pg_backend_pid()
			    AND state = 'active' AND wait_event_type = 'Lock'
			    AND query ILIKE '%' || $1 || '%'`, fragment).Scan(&n); err != nil {
			t.Fatalf("pg_stat_activity probe: %v", err)
		}
		if n >= want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("fewer than %d backend(s) running a statement containing %q ever blocked on a lock within 20s — the interleave was NOT forced, so this test proves nothing", want, fragment)
}

func awaitAsync(t *testing.T, ch <-chan asyncResp) resp {
	t.Helper()
	select {
	case out := <-ch:
		if out.err != nil {
			t.Fatalf("call failed: %v", out.err)
		}
		if out.r.status != 200 {
			t.Fatalf("status=%d, want 200; body=%s", out.r.status, out.r.raw)
		}
		return out.r
	case <-time.After(30 * time.Second):
		t.Fatal("the call did not return within 30s after the blocking transaction was released")
	}
	return resp{}
}

// --- the tests -------------------------------------------------------------------------------------------------

// TestPause_PausesAndReportsThePosition — the main path. A mixed campaign: 4 queued, 1 sent, 1 failed, 1 assigned
// (in flight). The call answers paused:true, changed:true, state:"paused" and the position; the stored pause
// exists; NOTHING about any item changed (states, flags, job_events) — "pending stays pending"; exactly one
// campaign_events row was written, by the system actor, carrying the request id; the campaign report says
// paused:true while dispatch_paused stays false (the two are different things). The in-flight item then finishes
// normally while the campaign is paused and the report counts it.
func TestPause_PausesAndReportsThePosition(t *testing.T) {
	e := newTestEnv(t, "pausemain")
	user := e.seedUser(t, "pausemain@example.com")
	campaign := e.newCampaignID(t)
	for i := 0; i < 4; i++ {
		e.campaignJobRow(t, campaign, user, "queued")
	}
	e.campaignJobRow(t, campaign, user, "sent")
	e.campaignJobRow(t, campaign, user, "failed")
	inFlight, _ := e.seedCampaignJob(t, campaign, user, "assigned")

	statesBefore := e.stateCounts(t, campaign)
	eventsBefore := e.eventCountForCampaign(t, campaign)
	if e.pauseRow(t, campaign, user) {
		t.Fatal("precondition: the campaign is already paused")
	}

	r := e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)
	requireControlBody(t, r, campaign, true, true, campaignStatePaused, 4, 1, 2)

	// The ground truth: a stored pause, and not one item moved.
	if !e.pauseRow(t, campaign, user) {
		t.Fatal("the response says paused but no campaign_pauses row exists")
	}
	if got := e.stateCounts(t, campaign); !reflect.DeepEqual(got, statesBefore) {
		t.Fatalf("states moved on a pause: %v -> %v (pending must stay pending)", statesBefore, got)
	}
	if after := e.eventCountForCampaign(t, campaign); after != eventsBefore {
		t.Fatalf("a pause wrote %d job_events rows, want 0 (it changes no item's state)", after-eventsBefore)
	}
	var flagged int
	if err := e.admin.QueryRow(bgctx(), `SELECT count(*) FROM send_managed.jobs WHERE campaign_id=$1 AND cancel_requested_at IS NOT NULL`, campaign).Scan(&flagged); err != nil {
		t.Fatalf("count flagged: %v", err)
	}
	if flagged != 0 {
		t.Fatalf("a pause flagged %d item(s) for cancellation — pause is not a cancel", flagged)
	}

	// One audit row, by the system actor, with the request id of the call that made the change.
	evs := e.campaignEvents(t, campaign)
	if len(evs) != 1 || evs[0].Action != "pause" || evs[0].Actor != "system" {
		t.Fatalf("campaign_events = %+v, want exactly one pause by system", evs)
	}
	if !strings.HasPrefix(evs[0].RequestID, "req_") || len(evs[0].RequestID) != 36 {
		t.Fatalf("campaign_events.request_id = %q, want the req_<32 hex> id of the pausing call", evs[0].RequestID)
	}

	// What the platform reads back: the campaign's own flag, distinct from the operator-wide one.
	rep := e.do(t, "GET", "/v1/report?campaign_id="+campaign+"&user_id="+user, nil).requireStatus(t, 200)
	if rep.body["paused"] != true || rep.body["dispatch_paused"] != false {
		t.Fatalf("report paused=%v dispatch_paused=%v, want true/false: %s", rep.body["paused"], rep.body["dispatch_paused"], rep.raw)
	}
	tot := rep.body["totals"].(map[string]any)
	if tot["total"] != 7.0 || tot["in_flight"] != 1.0 || tot["sent"] != 1.0 || tot["failed"] != 1.0 {
		t.Fatalf("report totals changed under a pause: %v", tot)
	}
	if tot["pending"].(float64)+tot["waiting_for_capacity"].(float64) != 4 {
		t.Fatalf("the 4 queued items must still read as pending/waiting (states are untouched): %v", tot)
	}

	// An in-flight item FINISHES while the campaign is paused, and is counted once.
	e.actorExec(t, "box", `UPDATE send_managed.jobs SET state='sending' WHERE id=$1`, inFlight)
	e.actorExec(t, "box", `UPDATE send_managed.jobs SET state='sent', provider_message_id='PMID-PAUSE-API', completed_at=NOW(), lease_expires_at=NULL WHERE id=$1`, inFlight)
	rep = e.do(t, "GET", "/v1/report?campaign_id="+campaign+"&user_id="+user, nil).requireStatus(t, 200)
	tot = rep.body["totals"].(map[string]any)
	if rep.body["paused"] != true || tot["sent"] != 2.0 || tot["in_flight"] != 0.0 {
		t.Fatalf("after the in-flight item finished: paused=%v totals=%v, want paused=true sent=2 in_flight=0", rep.body["paused"], tot)
	}
	if prog := rep.body["progress"].(map[string]any); prog["is_complete"] != false {
		t.Fatalf("a paused campaign with 4 queued items must not read complete: %v", prog)
	}
}

// TestPause_IsIdempotent_AndResumeContinues — the first pause CHANGES something (so a route that never does
// anything cannot pass); a repeat pause is a no-op that answers the same position with changed:false and writes
// nothing; resume changes it back (one event) and a repeat resume is the same kind of no-op; a resume of a
// campaign that was never paused is a no-op too. The event log is exactly the changes: pause, resume.
func TestPause_IsIdempotent_AndResumeContinues(t *testing.T) {
	e := newTestEnv(t, "pauseidem")
	user := e.seedUser(t, "pauseidem@example.com")
	campaign := e.newCampaignID(t)
	for i := 0; i < 3; i++ {
		e.campaignJobRow(t, campaign, user, "queued")
	}
	e.campaignJobRow(t, campaign, user, "sent")
	e.seedCampaignJob(t, campaign, user, "sending")

	// A resume of a campaign that was never paused: 200, nothing changes, no event, no row.
	r := e.do(t, "POST", "/v1/resume", pauseBody(campaign, user)).requireStatus(t, 200)
	requireControlBody(t, r, campaign, false, false, campaignStateRunning, 3, 1, 1)
	if len(e.campaignEvents(t, campaign)) != 0 || e.pauseRow(t, campaign, user) {
		t.Fatal("a resume of a campaign that is not paused wrote an event or a row")
	}

	first := e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)
	requireControlBody(t, first, campaign, true, true, campaignStatePaused, 3, 1, 1)
	statesAfterFirst := e.stateCounts(t, campaign)

	second := e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)
	third := e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)
	requireControlBody(t, second, campaign, true, false, campaignStatePaused, 3, 1, 1)
	requireControlBody(t, third, campaign, true, false, campaignStatePaused, 3, 1, 1)
	if got := eventActions(e.campaignEvents(t, campaign)); got != "pause" {
		t.Fatalf("campaign_events after three pauses = %q, want exactly one pause (a no-op writes none)", got)
	}
	if n := e.totalPauseRows(t); n != 1 {
		t.Fatalf("%d pause rows after three pauses, want 1", n)
	}

	res := e.do(t, "POST", "/v1/resume", pauseBody(campaign, user)).requireStatus(t, 200)
	requireControlBody(t, res, campaign, false, true, campaignStateRunning, 3, 1, 1)
	if e.pauseRow(t, campaign, user) {
		t.Fatal("a pause row survived the resume")
	}
	res2 := e.do(t, "POST", "/v1/resume", pauseBody(campaign, user)).requireStatus(t, 200)
	requireControlBody(t, res2, campaign, false, false, campaignStateRunning, 3, 1, 1)
	if got := eventActions(e.campaignEvents(t, campaign)); got != "pause,resume" {
		t.Fatalf("campaign_events = %q, want exactly pause,resume (one row per CHANGE, none for a no-op)", got)
	}
	if got := e.stateCounts(t, campaign); !reflect.DeepEqual(got, statesAfterFirst) {
		t.Fatalf("states moved across pause/resume: %v -> %v", statesAfterFirst, got)
	}

	// And it can be paused again: pause/resume is a cycle, not a one-shot.
	again := e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)
	requireControlBody(t, again, campaign, true, true, campaignStatePaused, 3, 1, 1)
	if got := eventActions(e.campaignEvents(t, campaign)); got != "pause,resume,pause" {
		t.Fatalf("campaign_events = %q, want pause,resume,pause", got)
	}
}

// TestPause_NothingToPause_NeverStoresAFlagThatHoldsNothing — a campaign with no items for this tenant, one whose
// items are all final, and one a cancel has settled are a no-op 200 that stores nothing and writes nothing. Resume
// of the same is the same no-op. A pause row for any of them would hold nothing and would silently hold the NEXT
// item submitted under that id. CONTROL: a pausable campaign in the SAME database pauses, so the no-ops are the
// rule and not a dead route. A cancelled item is never un-cancelled.
func TestPause_NothingToPause_NeverStoresAFlagThatHoldsNothing(t *testing.T) {
	e := newTestEnv(t, "pausenothing")
	user := e.seedUser(t, "pausenothing@example.com")

	// (1) unknown campaign.
	ghost := e.newCampaignID(t)
	r := e.do(t, "POST", "/v1/pause", pauseBody(ghost, user)).requireStatus(t, 200)
	requireControlBody(t, r, ghost, false, false, campaignStateEmpty, 0, 0, 0)

	// (2) every item final.
	done := e.newCampaignID(t)
	e.campaignJobRow(t, done, user, "sent")
	e.campaignJobRow(t, done, user, "bounced")
	e.campaignJobRow(t, done, user, "failed")
	r = e.do(t, "POST", "/v1/pause", pauseBody(done, user)).requireStatus(t, 200)
	requireControlBody(t, r, done, false, false, campaignStateComplete, 0, 0, 3)
	r = e.do(t, "POST", "/v1/resume", pauseBody(done, user)).requireStatus(t, 200)
	requireControlBody(t, r, done, false, false, campaignStateComplete, 0, 0, 3)

	// (3) a campaign a cancel has settled: queued items cancelled, one in-flight item flagged and finishing.
	cancelled := e.newCampaignID(t)
	user2 := e.seedUser(t, "pausenothing2@example.com") // one active campaign per user is a /v1/run rule only; direct seeding is free, but keep tenants apart for clarity
	for i := 0; i < 3; i++ {
		e.campaignJobRow(t, cancelled, user2, "queued")
	}
	e.seedCampaignJob(t, cancelled, user2, "sending")
	e.do(t, "POST", "/v1/cancel", cancelBody(cancelled, user2)).requireStatus(t, 200)
	statesAfterCancel := e.stateCounts(t, cancelled)
	if statesAfterCancel["cancelled"] != 3 || statesAfterCancel["sending"] != 1 {
		t.Fatalf("precondition: states after the cancel = %v, want cancelled=3 sending=1", statesAfterCancel)
	}
	r = e.do(t, "POST", "/v1/pause", pauseBody(cancelled, user2)).requireStatus(t, 200)
	requireControlBody(t, r, cancelled, false, false, campaignStateCancelled, 0, 1, 3)
	r = e.do(t, "POST", "/v1/resume", pauseBody(cancelled, user2)).requireStatus(t, 200)
	requireControlBody(t, r, cancelled, false, false, campaignStateCancelled, 0, 1, 3)
	if got := e.stateCounts(t, cancelled); !reflect.DeepEqual(got, statesAfterCancel) {
		t.Fatalf("pause/resume of a cancelled campaign moved items: %v -> %v — it must never un-cancel anything", statesAfterCancel, got)
	}

	// None of the three stored anything.
	if n := e.totalPauseRows(t); n != 0 {
		t.Fatalf("%d pause rows after pausing an empty, a complete and a cancelled campaign, want 0", n)
	}
	if n := e.totalCampaignEvents(t); n != 0 {
		t.Fatalf("%d campaign_events after three no-op pauses and resumes, want 0", n)
	}

	// CONTROL: a campaign with live work pauses in the same database.
	live := e.newCampaignID(t)
	e.campaignJobRow(t, live, user, "queued")
	r = e.do(t, "POST", "/v1/pause", pauseBody(live, user)).requireStatus(t, 200)
	requireControlBody(t, r, live, true, true, campaignStatePaused, 1, 0, 0)
	if n := e.totalPauseRows(t); n != 1 {
		t.Fatalf("%d pause rows after the control pause, want 1", n)
	}
}

// TestPause_CancelOfAPausedCampaignReleasesThePause — "a cancel of a paused campaign cancels the unclaimed items
// and finishes", and a cancelled campaign is not paused: cancel answers exactly what it always answered (the four
// keys, the same numbers), every queued item is cancelled with its two events, the in-flight item is flagged and
// finishes, the pause row is gone, and the audit trail reads pause then released_by_cancel. A repeat cancel is
// still a no-op that writes nothing. A resume afterwards changes nothing (there is nothing to resume).
func TestPause_CancelOfAPausedCampaignReleasesThePause(t *testing.T) {
	e := newTestEnv(t, "pausecancel")
	user := e.seedUser(t, "pausecancel@example.com")
	campaign := e.newCampaignID(t)
	var queued []string
	for i := 0; i < 5; i++ {
		id, _ := e.seedCampaignJob(t, campaign, user, "queued")
		queued = append(queued, id)
	}
	e.campaignJobRow(t, campaign, user, "sent")
	inFlight, _ := e.seedCampaignJob(t, campaign, user, "assigned")

	e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)
	if !e.pauseRow(t, campaign, user) {
		t.Fatal("precondition: the campaign is not paused")
	}

	c := e.do(t, "POST", "/v1/cancel", cancelBody(campaign, user)).requireStatus(t, 200)
	if len(c.body) != 4 || c.body["cancelled"] != 5.0 || c.body["in_flight"] != 1.0 || c.body["already_terminal"] != 1.0 || c.body["campaign_id"] != campaign {
		t.Fatalf("cancel of a paused campaign = %s, want exactly {campaign_id, cancelled:5, in_flight:1, already_terminal:1}", c.raw)
	}
	for _, id := range queued {
		var state string
		if err := e.admin.QueryRow(bgctx(), `SELECT state::text FROM send_managed.jobs WHERE id=$1`, id).Scan(&state); err != nil {
			t.Fatalf("read job: %v", err)
		}
		if state != "cancelled" {
			t.Fatalf("an unclaimed item of the paused campaign is %s after the cancel, want cancelled", state)
		}
	}
	var ifState string
	var ifFlag bool
	if err := e.admin.QueryRow(bgctx(), `SELECT state::text, cancel_requested_at IS NOT NULL FROM send_managed.jobs WHERE id=$1`, inFlight).Scan(&ifState, &ifFlag); err != nil {
		t.Fatalf("read in-flight job: %v", err)
	}
	if ifState != "assigned" || !ifFlag {
		t.Fatalf("in-flight item after the cancel: state=%s flagged=%v, want assigned/true", ifState, ifFlag)
	}

	if e.pauseRow(t, campaign, user) {
		t.Fatal("the pause row survived the cancel — a cancelled campaign must not stay paused")
	}
	if got := eventActions(e.campaignEvents(t, campaign)); got != "pause,released_by_cancel" {
		t.Fatalf("campaign_events = %q, want pause,released_by_cancel", got)
	}
	rep := e.do(t, "GET", "/v1/report?campaign_id="+campaign+"&user_id="+user, nil).requireStatus(t, 200)
	if rep.body["paused"] != false {
		t.Fatalf("report paused=%v after a cancel, want false: %s", rep.body["paused"], rep.raw)
	}

	// Idempotent: a repeat cancel answers the same body and writes nothing (no second release event).
	eventsAfter := e.totalCampaignEvents(t)
	again := e.do(t, "POST", "/v1/cancel", cancelBody(campaign, user)).requireStatus(t, 200)
	if again.raw != c.raw {
		t.Fatalf("a repeat cancel differs:\n 1st: %s\n 2nd: %s", c.raw, again.raw)
	}
	if n := e.totalCampaignEvents(t); n != eventsAfter {
		t.Fatalf("a repeat cancel wrote %d campaign_events rows, want 0", n-eventsAfter)
	}

	// Resume after cancel: nothing to resume, nothing un-cancelled.
	r := e.do(t, "POST", "/v1/resume", pauseBody(campaign, user)).requireStatus(t, 200)
	requireControlBody(t, r, campaign, false, false, campaignStateCancelled, 0, 1, 6)
	if got := e.stateCounts(t, campaign); got["cancelled"] != 5 || got["queued"] != 0 {
		t.Fatalf("states after a resume of a cancelled campaign = %v, want cancelled=5 queued=0", got)
	}

	// CONTROL: a cancel of a campaign that was NOT paused releases nothing and writes no campaign event.
	plain := e.newCampaignID(t)
	user2 := e.seedUser(t, "pausecancel2@example.com")
	e.campaignJobRow(t, plain, user2, "queued")
	before := e.totalCampaignEvents(t)
	e.do(t, "POST", "/v1/cancel", cancelBody(plain, user2)).requireStatus(t, 200)
	if n := e.totalCampaignEvents(t); n != before {
		t.Fatalf("a cancel of an unpaused campaign wrote %d campaign_events rows, want 0", n-before)
	}
}

// TestPause_ANewItemSubmittedToAPausedCampaignIsAcceptedAndHeld — the pause is the campaign's, not the items'
// that existed when it was made: /v1/run still answers 202 queued for a new item under the paused campaign id
// (accepting work is not claiming it), the pause stands, and the report counts the new item as queued under
// paused:true. CONTROL (the claim side of "held", with the real dispatcher): internal/dispatch/pause_test.go.
func TestPause_ANewItemSubmittedToAPausedCampaignIsAcceptedAndHeld(t *testing.T) {
	e := newTestEnv(t, "pausenewitem")
	user := e.seedUser(t, "pausenewitem@example.com")
	campaign := e.newCampaignID(t)
	item1 := e.seedJobItemCampaign(t, campaign, user, "new1@example.com")
	e.do(t, "POST", "/v1/run", map[string]any{"job_item_id": item1, "user_id": user}).requireStatus(t, 202)
	e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)

	item2 := e.seedJobItemCampaign(t, campaign, user, "new2@example.com")
	run := e.do(t, "POST", "/v1/run", map[string]any{"job_item_id": item2, "user_id": user}).requireStatus(t, 202)
	if run.str("state") != "queued" || len(run.body) != 2 {
		t.Fatalf("run into a paused campaign = %s, want the unchanged 202 {job_id, state:queued}", run.raw)
	}
	if !e.pauseRow(t, campaign, user) {
		t.Fatal("a /v1/run into the campaign dropped its pause")
	}
	rep := e.do(t, "GET", "/v1/report?campaign_id="+campaign+"&user_id="+user, nil).requireStatus(t, 200)
	tot := rep.body["totals"].(map[string]any)
	if rep.body["paused"] != true || tot["total"] != 2.0 {
		t.Fatalf("report paused=%v total=%v, want true/2: %s", rep.body["paused"], tot["total"], rep.raw)
	}
	r := e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)
	requireControlBody(t, r, campaign, true, false, campaignStatePaused, 2, 0, 0)
}

// TestPause_IsTenantScoped — tenant B pausing or resuming tenant A's campaign id (with B's own, valid user_id)
// touches NOTHING of A's and gets the same answer as for a campaign that does not exist at all; tenant A, in the
// same database, can pause it, and B's resume then cannot clear A's pause (the control for the resume half).
func TestPause_IsTenantScoped(t *testing.T) {
	e := newTestEnv(t, "pausetenant")
	userA := e.seedUser(t, "pauseA@example.com")
	userB := e.seedUser(t, "pauseB@example.com")
	campA := e.newCampaignID(t)
	campB := e.newCampaignID(t)
	for i := 0; i < 3; i++ {
		e.campaignJobRow(t, campA, userA, "queued")
	}
	e.campaignJobRow(t, campB, userB, "queued")

	cross := e.do(t, "POST", "/v1/pause", pauseBody(campA, userB)).requireStatus(t, 200)
	ghostID := e.newCampaignID(t)
	ghost := e.do(t, "POST", "/v1/pause", pauseBody(ghostID, userB)).requireStatus(t, 200)
	requireControlBody(t, cross, campA, false, false, campaignStateEmpty, 0, 0, 0)
	requireControlBody(t, ghost, ghostID, false, false, campaignStateEmpty, 0, 0, 0)
	if strings.ReplaceAll(cross.raw, campA, "X") != strings.ReplaceAll(ghost.raw, ghostID, "X") {
		t.Fatalf("a foreign campaign and an unknown one are distinguishable:\n foreign: %s\n unknown: %s", cross.raw, ghost.raw)
	}
	if e.pauseRow(t, campA, userA) || e.pauseRow(t, campA, userB) || e.totalPauseRows(t) != 0 || e.totalCampaignEvents(t) != 0 {
		t.Fatal("tenant B's pause of tenant A's campaign stored a row or an event")
	}

	// CONTROL: the owner pauses it; a foreign resume cannot clear it; the owner's resume does.
	own := e.do(t, "POST", "/v1/pause", pauseBody(campA, userA)).requireStatus(t, 200)
	requireControlBody(t, own, campA, true, true, campaignStatePaused, 3, 0, 0)
	foreignResume := e.do(t, "POST", "/v1/resume", pauseBody(campA, userB)).requireStatus(t, 200)
	requireControlBody(t, foreignResume, campA, false, false, campaignStateEmpty, 0, 0, 0)
	if !e.pauseRow(t, campA, userA) {
		t.Fatal("tenant B's resume cleared tenant A's pause")
	}
	if rep := e.do(t, "GET", "/v1/report?campaign_id="+campA+"&user_id="+userB, nil).requireStatus(t, 200); rep.body["paused"] != false {
		t.Fatalf("tenant B's report of tenant A's campaign says paused=%v, want false (no existence/state signal across tenants): %s", rep.body["paused"], rep.raw)
	}
	if got := e.stateCounts(t, campB); got["queued"] != 1 {
		t.Fatalf("tenant B's own campaign = %v, want queued=1", got)
	}
	e.do(t, "POST", "/v1/resume", pauseBody(campA, userA)).requireStatus(t, 200)
	if e.pauseRow(t, campA, userA) {
		t.Fatal("the owner's resume did not clear the pause")
	}
}

// TestPause_ValidationAndErrorEnvelope — both routes: the same envelope and codes as cancel. A missing or
// malformed campaign_id / user_id is a 400 validation_failed whose details name the field and say required vs
// malformed, an unknown field is rejected, no token is a 401, and a wrong verb is a coded 405 advertising POST.
func TestPause_ValidationAndErrorEnvelope(t *testing.T) {
	e := newTestEnv(t, "pausevalid")
	user := e.seedUser(t, "pausevalid@example.com")
	campaign := e.newCampaignID(t)

	for _, route := range []string{"/v1/pause", "/v1/resume"} {
		for _, tc := range []struct {
			name string
			body any
			want string
		}{
			{"campaign_id missing", map[string]any{"user_id": user}, "campaign_id:required"},
			{"campaign_id malformed", map[string]any{"campaign_id": "not-a-uuid", "user_id": user}, "campaign_id:malformed"},
			{"user_id missing", map[string]any{"campaign_id": campaign}, "user_id:required"},
			{"user_id malformed", map[string]any{"campaign_id": campaign, "user_id": "nope"}, "user_id:malformed"},
		} {
			r := e.do(t, "POST", route, tc.body).requireStatus(t, 400)
			if r.errorCode() != codeValidationFailed {
				t.Fatalf("%s %s: code = %q, want validation_failed: %s", route, tc.name, r.errorCode(), r.raw)
			}
			if got := r.errorDetailFields(); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("%s %s: details = %v, want [%s]: %s", route, tc.name, got, tc.want, r.raw)
			}
		}
		if r := e.do(t, "POST", route, nil).requireStatus(t, 400); r.errorCode() != codeValidationFailed {
			t.Fatalf("%s empty body: %s", route, r.raw)
		}
		if r := e.do(t, "POST", route, map[string]any{"campaign_id": campaign, "user_id": user, "force": true}).requireStatus(t, 400); r.errorCode() != codeValidationFailed {
			t.Fatalf("%s unknown field: code = %q: %s", route, r.errorCode(), r.raw)
		}
		// A body that is not JSON at all, and one whose field has the wrong JSON type.
		if r := e.do(t, "POST", route, "not an object").requireStatus(t, 400); r.errorCode() != codeValidationFailed {
			t.Fatalf("%s malformed body: %s", route, r.raw)
		}
		wt := e.do(t, "POST", route, map[string]any{"campaign_id": 7, "user_id": user}).requireStatus(t, 400)
		if got := wt.errorDetailFields(); len(got) != 1 || got[0] != "campaign_id:malformed" {
			t.Fatalf("%s wrong-typed campaign_id: details = %v: %s", route, got, wt.raw)
		}

		// Auth: the same service token as the sibling routes, and nothing else.
		if r := e.doUnauthenticated(t, "POST", route); r.status != 401 || r.errorCode() != codeUnauthenticated {
			t.Fatalf("%s no token: status=%d body=%s, want 401 unauthenticated", route, r.status, r.raw)
		}
		// Wrong verb: a coded 405 advertising POST (both verbs a client might try).
		for _, verb := range []string{"GET", "DELETE"} {
			g := e.doRaw(t, verb, route)
			if g.status != 405 {
				t.Fatalf("%s %s: status=%d, want 405: %s", verb, route, g.status, g.raw)
			}
			assertErrorEnvelope(t, g, codeMethodNotAllowed)
			if allow := g.header.Get("Allow"); allow != "POST" {
				t.Fatalf("%s %s: Allow=%q, want POST", verb, route, allow)
			}
		}
	}
	// None of the refusals stored anything.
	if e.totalPauseRows(t) != 0 || e.totalCampaignEvents(t) != 0 {
		t.Fatal("a refused request stored a pause or an event")
	}
}

// TestPause_OldShapesAreUnchangedApartFromTheNewField — the additive-only proof. The campaign report's top-level
// key set is exactly the old one plus `paused`; totals, progress, items and each item keep their old keys and
// meaning; `dispatch_paused` is independent of `paused` (the operator rung and one campaign are different
// things, and both can be true at once); cancel still answers its four keys; quote and run answer what they did.
func TestPause_OldShapesAreUnchangedApartFromTheNewField(t *testing.T) {
	e := newTestEnv(t, "pauseshapes")
	user := e.seedUser(t, "pauseshapes@example.com")
	campaign := e.newCampaignID(t)
	e.campaignJobRow(t, campaign, user, "queued")
	e.campaignJobRow(t, campaign, user, "sent")

	report := func() resp {
		return e.do(t, "GET", "/v1/report?campaign_id="+campaign+"&user_id="+user, nil).requireStatus(t, 200)
	}
	oldTop := []string{"campaign_id", "dispatch_paused", "items", "progress", "totals"}
	wantTop := append(append([]string{}, oldTop...), "paused")
	sort.Strings(wantTop)
	for label, r := range map[string]resp{"before a pause": report()} {
		if got := sortedKeys(r.body); !reflect.DeepEqual(got, wantTop) {
			t.Fatalf("report top-level keys %s = %v, want the old %v plus paused", label, got, oldTop)
		}
		if got := sortedKeys(r.body["totals"].(map[string]any)); !reflect.DeepEqual(got, []string{"bounced", "cancelled", "failed", "in_flight", "pending", "sent", "total", "waiting_for_capacity"}) {
			t.Fatalf("report totals keys changed: %v", got)
		}
		if got := sortedKeys(r.body["progress"].(map[string]any)); !reflect.DeepEqual(got, []string{"fraction_complete", "is_complete", "terminal"}) {
			t.Fatalf("report progress keys changed: %v", got)
		}
		items := r.body["items"].(map[string]any)
		if got := sortedKeys(items); !reflect.DeepEqual(got, []string{"next_cursor", "page_size", "results"}) {
			t.Fatalf("report items keys changed: %v", got)
		}
		for _, raw := range items["results"].([]any) {
			if got := sortedKeys(raw.(map[string]any)); !reflect.DeepEqual(got, []string{"attempt_count", "completed_at", "error_class", "job_item_id", "provider_message_id", "reason", "state"}) {
				t.Fatalf("report item keys changed: %v", got)
			}
		}
		if r.body["paused"] != false || r.body["dispatch_paused"] != false {
			t.Fatalf("report paused=%v dispatch_paused=%v before anything, want false/false", r.body["paused"], r.body["dispatch_paused"])
		}
	}

	// paused and dispatch_paused are INDEPENDENT: each alone, then both.
	e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)
	if r := report(); r.body["paused"] != true || r.body["dispatch_paused"] != false {
		t.Fatalf("campaign paused, rung serving: paused=%v dispatch_paused=%v, want true/false", r.body["paused"], r.body["dispatch_paused"])
	}
	e.setRungConfigStr(t, "dispatch_mode", "stopped")
	if r := report(); r.body["paused"] != true || r.body["dispatch_paused"] != true {
		t.Fatalf("campaign paused AND rung stopped: paused=%v dispatch_paused=%v, want true/true", r.body["paused"], r.body["dispatch_paused"])
	}
	e.do(t, "POST", "/v1/resume", pauseBody(campaign, user)).requireStatus(t, 200)
	if r := report(); r.body["paused"] != false || r.body["dispatch_paused"] != true {
		t.Fatalf("campaign resumed, rung stopped: paused=%v dispatch_paused=%v, want false/true — resume must not clear the operator's rung", r.body["paused"], r.body["dispatch_paused"])
	}
	e.setRungConfigStr(t, "dispatch_mode", "serving")

	// cancel: the same four keys, with or without a pause beside it.
	other := e.newCampaignID(t)
	e.campaignJobRow(t, other, user, "queued")
	c := e.do(t, "POST", "/v1/cancel", cancelBody(other, user)).requireStatus(t, 200)
	if got := sortedKeys(c.body); !reflect.DeepEqual(got, []string{"already_terminal", "campaign_id", "cancelled", "in_flight"}) {
		t.Fatalf("cancel keys = %v, want the four it always had", got)
	}

	// quote and run: the shapes they always had.
	q := e.do(t, "POST", "/v1/quote", map[string]any{"recipient_count": 3}).requireStatus(t, 200)
	if got := sortedKeys(q.body); !reflect.DeepEqual(got, []string{"cost", "currency", "recipient_count", "tier", "unit_price_credits"}) {
		t.Fatalf("quote keys = %v, want the five it always had", got)
	}
	item := e.seedJobItemCampaign(t, e.newCampaignID(t), e.seedUser(t, "pauseshapes-run@example.com"), "shape@example.com")
	runUser := e.jobItemOwner(t, item)
	run := e.do(t, "POST", "/v1/run", map[string]any{"job_item_id": item, "user_id": runUser}).requireStatus(t, 202)
	if got := sortedKeys(run.body); !reflect.DeepEqual(got, []string{"job_id", "state"}) {
		t.Fatalf("run keys = %v, want job_id/state", got)
	}
}

// jobItemOwner reads public.job_items.user_id (the tenant a seeded item belongs to).
func (e *testEnv) jobItemOwner(t *testing.T, itemID string) string {
	t.Helper()
	var u string
	if err := e.admin.QueryRow(bgctx(), `SELECT user_id::text FROM public.job_items WHERE id=$1`, itemID).Scan(&u); err != nil {
		t.Fatalf("job item owner: %v", err)
	}
	return u
}

// TestPause_DescribeAdvertisesTheCapability — describe gains capabilities.campaign_pause_resume=true and loses
// nothing: every capability that was there still is, with the same value.
func TestPause_DescribeAdvertisesTheCapability(t *testing.T) {
	e := newTestEnv(t, "pausedescribe")
	r := e.do(t, "GET", "/v1/describe", nil).requireStatus(t, 200)
	caps, _ := r.body["capabilities"].(map[string]any)
	if caps["campaign_pause_resume"] != true {
		t.Fatalf("capabilities.campaign_pause_resume = %v, want true; capabilities=%v", caps["campaign_pause_resume"], caps)
	}
	for key, want := range map[string]any{
		"single_send": true, "sequences": false, "reply_to_per_campaign": true,
		"open_tracking": false, "click_tracking": false, "content_variation": true, "plain_text_alternative": true,
	} {
		if caps[key] != want {
			t.Fatalf("capabilities.%s = %v, want %v (an existing capability changed)", key, caps[key], want)
		}
	}
	// api_version is still derived from the route table, which now has seven routes of one version.
	if r.body["api_version"] != "v1" {
		t.Fatalf("api_version = %v, want v1", r.body["api_version"])
	}
}

// TestPause_WorksAtEveryDispatchRung — like cancel, a tenant can hold and release its campaign when everything
// else is stopped: at the deepest rung (`stopped`, where /v1/run is refused 503) pause and resume still answer
// 200 and still change the stored flag. CONTROL: /v1/run IS refused at that rung, so the rung is really in force.
func TestPause_WorksAtEveryDispatchRung(t *testing.T) {
	e := newTestEnv(t, "pauserung")
	user := e.seedUser(t, "pauserung@example.com")
	for _, rung := range []string{"serving", "accept_and_defer", "refuse_new", "stopped"} {
		e.setRungConfigStr(t, "dispatch_mode", rung)
		campaign := e.newCampaignID(t)
		e.campaignJobRow(t, campaign, user, "queued")
		if rung == "refuse_new" || rung == "stopped" {
			item := e.seedJobItemCampaign(t, e.newCampaignID(t), user, "rung-"+rung+"@example.com")
			if r := e.do(t, "POST", "/v1/run", map[string]any{"job_item_id": item, "user_id": user}); r.status != 503 {
				t.Fatalf("control: /v1/run at the %s rung = %d, want 503 — the rung is not in force: %s", rung, r.status, r.raw)
			}
		}
		p := e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)
		if p.body["paused"] != true || p.body["changed"] != true {
			t.Fatalf("pause at the %s rung = %s, want paused:true changed:true", rung, p.raw)
		}
		r := e.do(t, "POST", "/v1/resume", pauseBody(campaign, user)).requireStatus(t, 200)
		if r.body["paused"] != false || r.body["changed"] != true {
			t.Fatalf("resume at the %s rung = %s, want paused:false changed:true", rung, r.raw)
		}
	}
}

// TestPause_TakesTheCampaignLock_AndConcurrentPausesWriteOneEvent — the forced interleave for the write side. The
// campaign's advisory lock is held on its own connection; two pause calls are fired and BOTH are observed blocked
// on it (so the handler really takes the lock, and the two calls really contended); neither returns while it is
// held. When it is released both complete, exactly one reports changed:true, and exactly one pause row and one
// event exist — a no-op writes no event even when the two calls raced. CONTROL: the same call with the lock free
// returned at once in every other test in this file.
func TestPause_TakesTheCampaignLock_AndConcurrentPausesWriteOneEvent(t *testing.T) {
	e := newTestEnv(t, "pauselock")
	user := e.seedUser(t, "pauselock@example.com")
	campaign := e.newCampaignID(t)
	for i := 0; i < 3; i++ {
		e.campaignJobRow(t, campaign, user, "queued")
	}

	holder, err := e.admin.Begin(bgctx())
	if err != nil {
		t.Fatalf("begin holder: %v", err)
	}
	defer holder.Rollback(bgctx())
	if _, err := holder.Exec(bgctx(),
		`SELECT pg_advisory_xact_lock(send_managed.fn_campaign_pause_lock_key($1::uuid, $2::uuid))`, campaign, user); err != nil {
		t.Fatalf("hold the campaign lock: %v", err)
	}

	a := e.doAsync("POST", "/v1/pause", pauseBody(campaign, user))
	b := e.doAsync("POST", "/v1/pause", pauseBody(campaign, user))
	e.waitBlocked(t, "fn_campaign_pause_lock_key", 2) // PROOF OF CONTENTION: both pauses are waiting on the held lock
	select {
	case out := <-a:
		t.Fatalf("pause A returned (%+v) while the campaign lock was held — it did not wait", out)
	case out := <-b:
		t.Fatalf("pause B returned (%+v) while the campaign lock was held — it did not wait", out)
	default:
	}
	// Read through the app pool, not the admin connection that holds the lock transaction open.
	var rowsWhileHeld int
	if err := e.pool.QueryRow(bgctx(), `SELECT count(*) FROM send_managed.campaign_pauses WHERE campaign_id=$1`, campaign).Scan(&rowsWhileHeld); err != nil {
		t.Fatalf("count pause rows while held: %v", err)
	}
	if rowsWhileHeld != 0 {
		t.Fatal("a pause row appeared while the lock was held")
	}

	if err := holder.Commit(bgctx()); err != nil {
		t.Fatalf("release the lock: %v", err)
	}
	ra, rb := awaitAsync(t, a), awaitAsync(t, b)
	changed := 0
	for _, r := range []resp{ra, rb} {
		if r.body["paused"] != true {
			t.Fatalf("a pause answered paused=%v, want true: %s", r.body["paused"], r.raw)
		}
		if r.body["changed"] == true {
			changed++
		}
	}
	if changed != 1 {
		t.Fatalf("%d of the two concurrent pauses reported changed:true, want exactly 1:\n A: %s\n B: %s", changed, ra.raw, rb.raw)
	}
	if got := eventActions(e.campaignEvents(t, campaign)); got != "pause" {
		t.Fatalf("campaign_events = %q after two concurrent pauses, want exactly one pause", got)
	}
	if n := e.totalPauseRows(t); n != 1 {
		t.Fatalf("%d pause rows, want 1", n)
	}
}

// TestPause_CampaignEventsAreAppendOnly — the audit sink cannot be edited: an UPDATE is refused by the trigger
// even for the table owner / a superuser (privileges do not stop those, triggers do), and the app role holds no
// UPDATE or DELETE privilege on it at all. CONTROL: an INSERT and a SELECT as the app role succeed.
func TestPause_CampaignEventsAreAppendOnly(t *testing.T) {
	e := newTestEnv(t, "pauseappend")
	user := e.seedUser(t, "pauseappend@example.com")
	campaign := e.newCampaignID(t)
	e.campaignJobRow(t, campaign, user, "queued")
	e.do(t, "POST", "/v1/pause", pauseBody(campaign, user)).requireStatus(t, 200)

	if _, err := e.admin.Exec(bgctx(), `UPDATE send_managed.campaign_events SET action = 'resume' WHERE campaign_id=$1`, campaign); err == nil {
		t.Fatal("a superuser UPDATE of campaign_events succeeded — the append-only trigger is missing")
	}
	if got := eventActions(e.campaignEvents(t, campaign)); got != "pause" {
		t.Fatalf("campaign_events = %q after a refused UPDATE, want unchanged (pause)", got)
	}
	if _, err := e.pool.Exec(bgctx(), `UPDATE send_managed.campaign_events SET action = 'resume' WHERE campaign_id=$1`, campaign); err == nil {
		t.Fatal("the app role UPDATEd campaign_events — it must hold no UPDATE privilege on the audit sink")
	}
	if _, err := e.pool.Exec(bgctx(), `DELETE FROM send_managed.campaign_events WHERE campaign_id=$1`, campaign); err == nil {
		t.Fatal("the app role DELETEd from campaign_events — it must hold no DELETE privilege on the audit sink")
	}
	// CONTROL: the privileges the app role does hold work.
	if _, err := e.pool.Exec(bgctx(),
		`INSERT INTO send_managed.campaign_events (campaign_id, user_id, actor, action) VALUES ($1,$2,'system','resume')`, campaign, user); err != nil {
		t.Fatalf("the app role could not INSERT into campaign_events: %v", err)
	}
	var n int
	if err := e.pool.QueryRow(bgctx(), `SELECT count(*) FROM send_managed.campaign_events WHERE campaign_id=$1`, campaign).Scan(&n); err != nil || n != 2 {
		t.Fatalf("the app role reads %d campaign_events rows (err %v), want 2", n, err)
	}
	// An action outside the vocabulary is refused by the CHECK.
	if _, err := e.pool.Exec(bgctx(),
		`INSERT INTO send_managed.campaign_events (campaign_id, user_id, actor, action) VALUES ($1,$2,'system','explode')`, campaign, user); err == nil {
		t.Fatal("an action outside {pause, resume, released_by_cancel} was accepted")
	}
}
