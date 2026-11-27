package platformapi

// unsubscribe_url_run_test.go — Phase 5 S4 (send_managed_0032, ADR-0019), the Domain-A half: POST /v1/run copies the platform's
// per-recipient public.job_items.unsubscribe_url into send_managed.jobs.unsubscribe_url in the SAME statement (J2) that copies the
// rest of the item; the column's CHECK refuses a value that could not go into a header; describe advertises the capability.
//
// Per behaviour, with its paired control:
//   - a link present -> the job row holds it VERBATIM (no trim, no normalisation); CONTROL: absent (NULL) -> NULL, in the same
//     campaign, so a run that always copied a value, or never did, fails one of the two;
//   - exactly 2000 characters is accepted (202), 2001 is refused 400 validation_failed and NO job row is written; the refusal of
//     each forbidden character (space, tab, CR, LF, other control characters, `<`, `>`) and of a non-https scheme has the SAME
//     paired control (the at-limit / ordinary URL runs), and the refused item is runnable again once its link is fixed;
//   - describe.capabilities.list_unsubscribe is true, and every capability that was there still is.

import (
	"strings"
	"testing"
)

const unsubTestURL = "https://platform.example.net/u/Zm9vYmFy-token_0123456789?src=run#frag"

// seedJobItemUnsub inserts a public.job_items row carrying unsubscribe_url (nil = NULL) and returns its id. The campaign is the
// user's id (seedJobItem's convention), so the one-active-campaign rule never gets in the way.
func (e *testEnv) seedJobItemUnsub(t *testing.T, userID, recipient string, url *string) string {
	t.Helper()
	var id string
	if err := e.admin.QueryRow(bgctx(),
		`INSERT INTO public.job_items (campaign_id, user_id, recipient_email, rendered_subject, rendered_body, unsubscribe_url, reply_to, status)
		 VALUES ($1, $1, $2, 'Subj', '<p>b</p>', $3, 'reply@ourdomain.com', 'pending') RETURNING id`,
		userID, recipient, url).Scan(&id); err != nil {
		t.Fatalf("seed job_item with unsubscribe_url: %v", err)
	}
	return id
}

func (e *testEnv) jobUnsubscribeURL(t *testing.T, jobID string) *string {
	t.Helper()
	var u *string
	if err := e.admin.QueryRow(bgctx(), `SELECT unsubscribe_url FROM send_managed.jobs WHERE id=$1`, jobID).Scan(&u); err != nil {
		t.Fatalf("read jobs.unsubscribe_url: %v", err)
	}
	return u
}

func (e *testEnv) jobCountForItem(t *testing.T, itemID string) int {
	t.Helper()
	var n int
	if err := e.admin.QueryRow(bgctx(), `SELECT count(*) FROM send_managed.jobs WHERE job_item_id=$1`, itemID).Scan(&n); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	return n
}

func TestRun_CopiesUnsubscribeURLVerbatim_AndNullStaysNull(t *testing.T) {
	e := newTestEnv(t, "unsubcopy")
	user := e.seedUser(t, "unsubcopy@example.com")

	// A link and a no-link item of the SAME campaign: the pair in one place, so neither "always copies" nor "never copies" passes.
	cases := []struct {
		name string
		url  *string
	}{
		{"a link with a query and a fragment", ptr(unsubTestURL)},
		{"absent (NULL)", nil},
		{"a link with percent escapes and separators", ptr("https://example.com/u/abc?x=%0d%0aBcc:a@b&y=(1);z=2,~")},
		{"absent again (NULL)", nil},
	}
	for i, c := range cases {
		item := e.seedJobItemUnsub(t, user, "unsubcopy"+strings.Repeat("x", i)+"@example.com", c.url)
		r := e.runItem(t, item, user).requireStatus(t, 202)
		got := e.jobUnsubscribeURL(t, r.str("job_id"))
		switch {
		case c.url == nil && got != nil:
			t.Fatalf("%s: jobs.unsubscribe_url = %q, want NULL (an absent link must stay absent: it means no header)", c.name, *got)
		case c.url != nil && (got == nil || *got != *c.url):
			t.Fatalf("%s: jobs.unsubscribe_url = %v, want %q verbatim", c.name, got, *c.url)
		}
	}
}

func TestRun_UnsubscribeURLIsBoundedAt2000Characters_AndTheCheckForbidsWhatAHeaderCannotCarry(t *testing.T) {
	e := newTestEnv(t, "unsubcheck")
	user := e.seedUser(t, "unsubcheck@example.com")

	// CONTROL first: exactly 2000 characters is accepted and stored whole.
	atLimit := "https://example.com/" + strings.Repeat("a", 2000-len("https://example.com/"))
	if len(atLimit) != 2000 {
		t.Fatalf("test setup: at-limit URL is %d characters, want 2000", len(atLimit))
	}
	okItem := e.seedJobItemUnsub(t, user, "unsub-atlimit@example.com", &atLimit)
	ok := e.runItem(t, okItem, user).requireStatus(t, 202)
	if got := e.jobUnsubscribeURL(t, ok.str("job_id")); got == nil || *got != atLimit {
		t.Fatalf("control: the 2000-character link was not stored whole")
	}

	refused := map[string]string{
		"2001 characters":           atLimit + "a",
		"a space":                   "https://example.com/a b",
		"a tab":                     "https://example.com/a\tb",
		"a line feed":               "https://example.com/a\nb",
		"a carriage return":         "https://example.com/a\rb",
		"CRLF and an injected line": "https://example.com/u\r\nBcc: victim@evil.example",
		"a control character 0x01":  "https://example.com/a\x01b",
		"a control character 0x1f":  "https://example.com/a\x1fb",
		"DEL":                       "https://example.com/a\x7fb",
		"a less-than sign":          "https://example.com/a<b",
		"a greater-than sign":       "https://example.com/a>b",
		"http, not https":           "http://example.com/u",
		"uppercase scheme":          "HTTPS://example.com/u",
		"no scheme":                 "example.com/u",
		"the scheme alone":          "https://",
		"leading space":             " https://example.com/u",
		"empty string":              "",
	}
	i := 0
	for name, in := range refused {
		i++
		url := in
		item := e.seedJobItemUnsub(t, user, "unsub-refused"+strings.Repeat("x", i)+"@example.com", &url)
		r := e.runItem(t, item, user)
		if r.status != 400 || r.errorCode() != "validation_failed" {
			t.Errorf("%s: status=%d code=%q, want 400 validation_failed; body=%s", name, r.status, r.errorCode(), r.raw)
			continue
		}
		if n := e.jobCountForItem(t, item); n != 0 {
			t.Errorf("%s: the refused run left %d job row(s) for the item, want 0", name, n)
			continue
		}
		// the refusal is not sticky: the same item runs once its link is fixed (so the refusal was the link and nothing else)
		if _, err := e.admin.Exec(bgctx(), `UPDATE public.job_items SET unsubscribe_url=$2 WHERE id=$1`, item, unsubTestURL); err != nil {
			t.Fatalf("%s: fix the link: %v", name, err)
		}
		fixed := e.runItem(t, item, user).requireStatus(t, 202)
		if got := e.jobUnsubscribeURL(t, fixed.str("job_id")); got == nil || *got != unsubTestURL {
			t.Errorf("%s: after the fix the job holds %v, want %q", name, got, unsubTestURL)
		}
	}
	if i != len(refused) {
		t.Fatalf("test setup: ran %d of %d refusal cases", i, len(refused))
	}
}

func TestDescribe_AdvertisesListUnsubscribe(t *testing.T) {
	e := newTestEnv(t, "unsubdescribe")
	r := e.do(t, "GET", "/v1/describe", nil).requireStatus(t, 200)
	caps, _ := r.body["capabilities"].(map[string]any)
	if caps["list_unsubscribe"] != true {
		t.Fatalf("capabilities.list_unsubscribe = %v, want true; capabilities=%v", caps["list_unsubscribe"], caps)
	}
	// the capabilities that were there are unchanged (additive-only)
	for key, want := range map[string]any{
		"single_send": true, "sequences": false, "reply_to_per_campaign": true,
		"open_tracking": false, "click_tracking": false, "content_variation": true,
		"plain_text_alternative": true, "campaign_pause_resume": true,
	} {
		if caps[key] != want {
			t.Fatalf("capabilities.%s = %v, want %v (an existing capability changed)", key, caps[key], want)
		}
	}
}
