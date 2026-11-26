#!/usr/bin/env bash
# phase15_item_cancelled.sh — POST /v1/run REFUSES an item the platform has marked cancelled, LIVE. Drives the running
# compose stack (real Control, real worker over real mTLS, real Postgres, real Mailpit as the SMTP sink), sourced by run.sh
# AFTER phase14_pause.sh and reusing phase3_send.sh's $DC / $PSQL / $PSQL1 / $PLTOK / $WORKER_UUID / ok / bad and its pool +
# account fixtures (default_shared_pool_id still points at the suite pool). NEVER mocks (CLAUDE.md Rule 3). It runs on the CI
# runner only. ADR-0018.
#
# THE PLATFORM'S WRITE. public.job_items belongs to the platform; when a job expires, is cancelled or fails before an item was
# submitted, the platform writes status = 'cancelled' on that row. In this stack the table is the dev fixture and its writer
# is the harness's superuser connection ($PSQL), so the platform's write is a direct UPDATE through it, observed back before
# anything is asserted about the module.
#
# WHAT ONLY THE WHOLE REAL PIPE CAN PROVE, each claim with its control, in ONE fresh tenant and ONE campaign:
#   1. THE REFUSAL. Two items of the campaign, one marked cancelled by that UPDATE. Running the marked one answers 409 with
#      the external code job_item_cancelled and the envelope's three fields; no send_managed.jobs row exists for it.
#   2. THE SINK HOLDS NOTHING FOR IT, NON-VACUOUSLY. The CONTROL item of the same campaign, run right after, is accepted
#      (202) and SENT: its recipient has exactly one message in the sink. After a window longer than the dispatch tick plus
#      the longest per-lane delay (both read from the live config) the marked item's recipient still has none, and the
#      campaign report counts one item, not two. A sink that could not receive, or a dispatcher that was not running,
#      would fail the control half; a refusal that created a job would fail the other.
#   3. ANOTHER TENANT'S VIEW. A second tenant running the marked item gets the plain 404 not_found (no "cancelled" in it),
#      the same answer as for an id that does not exist.
#   4. THE REPLAY WINS. The control item has already run; the platform now marks IT cancelled too. Running it again is the
#      idempotent replay (200, the same job, state sent), not a 409, and the sink still holds exactly ONE message for it.
#
# NOTE: sourced by run.sh (`set -euo pipefail`). Do not re-set shell options. Every command tolerates failure explicitly so
# `set -e` never kills the run mid-suite, and the stack is left exactly as it was found.

C15_API="http://localhost:8080"
C15_MAILPIT="http://localhost:8025"

c15_sink_count() { # $1=recipient address -> messages in the sink addressed to it
  local n
  n="$(curl -s "$C15_MAILPIT/api/v1/messages?limit=500" | grep -o "\"Address\":\"$1\"" | wc -l | tr -d ' ')" || true
  echo "${n:-0}"
}
c15_run() { # $1=item $2=tenant -> "<body>\n<http code>"
  curl -s -w '\n%{http_code}' -X POST "$C15_API/v1/run" -H "Authorization: Bearer $PLTOK" -H 'content-type: application/json' \
    -d "{\"job_item_id\":\"$1\",\"user_id\":\"$2\"}" || true
}
c15_body() { echo "$1" | head -1; }
c15_code() { echo "$1" | tail -1; }
c15_str() { echo "$1" | grep -oE "\"$2\":\"[A-Za-z0-9_.-]*\"" | head -1 | cut -d'"' -f4 || true; }
c15_jobs_for_item() { local v; v="$(PSQL "SELECT count(*) FROM send_managed.jobs WHERE job_item_id='$1'" || true)"; echo "${v:-x}"; }
c15_job_state() { PSQL "SELECT state FROM send_managed.jobs WHERE job_item_id='$1'" || true; }
c15_item_status() { PSQL "SELECT status FROM public.job_items WHERE id='$1'" || true; }
c15_sent() { [[ "$(c15_job_state "$1")" == "sent" ]]; }
c15_wait() { # $1=seconds $2..=command: poll once a second until the command succeeds
  local n="$1" _
  shift
  for _ in $(seq 1 "$n"); do
    if "$@"; then return 0; fi
    sleep 1
  done
  return 1
}

# --- the worker must be registered and active; the observation window is read from the live config ------------------------
c15_active=0
st=""
for _ in $(seq 1 60); do
  st="$(PSQL "SELECT status FROM send_managed.boxes WHERE id='${WORKER_UUID}'" || true)"
  [[ "$st" == "active" ]] && { c15_active=1; break; }
  sleep 1
done
[[ "$c15_active" == "1" ]] && ok "P15: the worker is registered and active before the cancelled-item suite starts" || bad "P15: the worker is not active (status: ${st:-?}) — the live cancelled-item suite cannot run"

# One dispatch tick to claim an item, plus the longest per-lane delay a lane can still be waiting out, plus margin for the SMTP
# exchange and the report: the time in which an item that HAD a job would certainly have been sent. Both numbers are the live dials.
C15_TICK_MS="$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='dispatch_tick_interval_ms'" || true)"
C15_DELAY_MAX="$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='send_delay_max_sec'" || true)"
C15_TICK_MS="${C15_TICK_MS:-1000}"; C15_DELAY_MAX="${C15_DELAY_MAX:-7}"
C15_WINDOW=$(( (C15_TICK_MS + 999) / 1000 + C15_DELAY_MAX + 8 ))
echo "  P15: observation window = dispatch tick ${C15_TICK_MS} ms + send_delay_max ${C15_DELAY_MAX} s + 8 s margin = ${C15_WINDOW} s (from the live config)"

# --- fixtures: two fresh tenants, one campaign of two items for the first -------------------------------------------------
C15_T="$(PSQL1 "SELECT gen_random_uuid()" || true)"
C15_T2="$(PSQL1 "SELECT gen_random_uuid()" || true)"
C15_CAMP="$(PSQL1 "SELECT gen_random_uuid()" || true)"
C15_TAG="$(PSQL1 "SELECT substr(md5(random()::text), 1, 10)" || true)"
PSQL "INSERT INTO public.users (id,email,is_active) VALUES ('$C15_T','p15-$C15_T@sender.local',true),('$C15_T2','p15-$C15_T2@sender.local',true) ON CONFLICT (id) DO NOTHING" >/dev/null || true
C15_RCPT_MARKED="p15m-${C15_TAG}@example.com"
C15_RCPT_CONTROL="p15c-${C15_TAG}@example.com"
c15_seed() { # $1=recipient -> prints the item id
  PSQL1 "INSERT INTO public.job_items (campaign_id,user_id,recipient_email,rendered_subject,rendered_body,reply_to,status) VALUES ('$C15_CAMP','$C15_T','$1','Cancelled-item suite','<p>p15</p>','reply@ourdomain.com','pending') RETURNING id" || true
}
C15_MARKED="$(c15_seed "$C15_RCPT_MARKED")"
C15_CONTROL="$(c15_seed "$C15_RCPT_CONTROL")"
[[ -n "$C15_MARKED" && -n "$C15_CONTROL" && "$C15_MARKED" != "$C15_CONTROL" ]] && ok "P15: seeded a campaign of two job_items for a fresh tenant" || bad "P15: could not seed the two items (marked='${C15_MARKED:-}' control='${C15_CONTROL:-}')"

# --- the platform's write: mark one item cancelled, and read it back ----------------------------------------------------
PSQL "UPDATE public.job_items SET status='cancelled' WHERE id='$C15_MARKED'" >/dev/null || true
[[ "$(c15_item_status "$C15_MARKED")" == "cancelled" && "$(c15_item_status "$C15_CONTROL")" == "pending" ]] \
  && ok "P15: the platform's UPDATE marked one item cancelled and left the other pending (observed back)" \
  || bad "P15: item statuses are '$(c15_item_status "$C15_MARKED")' / '$(c15_item_status "$C15_CONTROL")', want cancelled / pending"

# =====================================================================================================================
# 1. THE REFUSAL
# =====================================================================================================================
R1="$(c15_run "$C15_MARKED" "$C15_T")"
R1_BODY="$(c15_body "$R1")"
[[ "$(c15_code "$R1")" == "409" && "$(c15_str "$R1_BODY" code)" == "job_item_cancelled" ]] \
  && ok "P15 1: running the cancelled item answered 409 job_item_cancelled" \
  || bad "P15 1: running the cancelled item answered: $R1 (want 409 job_item_cancelled)"
echo "$R1_BODY" | grep -q '"request_id":"req_' && echo "$R1_BODY" | grep -q '"message":"' \
  && ok "P15 1: the refusal carries the envelope's message and request_id" || bad "P15 1: the refusal envelope lacks message or request_id: $R1_BODY"
[[ "$(c15_jobs_for_item "$C15_MARKED")" == "0" ]] && ok "P15 1: no send_managed.jobs row exists for the cancelled item" || bad "P15 1: $(c15_jobs_for_item "$C15_MARKED") job row(s) exist for the cancelled item"
[[ "$(c15_item_status "$C15_MARKED")" == "cancelled" ]] && ok "P15 1: the module did not touch the platform's row (status still cancelled)" || bad "P15 1: the item's status is now '$(c15_item_status "$C15_MARKED")'"

# =====================================================================================================================
# 2. THE CONTROL IS SENT, THE SINK HOLDS NOTHING FOR THE MARKED RECIPIENT
# =====================================================================================================================
R2="$(c15_run "$C15_CONTROL" "$C15_T")"
R2_BODY="$(c15_body "$R2")"
C15_CONTROL_JOB="$(c15_str "$R2_BODY" job_id)"
[[ "$(c15_code "$R2")" == "202" && -n "$C15_CONTROL_JOB" ]] && ok "P15 2: the control item of the same campaign was accepted (202)" || bad "P15 2: the control item answered: $R2 (want 202 with a job_id)"
if c15_wait 120 c15_sent "$C15_CONTROL"; then ok "P15 2: the control item was sent (job state sent)"; else bad "P15 2: the control item was not sent within 120 s (state: $(c15_job_state "$C15_CONTROL"))"; fi
sleep "$C15_WINDOW"
[[ "$(c15_sink_count "$C15_RCPT_CONTROL")" == "1" ]] && ok "P15 2: the sink holds exactly one message for the control recipient" || bad "P15 2: the sink holds $(c15_sink_count "$C15_RCPT_CONTROL") message(s) for the control recipient, want 1"
[[ "$(c15_sink_count "$C15_RCPT_MARKED")" == "0" ]] && ok "P15 2: after a ${C15_WINDOW} s window the sink holds nothing for the cancelled item's recipient" || bad "P15 2: the sink holds $(c15_sink_count "$C15_RCPT_MARKED") message(s) for the cancelled item's recipient"
[[ "$(c15_jobs_for_item "$C15_MARKED")" == "0" ]] && ok "P15 2: still no job row for the cancelled item after the window" || bad "P15 2: $(c15_jobs_for_item "$C15_MARKED") job row(s) for the cancelled item after the window"
REP="$(curl -s "$C15_API/v1/report?campaign_id=$C15_CAMP&user_id=$C15_T&page_size=200" -H "Authorization: Bearer $PLTOK" || true)"
CAMP_TOTAL="$(PSQL "SELECT count(*) FROM send_managed.jobs WHERE campaign_id='$C15_CAMP'" || true)"
[[ "$CAMP_TOTAL" == "1" ]] && echo "$REP" | grep -q '"is_complete":true' \
  && ok "P15 2: the campaign holds exactly one job (the control) and its report reads complete" \
  || bad "P15 2: campaign jobs=$CAMP_TOTAL (want 1); report: $(echo "$REP" | head -c 400)"
RJ="$(curl -s -o /dev/null -w '%{http_code}' "$C15_API/v1/report?job_item_id=$C15_MARKED&user_id=$C15_T" -H "Authorization: Bearer $PLTOK" || true)"
[[ "$RJ" == "404" ]] && ok "P15 2: the report of the cancelled item is a 404 (nothing was created to reflect)" || bad "P15 2: the report of the cancelled item answered $RJ, want 404"

# =====================================================================================================================
# 3. ANOTHER TENANT'S VIEW OF THE MARKED ITEM
# =====================================================================================================================
R3="$(c15_run "$C15_MARKED" "$C15_T2")"
R3_BODY="$(c15_body "$R3")"
UNKNOWN_ITEM="$(PSQL1 "SELECT gen_random_uuid()" || true)"
R3U="$(c15_run "$UNKNOWN_ITEM" "$C15_T2")"
[[ "$(c15_code "$R3")" == "404" && "$(c15_str "$R3_BODY" code)" == "not_found" ]] && ! echo "$R3_BODY" | grep -qi cancel \
  && ok "P15 3: another tenant running the cancelled item gets a plain 404 not_found (no mention of its state)" \
  || bad "P15 3: another tenant running the cancelled item answered: $R3"
[[ "$(c15_code "$R3U")" == "404" && "$(c15_str "$(c15_body "$R3U")" code)" == "not_found" ]] \
  && ok "P15 3: the same tenant running an id that does not exist gets the same 404 not_found" || bad "P15 3: an unknown id answered: $R3U"
[[ "$(c15_jobs_for_item "$C15_MARKED")" == "0" ]] && ok "P15 3: the other tenant's attempts created no job" || bad "P15 3: $(c15_jobs_for_item "$C15_MARKED") job row(s) for the cancelled item"

# =====================================================================================================================
# 4. THE REPLAY WINS: an item that already ran is marked afterwards, and running it again is still the replay
# =====================================================================================================================
PSQL "UPDATE public.job_items SET status='cancelled' WHERE id='$C15_CONTROL'" >/dev/null || true
[[ "$(c15_item_status "$C15_CONTROL")" == "cancelled" ]] && ok "P15 4: the platform marked the item that already ran" || bad "P15 4: the control item's status is '$(c15_item_status "$C15_CONTROL")', want cancelled"
R4="$(c15_run "$C15_CONTROL" "$C15_T")"
R4_BODY="$(c15_body "$R4")"
[[ "$(c15_code "$R4")" == "200" && "$(c15_str "$R4_BODY" job_id)" == "$C15_CONTROL_JOB" && "$(c15_str "$R4_BODY" state)" == "sent" ]] \
  && ok "P15 4: running the already-run item after the marker is the replay: 200, the same job, state sent" \
  || bad "P15 4: the replay answered: $R4 (want 200, job $C15_CONTROL_JOB, state sent)"
sleep 4
[[ "$(c15_sink_count "$C15_RCPT_CONTROL")" == "1" && "$(c15_jobs_for_item "$C15_CONTROL")" == "1" ]] \
  && ok "P15 4: the replay sent nothing: the sink still holds exactly one message for the control recipient and its item has one job" \
  || bad "P15 4: sink=$(c15_sink_count "$C15_RCPT_CONTROL") jobs=$(c15_jobs_for_item "$C15_CONTROL") after the replay, want 1 and 1"
