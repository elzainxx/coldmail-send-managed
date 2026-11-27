package dispatch

// list_unsubscribe_test.go — Phase 5 S4 (send_managed_0032, ADR-0019), the Control half of the per-recipient unsubscribe link:
// what a job's unsubscribe_url becomes on the worker wire.
//
//   - listUnsubscribeHeaders (pure, no database): NULL builds nothing; a clean https URL builds EXACTLY the two headers; every
//     hostile value (CR, LF, CRLF with an injected header, NUL, any other control character, a space, an angle bracket, a
//     non-ASCII byte, a non-https URL, a line the RFC 5322 limit forbids) is REFUSED and yields no header at all. The refusal
//     never carries the URL. Each refusal has its accept-control (the hostile value's harmless cousin, and the exact length limit);
//   - the two claim queries RETURN the column, so it reaches the dispatcher;
//   - the push_job frame carries the pair exactly once for a job that has a link and neither header for a job that has none;
//   - a stored value the builder refuses (the CHECK removed in the test clone, since the CHECK already forbids it) is requeued
//     BEFORE an account slot is spent and never pushed, while the control job in the same database is pushed;
//   - send_logs.headers records the pair for the job that carried it.
//
// The paired control of every "absent" case is the "present" case in the same test (and the reverse).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coldmail-send-managed/control/internal/workerproto"
)

const goodUnsubscribeURL = "https://platform.example.net/u/Zm9vYmFy-token_0123456789"

func TestListUnsubscribeHeaders_NullBuildsNothing_ACleanURLBuildsExactlyTheTwoHeaders(t *testing.T) {
	if h, r := listUnsubscribeHeaders(nil); h != nil || r != nil {
		t.Fatalf("NULL: headers=%v refusal=%v, want neither (a job without a link carries neither header)", h, r)
	}
	u := goodUnsubscribeURL
	h, r := listUnsubscribeHeaders(&u)
	if r != nil {
		t.Fatalf("a clean https URL was refused: %v", r)
	}
	if len(h) != 2 {
		t.Fatalf("the builder returned %d headers, want exactly 2: %v", len(h), h)
	}
	if h["List-Unsubscribe"] != "<"+goodUnsubscribeURL+">" {
		t.Fatalf("List-Unsubscribe = %q, want the URL in ONE pair of angle brackets", h["List-Unsubscribe"])
	}
	if h["List-Unsubscribe-Post"] != "List-Unsubscribe=One-Click" {
		t.Fatalf("List-Unsubscribe-Post = %q, want the fixed RFC 8058 value", h["List-Unsubscribe-Post"])
	}
}

func TestListUnsubscribeHeaders_HostileValuesAreRefused(t *testing.T) {
	long := "https://example.com/" + strings.Repeat("a", maxUnsubscribeURLOctets-len("https://example.com/")+1) // one octet more than a header line can carry
	for name, in := range map[string]string{
		"empty string":                      "",
		"LF":                                "https://example.com/a\nb",
		"CR":                                "https://example.com/a\rb",
		"CRLF":                              "https://example.com/a\r\nb",
		"CRLF with an injected Bcc header":  "https://example.com/u\r\nBcc: victim@evil.example",
		"trailing LF":                       "https://example.com/u\n",
		"NUL":                               "https://example.com/a\x00b",
		"tab":                               "https://example.com/a\tb",
		"space":                             "https://example.com/a b",
		"trailing space":                    "https://example.com/u ",
		"leading space":                     " https://example.com/u",
		"C0 control 0x01":                   "https://example.com/a\x01b",
		"C0 control 0x1f":                   "https://example.com/a\x1fb",
		"DEL":                               "https://example.com/a\x7fb",
		"C1 control U+0085 (NEL)":           "https://example.com/a\u0085b",
		"line separator U+2028":             "https://example.com/a\u2028b",
		"a less-than sign":                  "https://example.com/a<b",
		"a greater-than sign":               "https://example.com/a>b",
		"an early close and a second URL":   "https://example.com/u>, <https://evil.example/x",
		"non-ASCII letter":                  "https://example.com/café",
		"non-ASCII host":                    "https://bücher.example/u",
		"invalid UTF-8 byte":                "https://example.com/a\xffb",
		"http, not https":                   "http://example.com/u",
		"uppercase scheme":                  "HTTPS://example.com/u",
		"another scheme":                    "ftp://example.com/u",
		"mailto":                            "mailto:unsubscribe@example.com",
		"no scheme":                         "example.com/u",
		"the scheme alone":                  "https://",
		"one octet over the RFC 5322 limit": long,
	} {
		u := in
		h, r := listUnsubscribeHeaders(&u)
		if r == nil || h != nil {
			t.Errorf("%s: headers=%v refusal=%v, want a refusal and NO header (never half of the pair, never a cleaned value)", name, h, r)
			continue
		}
		if in != "" && strings.Contains(r.Error(), in) {
			t.Errorf("%s: the refusal text carries the URL: %q (it is logged and must never hold the per-recipient link)", name, r.Error())
		}
	}
}

// The accept-controls of the table above: values that LOOK hostile to a naive filter but are legal, so the refusals are
// the characters and the limit, not "anything unusual".
func TestListUnsubscribeHeaders_LegalCousinsOfTheHostileValuesAreAccepted(t *testing.T) {
	atLimit := "https://example.com/" + strings.Repeat("a", maxUnsubscribeURLOctets-len("https://example.com/"))
	for name, in := range map[string]string{
		"percent-encoded CRLF stays encoded, never decoded": "https://example.com/u?x=%0d%0aBcc:victim@evil.example",
		"query, fragment and the usual separators":          "https://example.com/u/abc_DEF-123?a=1&b=2;c=3,d=(4)~5#frag",
		"a port and a user-info-free authority":             "https://example.com:8443/u/x",
		"an IP-literal-free host with a hyphen":             "https://mail-out.example.co.uk/unsubscribe",
		"exactly the longest URL one header line can carry": atLimit,
	} {
		u := in
		h, r := listUnsubscribeHeaders(&u)
		if r != nil {
			t.Errorf("%s: refused: %v", name, r)
			continue
		}
		if h["List-Unsubscribe"] != "<"+in+">" {
			t.Errorf("%s: List-Unsubscribe = %q, want the URL verbatim in angle brackets", name, h["List-Unsubscribe"])
		}
	}
	// The limit is the RFC 5322 line limit, exactly: the line "List-Unsubscribe: <URL>" is 998 octets at the longest legal URL.
	line := "List-Unsubscribe: " + "<" + atLimit + ">"
	if len(line) != 998 {
		t.Fatalf("the longest accepted header line is %d octets, want exactly 998 (RFC 5322 section 2.1.1)", len(line))
	}
}

// The structural half of "appears exactly once": the base header set never holds either name in any case, so merging the pair
// in produces each name once (a Go map has one value per key and the worker writes one line per key).
func TestMergeHeaders_EachNameAppearsOnce_NullAddsNothing(t *testing.T) {
	base := func() map[string]string {
		return buildHeaders("Sender", "sender@ourdomain.com", "rcpt@example.com", "Subj", "reply@ourdomain.com", "<id@ourdomain.com>", time.Now())
	}
	count := func(h map[string]string, name string) int {
		n := 0
		for k := range h {
			if strings.EqualFold(k, name) {
				n++
			}
		}
		return n
	}
	b := base()
	if count(b, "List-Unsubscribe") != 0 || count(b, "List-Unsubscribe-Post") != 0 {
		t.Fatalf("buildHeaders itself carries a List-Unsubscribe name: %v (the pair would then appear twice)", b)
	}
	want := len(b)

	u := goodUnsubscribeURL
	pair, r := listUnsubscribeHeaders(&u)
	if r != nil {
		t.Fatalf("builder refused a clean URL: %v", r)
	}
	with := base()
	mergeHeaders(with, pair)
	if len(with) != want+2 || count(with, "List-Unsubscribe") != 1 || count(with, "List-Unsubscribe-Post") != 1 {
		t.Fatalf("after the merge: %d headers (want %d), List-Unsubscribe x%d, List-Unsubscribe-Post x%d: %v",
			len(with), want+2, count(with, "List-Unsubscribe"), count(with, "List-Unsubscribe-Post"), with)
	}
	// control: NULL adds nothing, and the other headers are untouched by the merge
	without := base()
	nilPair, _ := listUnsubscribeHeaders(nil)
	mergeHeaders(without, nilPair)
	if len(without) != want || count(without, "List-Unsubscribe") != 0 || count(without, "List-Unsubscribe-Post") != 0 {
		t.Fatalf("a NULL link changed the header set: %v", without)
	}
	for k, v := range b {
		if with[k] != v || without[k] != v {
			t.Fatalf("the merge changed the %s header: with=%q without=%q want %q", k, with[k], without[k], v)
		}
	}
}

// --- against a real database --------------------------------------------------------------------------------------------

func (e *dispatchEnv) setUnsubscribeURL(t *testing.T, jobID string, url *string) {
	t.Helper()
	if _, err := e.admin.Exec(context.Background(), `UPDATE send_managed.jobs SET unsubscribe_url=$2 WHERE id=$1`, jobID, url); err != nil {
		t.Fatalf("set unsubscribe_url: %v", err)
	}
}

// Both claim queries must RETURN unsubscribe_url: a claim that did not would hand the dispatcher a job without its link and
// every message would silently go out without the headers.
func TestListUnsubscribe_BothClaimQueriesReturnTheColumn(t *testing.T) {
	e := newDispatchEnv(t, "unsubclaim")
	ctx := context.Background()

	withLink := e.seedQueuedJob(t, "claim-unsub@example.com")
	e.setUnsubscribeURL(t, withLink, strptr(goodUnsubscribeURL))
	j, ok, err := e.d.claimOne(ctx, e.px.workerID, 120)
	if err != nil || !ok {
		t.Fatalf("claimOne: ok=%v err=%v", ok, err)
	}
	if j.id != withLink || j.unsubscribeURL == nil || *j.unsubscribeURL != goodUnsubscribeURL {
		t.Fatalf("claimOne returned job %s unsubscribeURL=%v, want job %s with its link", j.id, j.unsubscribeURL, withLink)
	}

	user := e.seedUser(t, "claim-unsub-tenant@example.com")
	linked := e.seedQueuedJobFor(t, user, "claim-unsub-2@example.com")
	e.setUnsubscribeURL(t, linked, strptr(goodUnsubscribeURL+"-2"))
	bare := e.seedQueuedJobFor(t, user, "claim-unsub-3@example.com")
	got, err := e.d.claimForUser(ctx, user, 10, 120)
	if err != nil || len(got) != 2 {
		t.Fatalf("claimForUser: %d jobs err=%v, want 2", len(got), err)
	}
	for _, g := range got {
		switch g.id {
		case linked:
			if g.unsubscribeURL == nil || *g.unsubscribeURL != goodUnsubscribeURL+"-2" {
				t.Fatalf("claimForUser dropped unsubscribe_url for %s: %v", g.id, g.unsubscribeURL)
			}
		case bare:
			if g.unsubscribeURL != nil {
				t.Fatalf("claimForUser invented a link for the job that has none: %q", *g.unsubscribeURL)
			}
		default:
			t.Fatalf("claimForUser returned an unexpected job %s", g.id)
		}
	}
}

func TestListUnsubscribe_ReachesThePushJobExactlyOnce_AndOnlyWhenThereIsALink(t *testing.T) {
	e := newDispatchEnv(t, "unsubpush")
	ctx := context.Background()
	pool := e.seedPool(t)
	e.seedAccount(t, pool, "secret-for-unsub-test")

	cases := []struct {
		name string
		url  *string
	}{
		{"a link", strptr(goodUnsubscribeURL)},
		{"NULL", nil},
		{"another link", strptr("https://platform.example.net/u/other?x=1&y=2")},
	}
	var baseKeys []string
	for i, c := range cases {
		job := e.seedQueuedJob(t, fmt.Sprintf("unsubpush%d@example.com", i))
		e.setUnsubscribeURL(t, job, c.url)
		pushed, err := e.d.TryDispatch(ctx)
		if err != nil || pushed != job {
			t.Fatalf("%s: TryDispatch pushed %q err=%v, want %s", c.name, pushed, err, job)
		}
		pj, ok := e.px.lastPush()
		if !ok {
			t.Fatalf("%s: no push recorded", c.name)
		}
		raw, err := json.Marshal(pj.Send)
		if err != nil {
			t.Fatalf("%s: marshal send: %v", c.name, err)
		}
		// the decoded frame is what the worker sees: JSON.parse of exactly this
		var frame struct {
			Headers map[string]string `json:"headers"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("%s: decode send: %v", c.name, err)
		}
		nLU := strings.Count(string(raw), `"List-Unsubscribe":`)
		nPost := strings.Count(string(raw), `"List-Unsubscribe-Post":`)
		if c.url != nil {
			if nLU != 1 || nPost != 1 {
				t.Fatalf("%s: the serialized frame names List-Unsubscribe %d time(s) and List-Unsubscribe-Post %d time(s), want exactly once each: %s", c.name, nLU, nPost, raw)
			}
			if frame.Headers["List-Unsubscribe"] != "<"+*c.url+">" || frame.Headers["List-Unsubscribe-Post"] != "List-Unsubscribe=One-Click" {
				t.Fatalf("%s: headers on the wire = %v, want the URL in angle brackets and the one-click value", c.name, frame.Headers)
			}
		} else if nLU != 0 || nPost != 0 {
			t.Fatalf("%s: a job without a link carries List-Unsubscribe x%d / List-Unsubscribe-Post x%d: %s", c.name, nLU, nPost, raw)
		}
		// the rest of the header set is exactly what it was without the pair: same names for every case
		var keys []string
		for k := range frame.Headers {
			if k != "List-Unsubscribe" && k != "List-Unsubscribe-Post" {
				keys = append(keys, k)
			}
		}
		if i == 0 {
			baseKeys = keys
		}
		if len(keys) != len(baseKeys) {
			t.Fatalf("%s: the link changed the OTHER headers: %v vs %v", c.name, keys, baseKeys)
		}
		if frame.Headers["To"] != fmt.Sprintf("unsubpush%d@example.com", i) {
			t.Fatalf("%s: the To header changed: %v", c.name, frame.Headers)
		}
		e.oh.Handle(e.px.workerID, workerproto.Report{Type: workerproto.TypeReport, JobID: job, Outcome: workerproto.OutcomeAccepted,
			ProviderMessageID: fmt.Sprintf("PM-UNSUB-%d", i), SMTPResponse: "250 2.0.0 Ok"})
		e.px.freeAllWorkers()
	}
}

// The builder is the SECOND line of defence: the CHECK on the column already refuses a hostile value, so the clone's CHECK is
// removed here to put one into a row at all. The refused job is requeued under the header_injection reason family and NOTHING is
// pushed for it, and no account slot was spent on it; the job of the same database whose link is fine IS pushed (so the first
// half is not "the dispatcher is dead"), with its own link and nobody else's.
func TestListUnsubscribe_AHostileStoredValueIsRefusedBeforeAnAccountSlotIsSpent(t *testing.T) {
	e := newDispatchEnv(t, "unsubhostile")
	ctx := context.Background()
	pool := e.seedPool(t)
	acct := e.seedAccount(t, pool, "secret-for-unsub-hostile")
	if _, err := e.admin.Exec(ctx, `ALTER TABLE send_managed.jobs DROP CONSTRAINT jobs_unsubscribe_url_check`); err != nil {
		t.Fatalf("drop the CHECK in the test clone: %v", err)
	}
	slots := func() int {
		var n int
		if err := e.admin.QueryRow(ctx, `SELECT daily_sent_count FROM send_managed.accounts WHERE id=$1`, acct).Scan(&n); err != nil {
			t.Fatalf("read daily_sent_count: %v", err)
		}
		return n
	}

	hostile := e.seedQueuedJob(t, "unsub-hostile@example.com")
	e.setUnsubscribeURL(t, hostile, strptr("https://example.com/u\r\nBcc: victim@evil.example"))
	good := e.seedQueuedJob(t, "unsub-good@example.com")
	e.setUnsubscribeURL(t, good, strptr(goodUnsubscribeURL))

	// the oldest claimable job is the hostile one
	pushed, err := e.d.TryDispatch(ctx)
	if err != nil || pushed != "" {
		t.Fatalf("hostile value: TryDispatch pushed %q err=%v, want nothing pushed", pushed, err)
	}
	if e.px.pushCount() != 0 {
		t.Fatalf("a push_job was recorded for a job whose link the builder refuses")
	}
	if state, _, _, _, _ := e.jobState(t, hostile); state != "queued" {
		t.Fatalf("the refused job is %q, want queued (requeued, never sent, never failed)", state)
	}
	var msg *string
	if err := e.admin.QueryRow(ctx, `SELECT last_error_message FROM send_managed.jobs WHERE id=$1`, hostile).Scan(&msg); err != nil {
		t.Fatalf("read last_error_message: %v", err)
	}
	if msg == nil || !strings.HasPrefix(*msg, "header_injection:") {
		t.Fatalf("last_error_message = %v, want the header_injection reason family", msg)
	}
	if strings.Contains(*msg, "evil.example") {
		t.Fatalf("the stored reason carries the hostile value: %q", *msg)
	}
	if n := slots(); n != 0 {
		t.Fatalf("daily_sent_count = %d after the refusal, want 0 (a refused job must not spend an account slot)", n)
	}

	// control: the next claim is the good job and it goes out with ITS link
	pushed, err = e.d.TryDispatch(ctx)
	if err != nil || pushed != good {
		t.Fatalf("control: TryDispatch pushed %q err=%v, want the good job %s", pushed, err, good)
	}
	pj, _ := e.px.lastPush()
	if pj.Send.Headers["List-Unsubscribe"] != "<"+goodUnsubscribeURL+">" {
		t.Fatalf("control: the good job's List-Unsubscribe = %q", pj.Send.Headers["List-Unsubscribe"])
	}
	if n := slots(); n != 1 {
		t.Fatalf("control: daily_sent_count = %d after the good job, want 1", n)
	}
}

func TestListUnsubscribe_SendLogsRecordsTheHeadersTheMessageCarried(t *testing.T) {
	e := newDispatchEnv(t, "unsublog")
	ctx := context.Background()
	pool := e.seedPool(t)
	e.seedAccount(t, pool, "secret-for-unsub-log")

	for i, url := range []*string{strptr(goodUnsubscribeURL), nil} {
		job := e.seedQueuedJob(t, fmt.Sprintf("unsublog%d@example.com", i))
		e.setUnsubscribeURL(t, job, url)
		if pushed, err := e.d.TryDispatch(ctx); err != nil || pushed != job {
			t.Fatalf("case %d: TryDispatch pushed %q err=%v, want %s", i, pushed, err, job)
		}
		e.oh.Handle(e.px.workerID, workerproto.Report{Type: workerproto.TypeReport, JobID: job, Outcome: workerproto.OutcomeAccepted,
			ProviderMessageID: fmt.Sprintf("PM-UNSUBLOG-%d", i), SMTPResponse: "250 2.0.0 Ok"})
		e.px.freeAllWorkers()

		var lu, post *string
		if err := e.admin.QueryRow(ctx,
			`SELECT headers->>'List-Unsubscribe', headers->>'List-Unsubscribe-Post' FROM send_managed.send_logs WHERE job_id=$1`, job).Scan(&lu, &post); err != nil {
			t.Fatalf("case %d: read send_logs.headers: %v", i, err)
		}
		if url != nil {
			if lu == nil || *lu != "<"+*url+">" || post == nil || *post != "List-Unsubscribe=One-Click" {
				t.Fatalf("case %d: send_logs.headers List-Unsubscribe=%v List-Unsubscribe-Post=%v, want the pair the message carried", i, lu, post)
			}
		} else if lu != nil || post != nil {
			t.Fatalf("case %d: send_logs.headers carries the pair for a job without a link: %v / %v", i, lu, post)
		}
	}
}
