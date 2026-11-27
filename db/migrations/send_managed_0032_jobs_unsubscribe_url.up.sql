-- send_managed_0032_jobs_unsubscribe_url.up.sql -- Phase 5 S4: THE PER-RECIPIENT UNSUBSCRIBE LINK, CARRIED INTO THE MESSAGE HEADERS.
--
-- The platform now gives every send a per-recipient unsubscribe link and writes it, as ONE MORE COLUMN of its own table, into
-- public.job_items.unsubscribe_url (a single https URL, or NULL). Mailbox providers require `List-Unsubscribe` and
-- `List-Unsubscribe-Post: List-Unsubscribe=One-Click` (RFC 8058) from a bulk sender, so this module has to put the link into the message
-- HEADERS, not only into the body the platform rendered. The two statements `POST /v1/run` runs against public.job_items (the read, J1, and the
-- INSERT ... SELECT that freezes the item into this table, J2) are unchanged in kind: J2 now also copies the new column, exactly as it copies
-- rendered_text (send_managed_0030). This migration adds the column J2 writes.
--
--   unsubscribe_url IS NULL        =>  the message carries neither header: exactly the message this module sent before this migration.
--   unsubscribe_url is an https URL =>  the dispatcher puts `List-Unsubscribe: <URL>` and `List-Unsubscribe-Post: List-Unsubscribe=One-Click`
--                                       on the push_job, each once (services/control/internal/dispatch/headers.go listUnsubscribeHeaders).
--
-- ADDITIVE: one nullable column with no default, so every existing row reads as ABSENT (no headers), and an older Control binary running against
-- this schema never names the column. The CHECK mirrors the platform's rule for the value (platform_0017: a single https URL of at most 2000
-- characters with no whitespace, control character, `<` or `>`) so that a value this module could not put into a header is refused at the front
-- door: an INSERT that violates it fails 23514, which POST /v1/run answers as 400 validation_failed (the existing job_item_invalid path) and
-- writes nothing. The header builder in the Control refuses the same characters again (defence in depth: the CHECK is one line of defence, the
-- builder the other), and it is stricter about what a header LINE can carry (ASCII only, 998 octets per line, RFC 5322 section 2.1.1).
--
-- THE REGEX IS WRITTEN WITH `+` AND A LENGTH TERM, NOT `{1,1992}`: PostgreSQL's regular expressions refuse a repetition count above 255
-- ("invalid repetition count(s)"), so the platform's `{1,N}` form cannot be written here verbatim. `https://` is 8 characters and the platform's
-- bound is 2000 characters in all, so `char_length(...) <= 2000` plus a non-empty remainder is the same set of values.
--
-- As in send_managed_0030 the predicate says IS NULL explicitly, so a NULL is accepted by name and never by accident of three-valued logic.
-- `[[:cntrl:]]` is evaluated per character under the database's ctype; the ASCII controls (0x01-0x1F, 0x7F) are controls in every ctype, which
-- is what the migration test drives.

ALTER TABLE send_managed.jobs
    ADD COLUMN unsubscribe_url TEXT,
    ADD CONSTRAINT jobs_unsubscribe_url_check
        CHECK (
            unsubscribe_url IS NULL
            OR (
                char_length(unsubscribe_url) <= 2000
                AND unsubscribe_url ~ '^https://[^[:space:]<>]+$'
                AND unsubscribe_url !~ '[[:cntrl:]]'
            )
        );

COMMENT ON COLUMN send_managed.jobs.unsubscribe_url IS
    'Per-recipient unsubscribe link, frozen at run from public.job_items.unsubscribe_url (NULL when the platform wrote none). NULL: the message carries no List-Unsubscribe header, exactly as before. Otherwise a single https URL (at most 2000 characters; no whitespace, control character, < or >; jobs_unsubscribe_url_check) which the dispatcher turns into `List-Unsubscribe: <URL>` plus `List-Unsubscribe-Post: List-Unsubscribe=One-Click` (RFC 8058), once each.';

INSERT INTO send_managed.schema_migrations (version) VALUES ('0032');
