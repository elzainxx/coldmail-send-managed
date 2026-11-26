-- send_managed_0031_campaign_pause.down.sql -- reverse send_managed_0031 (dev/CI only; prod is forward-only).
-- Removes, in dependency order: the lock-key function, the audit sink (its trigger, its function, then the table
-- with its policy and indexes) and the pause table. Nothing else is touched: no job row, no config row, no enum.
--
-- WHAT THIS DOWN DESTROYS. Every stored pause (so a campaign that was paused is simply running again the moment the
-- Control that no longer knows about pauses starts) and the whole campaign audit trail. Both are the point of a
-- down. The platform keeps its own record of what it asked for, and no job state depends on either table.
--
-- WHAT THIS DOWN CANNOT DO. The Go side NAMES both tables and the function (the claim queries anti-join
-- campaign_pauses, the claim transaction takes the advisory lock through fn_campaign_pause_lock_key, the report
-- reads campaign_pauses), so running this WITHOUT reverting the Go source leaves a Control that cannot claim a
-- single job -- the same deliberate, loud coupling as send_managed_0028/0030's downs. This down belongs to a source
-- revert, not to a standalone `psql -f`.

DROP FUNCTION IF EXISTS send_managed.fn_campaign_pause_lock_key(UUID, UUID);

DROP POLICY IF EXISTS campaign_events_sender_module_rw ON send_managed.campaign_events;
DROP TRIGGER IF EXISTS trg_campaign_events_reject_update ON send_managed.campaign_events;
DROP FUNCTION IF EXISTS send_managed.fn_campaign_events_reject_update();
DROP TABLE IF EXISTS send_managed.campaign_events;

DROP POLICY IF EXISTS campaign_pauses_sender_module_rw ON send_managed.campaign_pauses;
DROP TABLE IF EXISTS send_managed.campaign_pauses;

DELETE FROM send_managed.schema_migrations WHERE version = '0031';
