package main

// campaign_pause_probe_test.go — the lifecycle test's helpers for send_managed_0031 (per-campaign pause and
// resume: send_managed.campaign_pauses, send_managed.campaign_events and fn_campaign_pause_lock_key). Real
// Postgres, never a mock (CLAUDE.md Rule 3). Anti-vacuity for every object, and the constraints are DRIVEN (a
// rolled-back transaction on the admin connection, each refusal under a savepoint) rather than read back with
// pg_get_constraintdef, which would assert the migration's own SQL against itself.

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func tableExists(t *testing.T, c *pgx.Conn, name string) bool {
	t.Helper()
	var ok bool
	if err := c.QueryRow(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM pg_tables WHERE schemaname='send_managed' AND tablename=$1)`, name).Scan(&ok); err != nil {
		t.Fatalf("table exists lookup %q: %v", name, err)
	}
	return ok
}

// assertCampaignPauseMigration is the "after Up" half for 0031.
func assertCampaignPauseMigration(t *testing.T, c *pgx.Conn) {
	t.Helper()
	ctx := context.Background()

	// The objects exist and are owned by the schema owner (so the app role holds only what is granted).
	for _, tbl := range []string{"campaign_pauses", "campaign_events"} {
		if !tableExists(t, c, tbl) {
			t.Fatalf("after Up: send_managed.%s missing (send_managed_0031 not applied)", tbl)
		}
		assertTableOwner(t, c, "send_managed", tbl, "send_managed_owner")
	}
	for _, fn := range []string{"fn_campaign_pause_lock_key", "fn_campaign_events_reject_update"} {
		if !functionExists(t, c, fn) {
			t.Fatalf("after Up: send_managed.%s missing (send_managed_0031 not applied)", fn)
		}
	}
	if !triggerExists(t, c, "trg_campaign_events_reject_update") {
		t.Fatal("after Up: trg_campaign_events_reject_update missing — the audit sink would be mutable")
	}

	// Least privilege for the app role: a pause is a row's existence (INSERT/DELETE/SELECT, never UPDATE) and the
	// audit sink is append-only (INSERT/SELECT). Asked of the catalog for the role itself, not of the migration text.
	for _, tc := range []struct {
		table, priv string
		want        bool
	}{
		{"campaign_pauses", "SELECT", true}, {"campaign_pauses", "INSERT", true}, {"campaign_pauses", "DELETE", true}, {"campaign_pauses", "UPDATE", false},
		{"campaign_events", "SELECT", true}, {"campaign_events", "INSERT", true}, {"campaign_events", "UPDATE", false}, {"campaign_events", "DELETE", false},
	} {
		var got bool
		if err := c.QueryRow(ctx, `SELECT has_table_privilege('send_managed_app', $1, $2)`, "send_managed."+tc.table, tc.priv).Scan(&got); err != nil {
			t.Fatalf("privilege lookup %s %s: %v", tc.table, tc.priv, err)
		}
		if got != tc.want {
			t.Fatalf("after Up: send_managed_app %s on send_managed.%s = %v, want %v", tc.priv, tc.table, got, tc.want)
		}
	}

	// The lock key: deterministic, and different for a different (campaign, user) pair. The two Go packages call this
	// function instead of re-typing the expression, so this is the one place its behaviour is pinned.
	var same, differs bool
	if err := c.QueryRow(ctx,
		`SELECT send_managed.fn_campaign_pause_lock_key(a, b) = send_managed.fn_campaign_pause_lock_key(a, b),
		        send_managed.fn_campaign_pause_lock_key(a, b) <> send_managed.fn_campaign_pause_lock_key(b, a)
		   FROM (SELECT '11111111-1111-1111-1111-111111111111'::uuid AS a, '22222222-2222-2222-2222-222222222222'::uuid AS b) s`).Scan(&same, &differs); err != nil {
		t.Fatalf("lock key probe: %v", err)
	}
	if !same || !differs {
		t.Fatalf("fn_campaign_pause_lock_key: deterministic=%v distinguishes-argument-order=%v, want true/true", same, differs)
	}

	// Drive the constraints in ONE rolled-back transaction so the lifecycle database is unchanged.
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatalf("begin campaign-pause probe: %v", err)
	}
	defer tx.Rollback(ctx)
	var u1, u2, campaign string
	for _, p := range []struct {
		email string
		dst   *string
	}{{"pause-probe-1@sender.local", &u1}, {"pause-probe-2@sender.local", &u2}} {
		if err := tx.QueryRow(ctx, `INSERT INTO public.users (email, is_active) VALUES ($1, true) RETURNING id::text`, p.email).Scan(p.dst); err != nil {
			t.Fatalf("campaign-pause probe: seed user: %v", err)
		}
	}
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&campaign); err != nil {
		t.Fatalf("campaign-pause probe: campaign id: %v", err)
	}
	// refuses runs one statement under a savepoint and returns its error text ("" when it succeeded).
	refuses := func(sql string, args ...any) string {
		if _, err := tx.Exec(ctx, `SAVEPOINT probe_sp`); err != nil {
			t.Fatalf("savepoint: %v", err)
		}
		_, execErr := tx.Exec(ctx, sql, args...)
		if execErr != nil {
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT probe_sp`); err != nil {
				t.Fatalf("rollback to savepoint: %v", err)
			}
			return execErr.Error()
		}
		if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT probe_sp`); err != nil {
			t.Fatalf("release savepoint: %v", err)
		}
		return ""
	}
	mustOK := func(what, sql string, args ...any) {
		if msg := refuses(sql, args...); msg != "" {
			t.Fatalf("after Up: %s was refused: %s", what, msg)
		}
	}

	// campaign_pauses: one row per (campaign, user); the same campaign id for another tenant is a different row.
	mustOK("a pause row", `INSERT INTO send_managed.campaign_pauses (campaign_id, user_id) VALUES ($1, $2)`, campaign, u1)
	if msg := refuses(`INSERT INTO send_managed.campaign_pauses (campaign_id, user_id) VALUES ($1, $2)`, campaign, u1); !strings.Contains(msg, "campaign_pauses_pkey") {
		t.Fatalf("after Up: a second pause row for the SAME (campaign, user) was not refused by the primary key: %q", msg)
	}
	mustOK("a pause row for the same campaign id under ANOTHER tenant (a campaign id is scoped to its tenant)", `INSERT INTO send_managed.campaign_pauses (campaign_id, user_id) VALUES ($1, $2)`, campaign, u2)
	if msg := refuses(`INSERT INTO send_managed.campaign_pauses (campaign_id, user_id) VALUES ($1, gen_random_uuid())`, campaign); !strings.Contains(msg, "campaign_pauses_user_fk") {
		t.Fatalf("after Up: a pause row for a user that does not exist was not refused by the foreign key: %q", msg)
	}

	// campaign_events: the vocabulary is closed, a request id is bounded, and the table is append-only.
	for _, action := range []string{"pause", "resume", "released_by_cancel"} {
		mustOK("an event with action "+action, `INSERT INTO send_managed.campaign_events (campaign_id, user_id, actor, action, request_id) VALUES ($1, $2, 'system', $3, 'req_probe')`, campaign, u1, action)
	}
	if msg := refuses(`INSERT INTO send_managed.campaign_events (campaign_id, user_id, actor, action) VALUES ($1, $2, 'system', 'explode')`, campaign, u1); !strings.Contains(msg, "campaign_events_action_check") {
		t.Fatalf("after Up: an event with an action outside the vocabulary was not refused by its CHECK: %q", msg)
	}
	if msg := refuses(`INSERT INTO send_managed.campaign_events (campaign_id, user_id, actor, action, request_id) VALUES ($1, $2, 'system', 'pause', repeat('x', 201))`, campaign, u1); !strings.Contains(msg, "campaign_events_request_id_len_check") {
		t.Fatalf("after Up: an over-long request id was not refused by its CHECK: %q", msg)
	}
	// Append-only, driven as the admin connection on purpose: a superuser bypasses privileges, so a refusal seen
	// here is the TRIGGER, not a missing grant. The paired control is the INSERT above (the table is writable).
	if msg := refuses(`UPDATE send_managed.campaign_events SET action = 'resume' WHERE campaign_id = $1`, campaign); !strings.Contains(msg, "append-only") {
		t.Fatalf("after Up: an UPDATE of campaign_events was not refused by the append-only trigger: %q", msg)
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM send_managed.campaign_events WHERE campaign_id = $1`, campaign).Scan(&n); err != nil || n != 3 {
		t.Fatalf("after Up: %d campaign_events rows for the probe campaign (err %v), want the 3 inserted", n, err)
	}
	// The FK cascade must still be able to clean a deleted tenant: there is deliberately NO BEFORE DELETE trigger.
	mustOK("deleting a tenant (cascade into campaign_pauses and campaign_events)", `DELETE FROM public.users WHERE id = $1`, u1)
	if err := tx.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM send_managed.campaign_pauses WHERE user_id = $1) + (SELECT count(*) FROM send_managed.campaign_events WHERE user_id = $1)`, u1).Scan(&n); err != nil || n != 0 {
		t.Fatalf("after Up: %d pause/event rows survived the deletion of their tenant (err %v), want 0", n, err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM send_managed.campaign_pauses WHERE user_id = $1`, u2).Scan(&n); err != nil || n != 1 {
		t.Fatalf("after Up: the OTHER tenant's pause row was affected by the cascade (%d rows, err %v), want 1", n, err)
	}
}

// assertCampaignPauseDown is the "after Down 0031" half: everything 0031 created is gone, and nothing it did not
// create was touched (the jobs columns the cancel and text-part migrations added are still there).
func assertCampaignPauseDown(t *testing.T, c *pgx.Conn) {
	t.Helper()
	for _, tbl := range []string{"campaign_pauses", "campaign_events"} {
		if tableExists(t, c, tbl) {
			t.Fatalf("after Down 0031: send_managed.%s is still present (down did not drop it)", tbl)
		}
	}
	for _, fn := range []string{"fn_campaign_pause_lock_key", "fn_campaign_events_reject_update"} {
		if functionExists(t, c, fn) {
			t.Fatalf("after Down 0031: send_managed.%s is still present (down did not drop it)", fn)
		}
	}
	if triggerExists(t, c, "trg_campaign_events_reject_update") {
		t.Fatal("after Down 0031: trg_campaign_events_reject_update is still present")
	}
	for _, col := range []string{"cancel_requested_at", "rendered_text", "attempt_token"} {
		if !columnExists(t, c, "jobs", col) {
			t.Fatalf("after Down 0031: send_managed.jobs.%s is GONE — 0031's down must remove exactly its own objects and touch no job column", col)
		}
	}
}
