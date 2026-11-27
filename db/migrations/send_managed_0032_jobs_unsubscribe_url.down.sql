-- send_managed_0032_jobs_unsubscribe_url.down.sql -- reverse send_managed_0032 (dev/CI only; prod is forward-only): drop the CHECK, then the column.
--
-- WHAT THIS DOWN DESTROYS. Every stored unsubscribe link: the column is dropped with its data. That loses nothing the platform needs:
-- public.job_items.unsubscribe_url (the platform's own column) still holds the link, and the older Control that a revert goes back to never names the
-- column, so a job that was not sent yet is sent without the two List-Unsubscribe headers (the body the platform rendered still carries its link).
-- This down belongs to a source revert: run alone against the new source, the claim queries (which name the column) would fail.

ALTER TABLE send_managed.jobs DROP CONSTRAINT IF EXISTS jobs_unsubscribe_url_check;
ALTER TABLE send_managed.jobs DROP COLUMN IF EXISTS unsubscribe_url;

DELETE FROM send_managed.schema_migrations WHERE version = '0032';
