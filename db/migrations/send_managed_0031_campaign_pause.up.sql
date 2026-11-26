-- send_managed_0031_campaign_pause.up.sql -- PER-CAMPAIGN PAUSE AND RESUME (POST /v1/pause, POST /v1/resume).
--
-- Before this, the only levers over work that was already accepted were POST /v1/cancel (terminal, cannot be
-- undone) and the OPERATOR-wide dispatch rung (dispatch_mode / dispatch_enabled), which stops every tenant at
-- once. The platform needs the third thing: stop ONE campaign from being claimed, keep every item exactly where
-- it is, and let the same campaign continue later with nothing sent twice and nothing lost.
--
-- WHAT IS STORED, and why a table and not a column on send_managed.jobs.
--
--   send_managed.campaign_pauses   one row per PAUSED (campaign_id, user_id); the row's existence IS the pause.
--                                  Resume deletes it. The claim queries refuse a queued item whose campaign has
--                                  a row here.
--
-- A column on jobs ("paused_at", flagged on every row, as cancel_requested_at is) was rejected: the pause is a fact
-- about the CAMPAIGN, not about the items that happen to exist when it is made. An item the platform submits to a
-- paused campaign afterwards must be paused too, without a second write racing the INSERT of the new row; and
-- pausing a campaign of 100 000 items must not be an UPDATE of 100 000 rows (cancel has to be, because it is
-- terminal; pause is not). Every job keeps its state: nothing in send_managed.jobs changes, no job_events row is
-- written for an item, and an in-flight item finishes and reports exactly as it always did.
--
--   send_managed.campaign_events   the append-only audit of every pause / resume that CHANGED something, one row
--                                  per change, none for a no-op. job_events cannot carry this: its rows are
--                                  per-item state transitions (job_id NOT NULL, to_state NOT NULL) and a pause
--                                  changes no item's state; account_events is account-scoped. So a campaign-level
--                                  move gets its own sink, modelled exactly on account_events (send_managed_0014).
--
--   send_managed.fn_campaign_pause_lock_key(campaign, user)
--                                  the ONE definition of the advisory-lock key that serializes a pause / resume /
--                                  cancel-release (EXCLUSIVE) against an in-progress claim (SHARED). Both Go
--                                  packages call this function instead of re-typing the expression, so the two
--                                  sides of the lock cannot drift (platformapi and dispatch do not import each
--                                  other, OD-7).
--
-- WHY THE CLAIM RE-CHECKS AFTER IT CLAIMS. The claim statement refuses a paused campaign by an anti-join on
-- campaign_pauses, in the SAME statement that claims. That alone is not airtight under READ COMMITTED: a claim
-- statement that STARTED before a pause committed holds an older snapshot, cannot see the pause, and may still
-- lock and assign a row after the pause has returned 200. So the claim transaction ends with a second,
-- fresh-snapshot read taken AFTER it has acquired the shared advisory lock for each campaign it claimed from: if
-- the pause committed in the meantime the whole claim transaction is rolled back (nothing was claimed); if it did
-- not, the pause's exclusive lock waits for the claim to commit and the claim is simply an item that was already
-- in flight when the pause landed. Either way no claim commits after a pause has returned (ADR-0017).
--
-- ADDITIVE: two new tables, one new function, no existing object altered; an older Control binary never names
-- them and keeps working (it simply cannot pause). No config key: nothing here is a tunable.

-- ---- the pause state ----------------------------------------------------------------------------------
CREATE TABLE send_managed.campaign_pauses (
    campaign_id UUID        NOT NULL,
    user_id     UUID        NOT NULL,   -- the owning tenant: a campaign is scoped to it exactly as in cancel / report
    paused_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT campaign_pauses_pkey
        PRIMARY KEY (campaign_id, user_id),
    CONSTRAINT campaign_pauses_user_fk
        FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE
);

ALTER TABLE send_managed.campaign_pauses OWNER TO send_managed_owner;

COMMENT ON TABLE send_managed.campaign_pauses IS
    'One row per PAUSED campaign (POST /v1/pause inserts, POST /v1/resume deletes; POST /v1/cancel releases it). The claim queries (dispatch.go claimQuery, loop.go claimForUserQuery and snapshotActiveUsers, exhaustion.go failExhaustedJobs) refuse a queued item whose (campaign_id, user_id) has a row here, so a paused campaign''s UNCLAIMED items are never claimed while items already in flight finish and report as usual. Stored, so a restart of the Control or of a worker leaves the campaign paused. DISTINCT from the operator-wide dispatch rung (dispatch_mode) that the report calls dispatch_paused.';

-- Explicit least-privilege grants (ADR-0008: default privileges do not fire for a re-owned table). INSERT to pause,
-- DELETE to resume / release, SELECT for the claim anti-join and the report; never UPDATE (a pause is a row's
-- existence, nothing about it is edited). REVOKE ALL first so a deployment whose migration role IS the owner (where
-- default privileges would fire) ends in the same place.
REVOKE ALL ON send_managed.campaign_pauses FROM send_managed_app;
GRANT SELECT, INSERT, DELETE ON send_managed.campaign_pauses TO send_managed_app;

ALTER TABLE send_managed.campaign_pauses ENABLE ROW LEVEL SECURITY;
CREATE POLICY campaign_pauses_sender_module_rw ON send_managed.campaign_pauses
    FOR ALL TO send_managed_app USING (true) WITH CHECK (true);

-- ---- the audit sink -----------------------------------------------------------------------------------
-- Append-only, the account_events (0014) discipline: a BEFORE UPDATE reject-trigger, no BEFORE DELETE trigger (the
-- FK ON DELETE CASCADE from public.users must be able to clean a deleted tenant's rows), UPDATE and DELETE denied
-- to the app role by the missing grant. There is no ON DELETE SET NULL column here, so unlike account_events the
-- reject is unconditional.
CREATE TABLE send_managed.campaign_events (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    seq         BIGINT GENERATED ALWAYS AS IDENTITY,       -- table-wide order; per-campaign order is the filtered subsequence
    campaign_id UUID NOT NULL,
    user_id     UUID NOT NULL,
    actor       send_managed.event_actor NOT NULL,         -- reuses the existing enum (no enum change); 'system' for the platform API
    action      TEXT NOT NULL,
    request_id  TEXT,                                      -- the platform request that caused it (null for none)
    created_at  TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),

    CONSTRAINT campaign_events_user_fk
        FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE,
    -- Additive vocabulary: pause / resume are the two requests; released_by_cancel is the pause a cancel ends (a
    -- cancelled campaign is not paused: POST /v1/cancel deletes the row after it has flagged every live item).
    CONSTRAINT campaign_events_action_check
        CHECK (action IN ('pause', 'resume', 'released_by_cancel')),
    CONSTRAINT campaign_events_request_id_len_check
        CHECK (request_id IS NULL OR char_length(request_id) <= 200)
);

ALTER TABLE send_managed.campaign_events OWNER TO send_managed_owner;

CREATE INDEX campaign_events_campaign_user_seq_idx ON send_managed.campaign_events (campaign_id, user_id, seq);
CREATE INDEX campaign_events_user_id_created_at_idx ON send_managed.campaign_events (user_id, created_at);

COMMENT ON TABLE send_managed.campaign_events IS
    'Append-only audit of every campaign-level pause move that CHANGED something: pause (a row was inserted into campaign_pauses), resume (it was deleted by POST /v1/resume) and released_by_cancel (it was deleted by POST /v1/cancel). One row per change, written in the same transaction as the change; a no-op (a repeat pause, a resume of a campaign that is not paused) writes none. Never carries an item, a recipient or a credential.';

CREATE OR REPLACE FUNCTION send_managed.fn_campaign_events_reject_update()
RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'send_managed.campaign_events is append-only: UPDATE forbidden'
        USING HINT = 'Campaign audit events are immutable records',
              ERRCODE = 'integrity_constraint_violation';
END;
$$ LANGUAGE plpgsql;
ALTER FUNCTION send_managed.fn_campaign_events_reject_update() OWNER TO send_managed_owner;

CREATE TRIGGER trg_campaign_events_reject_update
    BEFORE UPDATE ON send_managed.campaign_events
    FOR EACH ROW
    EXECUTE FUNCTION send_managed.fn_campaign_events_reject_update();

REVOKE ALL ON send_managed.campaign_events FROM send_managed_app;
GRANT SELECT, INSERT ON send_managed.campaign_events TO send_managed_app;
-- The identity column's sequence: INSERT needs USAGE on it (0012 granted the sequences that existed THEN; the one
-- this table just created is new). Idempotent and additive, exactly as 0012 phrased it.
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA send_managed TO send_managed_app;

ALTER TABLE send_managed.campaign_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY campaign_events_sender_module_rw ON send_managed.campaign_events
    FOR ALL TO send_managed_app USING (true) WITH CHECK (true);

-- ---- the lock key -------------------------------------------------------------------------------------
-- hashtext() is the key family the registry already uses for the per-user campaign-start lock
-- (Docs/architecture.md#advisory-lock-key-registry): a dynamic, transaction-scoped key derived from the ids. A
-- 32-bit collision between two campaigns costs a brief extra serialization, never an incorrect answer. The
-- namespace prefix keeps it distinct from send_managed.campaign_start:<user_id>.
CREATE OR REPLACE FUNCTION send_managed.fn_campaign_pause_lock_key(p_campaign UUID, p_user UUID)
RETURNS BIGINT AS $$
    SELECT hashtext('send_managed.campaign_pause:' || p_campaign::text || ':' || p_user::text)::bigint
$$ LANGUAGE sql IMMUTABLE;
ALTER FUNCTION send_managed.fn_campaign_pause_lock_key(UUID, UUID) OWNER TO send_managed_owner;

INSERT INTO send_managed.schema_migrations (version) VALUES ('0031');
