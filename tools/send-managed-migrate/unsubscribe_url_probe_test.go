package main

// unsubscribe_url_probe_test.go — the lifecycle test's helpers for send_managed_0032 (the nullable send_managed.jobs.unsubscribe_url
// column and its CHECK, Phase 5 S4, ADR-0019), plus the pre-flight's third required column. Real Postgres, never a mock (CLAUDE.md
// Rule 3).

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// assertListUnsubscribeMigration is the "after Up" half for 0032. Anti-vacuity for the column, and it DRIVES the CHECK rather than
// reading its definition back (a pg_get_constraintdef match would assert the migration's SQL against itself): every case is one
// INSERT into send_managed.jobs inside ONE rolled-back transaction, each behind a savepoint. The ACCEPTED cases are the paired
// controls of the REFUSED ones: NULL, an ordinary URL, a URL with the usual separators, and exactly 2000 characters are accepted,
// so a refusal below is the character or the limit and not "the constraint rejects everything".
func assertListUnsubscribeMigration(t *testing.T, c *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	// the column exists, is TEXT, nullable, with NO default (so every existing row reads as absent: no header)
	var dataType, nullable string
	var dflt *string
	if err := c.QueryRow(ctx,
		`SELECT data_type, is_nullable, column_default FROM information_schema.columns
		  WHERE table_schema='send_managed' AND table_name='jobs' AND column_name='unsubscribe_url'`).Scan(&dataType, &nullable, &dflt); err != nil {
		t.Fatalf("after Up: send_managed.jobs.unsubscribe_url missing (send_managed_0032 not applied): %v", err)
	}
	if dataType != "text" || nullable != "YES" || dflt != nil {
		t.Fatalf("after Up: jobs.unsubscribe_url is %s nullable=%s default=%v, want text / YES / no default", dataType, nullable, dflt)
	}

	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatalf("begin unsubscribe_url probe: %v", err)
	}
	defer tx.Rollback(ctx)
	var userID string
	if err := tx.QueryRow(ctx, `INSERT INTO public.users (email, is_active) VALUES ('unsubscribe-url-probe@sender.local', true) RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("unsubscribe_url probe: seed user: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('send_managed.actor','system',true)`); err != nil {
		t.Fatalf("unsubscribe_url probe: set actor: %v", err)
	}
	n := 0
	insert := func(url *string) error {
		n++
		label := "unsub-probe-" + strings.Repeat("x", n)
		var itemID string
		if err := tx.QueryRow(ctx,
			`INSERT INTO public.job_items (campaign_id, user_id, recipient_email, rendered_subject, rendered_body, status)
			 VALUES ($1,$1,$2,'S','<p>b</p>','pending') RETURNING id`, userID, label+"@example.com").Scan(&itemID); err != nil {
			t.Fatalf("unsubscribe_url probe: seed job_item %d: %v", n, err)
		}
		if _, err := tx.Exec(ctx, `SAVEPOINT sp`); err != nil {
			t.Fatalf("savepoint: %v", err)
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO send_managed.jobs (job_item_id, campaign_id, user_id, recipient_email, rendered_subject, rendered_body, unsubscribe_url, state, next_attempt_at)
			 VALUES ($1,$2,$2,$3,'S','<p>b</p>',$4,'queued',NOW())`, itemID, userID, label+"@example.com", url)
		if err != nil {
			_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp`)
			return err
		}
		_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp`)
		return nil
	}
	s := func(v string) *string { return &v }

	atLimit := "https://example.com/" + strings.Repeat("a", 2000-len("https://example.com/"))
	for name, url := range map[string]*string{
		"NULL":                    nil,
		"an ordinary URL":         s("https://platform.example.net/u/Zm9vYmFy-token_0123456789"),
		"the usual separators":    s("https://example.com/u?a=1&b=2;c=3,d=(4)~5#frag"),
		"a percent-encoded CRLF":  s("https://example.com/u?x=%0d%0aBcc:a@b"),
		"exactly 2000 characters": &atLimit,
	} {
		if err := insert(url); err != nil {
			t.Fatalf("after Up: a job with unsubscribe_url = %s was refused: %v — the CHECK is tighter than documented", name, err)
		}
	}
	for name, url := range map[string]string{
		"2001 characters":           atLimit + "a",
		"http, not https":           "http://example.com/u",
		"an uppercase scheme":       "HTTPS://example.com/u",
		"no scheme":                 "example.com/u",
		"the scheme alone":          "https://",
		"the empty string":          "",
		"a leading space":           " https://example.com/u",
		"a space":                   "https://example.com/a b",
		"a tab":                     "https://example.com/a\tb",
		"a line feed":               "https://example.com/a\nb",
		"a carriage return":         "https://example.com/a\rb",
		"CRLF and an injected line": "https://example.com/u\r\nBcc: a@b",
		"a control character 0x01":  "https://example.com/a\x01b",
		"a control character 0x1f":  "https://example.com/a\x1fb",
		"DEL":                       "https://example.com/a\x7fb",
		"a less-than sign":          "https://example.com/a<b",
		"a greater-than sign":       "https://example.com/a>b",
	} {
		u := url
		err := insert(&u)
		if err == nil {
			t.Fatalf("after Up: a job with unsubscribe_url %q (%s) was ACCEPTED — jobs_unsubscribe_url_check is not enforcing the documented rule", url, name)
		}
		if !strings.Contains(err.Error(), "jobs_unsubscribe_url_check") {
			t.Fatalf("after Up: the insert with unsubscribe_url %q (%s) failed for the wrong reason (want jobs_unsubscribe_url_check): %v", url, name, err)
		}
	}
}

// assertListUnsubscribeDown is the "after Down 0032" half: the column and its CHECK are gone, and the neighbouring 0030 column
// (rendered_text) is NOT swept up with them.
func assertListUnsubscribeDown(t *testing.T, c *pgx.Conn) {
	t.Helper()
	if columnExists(t, c, "jobs", "unsubscribe_url") {
		t.Fatal("after Down 0032: send_managed.jobs.unsubscribe_url is still present (down did not drop it)")
	}
	if def := constraintDef(t, c, "jobs", "jobs_unsubscribe_url_check"); def != "" {
		t.Fatalf("after Down 0032: jobs_unsubscribe_url_check is still present: %s", def)
	}
	if !columnExists(t, c, "jobs", "rendered_text") {
		t.Fatal("after Down 0032: send_managed.jobs.rendered_text is GONE — 0032's down must remove exactly its own column")
	}
}

// TestPreflight_RequiresUnsubscribeURL: the pre-flight refuses a public.job_items that has no unsubscribe_url column, NAMING it,
// and accepts the same table once the column exists. A platform that was not migrated first (platform_0017) would otherwise make
// every POST /v1/run answer 500, because the statement that freezes the item names the column. Its own scratch database, so the
// lifecycle database is untouched. The fixture HAS rendered_text and status, so the refusal can only be about unsubscribe_url; the
// second half (the SAME script passing once the column is there) is the paired control, so the first cannot be "the script always
// fails".
func TestPreflight_RequiresUnsubscribeURL(t *testing.T) {
	dsn := testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	base, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	sqlBytes, err := os.ReadFile(preflightPathForTest())
	if err != nil {
		t.Fatalf("read preflight: %v", err)
	}
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer admin.Close(context.Background())
	const scratch = "send_managed_preflight_unsub_probe"
	mustExec(t, admin, "DROP DATABASE IF EXISTS "+scratch)
	mustExec(t, admin, "CREATE DATABASE "+scratch)
	defer func() {
		c, cerr := pgx.Connect(context.Background(), dsn)
		if cerr == nil {
			_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+scratch)
			c.Close(context.Background())
		}
	}()
	cfg := base.Copy()
	cfg.Database = scratch
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect scratch: %v", err)
	}
	defer conn.Close(context.Background())

	mustExec(t, conn, `CREATE TABLE public.users(id uuid primary key default gen_random_uuid(), email text, is_active boolean default true, created_at timestamptz default now())`)
	mustExec(t, conn, `CREATE TABLE public.job_items(id uuid primary key default gen_random_uuid(), campaign_id uuid, user_id uuid, recipient_email text, rendered_subject text, rendered_body text, rendered_text text, reply_to text, status text, created_at timestamptz default now())`)

	_, err = conn.Exec(ctx, string(sqlBytes))
	if err == nil {
		t.Fatal("the pre-flight ACCEPTED a public.job_items without unsubscribe_url — a platform that was not migrated first would make every POST /v1/run answer 500")
	}
	if !strings.Contains(err.Error(), "unsubscribe_url") {
		t.Fatalf("the pre-flight refused for the wrong reason (it must name unsubscribe_url): %v", err)
	}

	mustExec(t, conn, `ALTER TABLE public.job_items ADD COLUMN unsubscribe_url text`)
	if _, err := conn.Exec(ctx, string(sqlBytes)); err != nil {
		t.Fatalf("control: the pre-flight REFUSED a public.job_items that has unsubscribe_url: %v", err)
	}
}
