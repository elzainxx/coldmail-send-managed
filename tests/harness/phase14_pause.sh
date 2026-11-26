#!/usr/bin/env bash
# phase14_pause.sh — POST /v1/pause and POST /v1/resume, LIVE. Drives the running compose stack (real Control, real
# worker over real mTLS, real Postgres, real Mailpit as the SMTP sink), sourced by run.sh AFTER phase13_reconnect.sh and
# reusing phase3_send.sh's $DC / $PSQL / $PSQL1 / $PLTOK / $WORKER_UUID / ok / bad and its pool + account fixtures
# (default_shared_pool_id still points at the suite pool). NEVER mocks (CLAUDE.md Rule 3). It runs on the CI runner only.
#
# WHAT ONLY THE WHOLE REAL PIPE CAN PROVE, and how each claim is made non-vacuous. Four scenarios, each a fresh tenant
# with its own campaign, so nothing earlier in the run (a stranded job, a pacing timer) can perturb them:
#
#   A. PAUSE WHILE RUNNING, with the PAIRED CONTROL. A campaign of 12 is run and, once some items are sent and others are
#      still unclaimed, paused. The in-flight items finish (the sink then holds exactly one message per sent item, which the
#      suite asserts). Then, for a window LONGER THAN the dispatch tick plus the longest per-lane send delay plus margin
#      (all read from the live config, never written here as a number), the sink's count for this campaign, its item states
#      and its job_events do not move at all. The window is what shows the pause, and a second tenant's campaign of the same
#      size, run UNPAUSED while the first is held, is the control in the SAME window: the sink's count for IT rises while
#      the paused one stands still, and it finishes with the same totals. A repeat pause mid-window changes nothing and
#      writes no second event. The resume then finishes the campaign: every recipient's sink count is exactly 1 (sink per
#      recipient == 1), the report's totals equal the control's, and campaign_events says exactly pause, resume.
#   B. (inside A) idempotency, and a pause/resume of a finished campaign being a no-op.
#   C. RESTART WHILE PAUSED. A campaign of 8 is paused with items still unclaimed, then the Control is STOPPED AND STARTED
#      (the container's StartedAt must change: a restart that did not happen proves nothing) and the worker is restarted
#      too. The campaign is still paused: the pause row is still there, the report says paused:true, and for a window the
#      sink and the item states do not move. A second tenant's small campaign, submitted AFTER the restart, is the control
#      in that window: the restarted Control and worker are alive and send it. The resume then finishes C with every
#      recipient delivered exactly once.
#   D. CANCEL OF A PAUSED CAMPAIGN. Paused with items unclaimed, then cancelled: the unclaimed items become cancelled, the
#      pause is released (one released_by_cancel event), the campaign reads complete and not paused, the sink does not move,
#      and a later pause or resume of it is a no-op that never un-cancels anything.
#
# Total time is a few minutes, almost all of it the per-lane send delay (3-7 s) the dispatcher inserts between one
# tenant's sends, the three observation windows and the two restarts. No long sleeps sit between a pause and the
# assertions that depend on it other than the windows themselves.
#
# NOTE: sourced by run.sh (`set -euo pipefail`). Do not re-set shell options. Every command tolerates failure
# explicitly so `set -e` never kills the run mid-suite, and the Control and the worker are ALWAYS left running.

C14_API="http://localhost:8080"
C14_MAILPIT="http://localhost:8025"
C14_N_A=12   # campaign A and its control B
C14_N_C=8    # the restart campaign
C14_N_C2=4   # the restart campaign's control
C14_N_D=8    # the cancel campaign

# --- helpers ----------------------------------------------------------------------------------------------------------
c14_sink_all() { curl -s "$C14_MAILPIT/api/v1/messages?limit=500" || true; }
# Messages in the sink addressed to a scenario's recipients (<prefix>-<n>@example.com), counted by RECIPIENT and not by the
# mailbox total: an earlier suite's job can legitimately still be draining into the same sink.
c14_sink_count() { # $1=prefix
  local n
  n="$(c14_sink_all | grep -o "\"Address\":\"$1-[0-9]*@example.com\"" | wc -l | tr -d ' ')" || true
  echo "${n:-0}"
}
c14_recipients_not_once() { # $1=prefix $2=N -> how many of the N recipients do NOT have exactly one message
  local all bad=0 i n
  all="$(c14_sink_all)"
  for i in $(seq 1 "$2"); do
    n="$(echo "$all" | grep -o "\"Address\":\"$1-$i@example.com\"" | wc -l | tr -d ' ')" || true
    [[ "${n:-0}" == "1" ]] || bad=$((bad + 1))
  done
  echo "$bad"
}
c14_n() { local v; v="$(PSQL "SELECT count(*) FROM send_managed.jobs WHERE campaign_id='$1' AND state='$2'" || true)"; echo "${v:-0}"; }
c14_inflight() { local v; v="$(PSQL "SELECT count(*) FROM send_managed.jobs WHERE campaign_id='$1' AND state IN ('assigned','sending')" || true)"; echo "${v:-0}"; }
c14_states() { PSQL "SELECT COALESCE(string_agg(state::text||'='||n::text, ' ' ORDER BY state::text), '') FROM (SELECT state, count(*) n FROM send_managed.jobs WHERE campaign_id='$1' GROUP BY state) s" || true; }
c14_job_events() { local v; v="$(PSQL "SELECT count(*) FROM send_managed.job_events e JOIN send_managed.jobs j ON j.id=e.job_id WHERE j.campaign_id='$1'" || true)"; echo "${v:-0}"; }
c14_cevents() { PSQL "SELECT COALESCE(string_agg(action, ',' ORDER BY seq), '') FROM send_managed.campaign_events WHERE campaign_id='$1'" || true; }
c14_pause_rows() { local v; v="$(PSQL "SELECT count(*) FROM send_managed.campaign_pauses WHERE campaign_id='$1'" || true)"; echo "${v:-0}"; }
c14_twice_sent() { local v; v="$(PSQL "SELECT count(*) FROM (SELECT j.id FROM send_managed.jobs j LEFT JOIN send_managed.job_events e ON e.job_id=j.id AND e.to_state='sent' WHERE j.campaign_id='$1' GROUP BY j.id HAVING count(e.id) <> 1) x" || true)"; echo "${v:-1}"; }
c14_logs_not_once() { local v; v="$(PSQL "SELECT count(*) FROM (SELECT j.id FROM send_managed.jobs j LEFT JOIN send_managed.send_logs s ON s.job_id=j.id AND s.smtp_response LIKE '2%' WHERE j.campaign_id='$1' GROUP BY j.id HAVING count(s.id) <> 1) x" || true)"; echo "${v:-1}"; }

c14_post() { # $1=route $2=campaign $3=tenant -> "<body>\n<http code>"
  curl -s -w '\n%{http_code}' -X POST "$C14_API$1" -H "Authorization: Bearer $PLTOK" -H 'content-type: application/json' \
    -d "{\"campaign_id\":\"$2\",\"user_id\":\"$3\"}" || true
}
c14_body() { echo "$1" | head -1; }
c14_code() { echo "$1" | tail -1; }
c14_bool() { echo "$1" | grep -oE "\"$2\":(true|false)" | head -1 | cut -d: -f2 || true; }
c14_int() { echo "$1" | grep -oE "\"$2\":[0-9]+" | head -1 | cut -d: -f2 || true; }
c14_str() { echo "$1" | grep -oE "\"$2\":\"[a-z_]*\"" | head -1 | cut -d'"' -f4 || true; }
c14_report() { curl -s "$C14_API/v1/report?campaign_id=$1&user_id=$2&page_size=200" -H "Authorization: Bearer $PLTOK" || true; }
c14_totals() { echo "$1" | grep -oE '"totals":\{[^}]*\}' | head -1 || true; }

c14_tenant() { # prints a fresh tenant id after creating its user
  local t
  t="$(PSQL1 "SELECT gen_random_uuid()" || true)"
  PSQL "INSERT INTO public.users (id,email,is_active) VALUES ('$t','p14-$t@sender.local',true) ON CONFLICT (id) DO NOTHING" >/dev/null || true
  echo "$t"
}
c14_seed() { # $1=prefix $2=N $3=campaign $4=tenant -> fills C14_ITEMS
  C14_ITEMS=()
  local i ji
  for i in $(seq 1 "$2"); do
    ji="$(PSQL1 "INSERT INTO public.job_items (campaign_id,user_id,recipient_email,rendered_subject,rendered_body,reply_to,status) VALUES ('$3','$4','$1-$i@example.com','Pause suite $1 $i','<p>pause $1 $i</p>','reply@ourdomain.com','pending') RETURNING id" || true)"
    C14_ITEMS+=("$ji")
  done
}
c14_run_all() { # $1=tenant; runs every item in C14_ITEMS -> prints how many were NOT accepted with 202
  local bad=0 ji code
  for ji in "${C14_ITEMS[@]}"; do
    code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$C14_API/v1/run" -H "Authorization: Bearer $PLTOK" -H 'content-type: application/json' -d "{\"job_item_id\":\"$ji\",\"user_id\":\"$1\"}" || true)"
    [[ "$code" == "202" ]] || bad=$((bad + 1))
  done
  echo "$bad"
}
c14_wait() { # $1=seconds $2..=command: poll once a second until the command succeeds
  local n="$1" _
  shift
  for _ in $(seq 1 "$n"); do
    if "$@"; then return 0; fi
    sleep 1
  done
  return 1
}
c14_sent_ge() { [[ "$(c14_n "$1" sent)" -ge "$2" ]]; }
c14_sent_eq() { [[ "$(c14_n "$1" sent)" == "$2" ]]; }
c14_inflight_zero() { [[ "$(c14_inflight "$1")" == "0" ]]; }
c14_ready() { [[ "$(curl -s -o /dev/null -w '%{http_code}' "$C14_API/readyz" 2>/dev/null || true)" == "200" ]]; }
c14_registered() { # $1=db clock taken BEFORE the restart: a heartbeat newer than it is a fresh registration
  local live
  live="$(PSQL "SELECT status='active' AND last_heartbeat_at >= '$1'::timestamptz FROM send_managed.boxes WHERE id='${WORKER_UUID}'" || true)"
  [[ "$live" == "t" ]]
}
c14_container_start() { docker inspect -f '{{.State.StartedAt}}' "$($DC ps -q "$1" 2>/dev/null | head -1)" 2>/dev/null || true; }

# --- the worker must be registered and active; the observation window is read from the live config ------------------------
c14_active=0
st=""
for _ in $(seq 1 60); do
  st="$(PSQL "SELECT status FROM send_managed.boxes WHERE id='${WORKER_UUID}'" || true)"
  [[ "$st" == "active" ]] && { c14_active=1; break; }
  sleep 1
done
[[ "$c14_active" == "1" ]] && ok "P14: the worker is registered and active before the pause suite starts" || bad "P14: the worker is not active (status: ${st:-?}) — the live pause suite cannot run"

# The window must exceed the time in which an UNPAUSED item would certainly have been claimed and sent: one dispatch tick
# (dispatch_tick_interval_ms) to claim it, plus the longest per-lane delay (send_delay_max_sec) a lane can still be waiting out,
# plus margin for the SMTP exchange and the worker's report. Both numbers are the live dials, so a retune moves the window.
C14_TICK_MS="$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='dispatch_tick_interval_ms'" || true)"
C14_DELAY_MAX="$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='send_delay_max_sec'" || true)"
C14_TICK_MS="${C14_TICK_MS:-1000}"; C14_DELAY_MAX="${C14_DELAY_MAX:-7}"
C14_WINDOW=$(( (C14_TICK_MS + 999) / 1000 + C14_DELAY_MAX + 8 ))
echo "  P14: observation window = dispatch tick ${C14_TICK_MS} ms + send_delay_max ${C14_DELAY_MAX} s + 8 s margin = ${C14_WINDOW} s (from the live config)"

# =====================================================================================================================
# A. PAUSE WHILE RUNNING, with the paired control, idempotency, and the resume
# =====================================================================================================================
C14A_T="$(c14_tenant)"; C14A_C="$(PSQL1 "SELECT gen_random_uuid()" || true)"
c14_seed p14a "$C14_N_A" "$C14A_C" "$C14A_T"
[[ "${#C14_ITEMS[@]}" == "$C14_N_A" && -n "${C14_ITEMS[0]}" ]] && ok "P14 A: seeded a campaign of $C14_N_A job_items for a fresh tenant" || bad "P14 A: could not seed the campaign (${#C14_ITEMS[@]} items)"
[[ "$(c14_run_all "$C14A_T")" == "0" ]] && ok "P14 A: all $C14_N_A items accepted by /v1/run (202)" || bad "P14 A: some runs were not 202"

if c14_wait 120 c14_sent_ge "$C14A_C" 2; then
  ok "P14 A: the campaign is RUNNING: at least 2 items are sent while others are still unclaimed"
else
  bad "P14 A: fewer than 2 items were sent within 120 s (states: $(c14_states "$C14A_C")) — the suite cannot pause a running campaign"
fi

A_RESP="$(c14_post /v1/pause "$C14A_C" "$C14A_T")"
A_BODY="$(c14_body "$A_RESP")"
[[ "$(c14_code "$A_RESP")" == "200" && "$(c14_bool "$A_BODY" paused)" == "true" && "$(c14_bool "$A_BODY" changed)" == "true" && "$(c14_str "$A_BODY" state)" == "paused" ]] \
  && ok "P14 A: POST /v1/pause -> 200 paused:true changed:true state:paused ($A_BODY)" || bad "P14 A: pause answered: $A_RESP"
[[ "$(c14_pause_rows "$C14A_C")" == "1" ]] && ok "P14 A: the pause is STORED (one campaign_pauses row)" || bad "P14 A: no stored pause row after the pause"

# In-flight items finish and are reported once; then the campaign is quiet.
if c14_wait 90 c14_inflight_zero "$C14A_C"; then ok "P14 A: every item that was in flight at the pause finished (none left assigned/sending)"; else bad "P14 A: items still in flight 90 s after the pause ($(c14_states "$C14A_C"))"; fi
sleep 2
A_S0="$(c14_sink_count p14a)"; A_SENT0="$(c14_n "$C14A_C" sent)"; A_Q0="$(c14_n "$C14A_C" queued)"
A_ST0="$(c14_states "$C14A_C")"; A_EV0="$(c14_job_events "$C14A_C")"
[[ "$A_Q0" -ge 3 ]] && ok "P14 A: $A_Q0 items are still UNCLAIMED (queued) at the pause — the window below is non-vacuous" \
  || bad "P14 A: only $A_Q0 items are queued at the pause (states: $A_ST0) — too few unclaimed items for the window to prove anything"
[[ "$A_S0" == "$A_SENT0" && "$A_SENT0" -ge 2 ]] && ok "P14 A: the sink holds exactly one message per sent item at the pause ($A_S0 messages, $A_SENT0 sent): in-flight items were delivered and reported once" \
  || bad "P14 A: sink messages ($A_S0) != sent items ($A_SENT0) at the pause"

# The PAIRED CONTROL starts now, in the same window: a second tenant's campaign of the same size, NEVER paused.
C14B_T="$(c14_tenant)"; C14B_C="$(PSQL1 "SELECT gen_random_uuid()" || true)"
c14_seed p14b "$C14_N_A" "$C14B_C" "$C14B_T"
B_S0="$(c14_sink_count p14b)"
[[ "$(c14_run_all "$C14B_T")" == "0" ]] && ok "P14 A control: the unpaused campaign of $C14_N_A was accepted (202) while the first is held" || bad "P14 A control: the control campaign's runs were not all 202"

# The window. A repeat pause halfway through is a no-op that writes nothing.
sleep $((C14_WINDOW / 2))
A_RESP2="$(c14_post /v1/pause "$C14A_C" "$C14A_T")"
A_BODY2="$(c14_body "$A_RESP2")"
[[ "$(c14_code "$A_RESP2")" == "200" && "$(c14_bool "$A_BODY2" paused)" == "true" && "$(c14_bool "$A_BODY2" changed)" == "false" ]] \
  && ok "P14 A: a repeat pause of the paused campaign -> 200 paused:true changed:false (idempotent)" || bad "P14 A: repeat pause answered: $A_RESP2"
sleep $((C14_WINDOW - C14_WINDOW / 2))

A_S1="$(c14_sink_count p14a)"; A_ST1="$(c14_states "$C14A_C")"; A_EV1="$(c14_job_events "$C14A_C")"; B_S1="$(c14_sink_count p14b)"
[[ "$A_S1" == "$A_S0" ]] && ok "P14 A: NOTHING NEW reached the sink for the paused campaign in the ${C14_WINDOW} s window ($A_S0 -> $A_S1)" \
  || bad "P14 A: the paused campaign's sink count moved $A_S0 -> $A_S1 in the window — something was claimed and sent"
[[ "$A_ST1" == "$A_ST0" && "$A_EV1" == "$A_EV0" ]] && ok "P14 A: the paused campaign's item states and job_events did not move ('$A_ST0', $A_EV0 events): pending stayed pending" \
  || bad "P14 A: the paused campaign moved: states '$A_ST0' -> '$A_ST1', job_events $A_EV0 -> $A_EV1"
[[ "$B_S1" -gt "$B_S0" ]] && ok "P14 A control: in the SAME window the unpaused campaign's sink count ROSE ($B_S0 -> $B_S1) — the dispatcher and the worker were alive, so the silence is the pause" \
  || bad "P14 A control: the unpaused campaign sent nothing in the window ($B_S0 -> $B_S1) — the dispatcher was not moving, so 'nothing was claimed' proves nothing"
A_REP="$(c14_report "$C14A_C" "$C14A_T")"
[[ "$(c14_bool "$A_REP" paused)" == "true" && "$(c14_bool "$A_REP" dispatch_paused)" == "false" ]] \
  && ok "P14 A: the campaign report says paused:true while dispatch_paused stays false (a campaign's pause is not the operator's rung)" || bad "P14 A: report paused/dispatch_paused: $(echo "$A_REP" | grep -oE '"(dispatch_)?paused":(true|false)' | tr '\n' ' ')"
[[ "$(c14_int "$A_REP" pending)" == "$A_Q0" || "$(c14_int "$A_REP" waiting_for_capacity)" == "$A_Q0" ]] \
  && ok "P14 A: the report still counts the $A_Q0 unclaimed items as pending (states are untouched)" || bad "P14 A: report totals do not show $A_Q0 pending items: $(c14_totals "$A_REP")"
[[ "$(c14_cevents "$C14A_C")" == "pause" ]] && ok "P14 A: exactly one campaign_events row so far (pause): the repeat pause wrote none" || bad "P14 A: campaign_events = '$(c14_cevents "$C14A_C")', want exactly 'pause'"

# RESUME. Sending continues from where it stopped, and the control finishes too.
R_RESP="$(c14_post /v1/resume "$C14A_C" "$C14A_T")"
R_BODY="$(c14_body "$R_RESP")"
[[ "$(c14_code "$R_RESP")" == "200" && "$(c14_bool "$R_BODY" paused)" == "false" && "$(c14_bool "$R_BODY" changed)" == "true" ]] \
  && ok "P14 A: POST /v1/resume -> 200 paused:false changed:true ($R_BODY)" || bad "P14 A: resume answered: $R_RESP"
if c14_wait 300 c14_sent_eq "$C14A_C" "$C14_N_A"; then ok "P14 A: after the resume the campaign finished: all $C14_N_A items sent"; else bad "P14 A: the resumed campaign did not finish within 300 s (states: $(c14_states "$C14A_C"))"; fi
if c14_wait 300 c14_sent_eq "$C14B_C" "$C14_N_A"; then ok "P14 A control: the unpaused campaign finished: all $C14_N_A items sent"; else bad "P14 A control: the unpaused campaign did not finish within 300 s (states: $(c14_states "$C14B_C"))"; fi
sleep 3
[[ "$(c14_recipients_not_once p14a "$C14_N_A")" == "0" ]] && ok "P14 A: EVERY recipient of the paused-then-resumed campaign has exactly ONE message in the sink (sink per recipient == 1; nothing lost, nothing twice)" \
  || bad "P14 A: $(c14_recipients_not_once p14a "$C14_N_A") of $C14_N_A recipients do not have exactly one message in the sink (total $(c14_sink_count p14a))"
[[ "$(c14_recipients_not_once p14b "$C14_N_A")" == "0" ]] && ok "P14 A control: every recipient of the unpaused campaign has exactly one message too" || bad "P14 A control: $(c14_recipients_not_once p14b "$C14_N_A") control recipients do not have exactly one message"
[[ "$(c14_twice_sent "$C14A_C")" == "0" && "$(c14_logs_not_once "$C14A_C")" == "0" ]] && ok "P14 A: every item has exactly one 'sent' event and exactly one delivery send_logs row (reported once)" \
  || bad "P14 A: $(c14_twice_sent "$C14A_C") items without exactly one sent event, $(c14_logs_not_once "$C14A_C") without exactly one delivery log"
A_REP2="$(c14_report "$C14A_C" "$C14A_T")"; B_REP="$(c14_report "$C14B_C" "$C14B_T")"
[[ "$(c14_totals "$A_REP2")" == "$(c14_totals "$B_REP")" && "$(c14_int "$A_REP2" sent)" == "$C14_N_A" ]] \
  && ok "P14 A: the paused-then-resumed campaign finished with the SAME totals as the unpaused control ($(c14_totals "$A_REP2"))" \
  || bad "P14 A: totals differ from the control: paused=$(c14_totals "$A_REP2") control=$(c14_totals "$B_REP")"
echo "$A_REP2" | grep -q '"is_complete":true' && [[ "$(c14_bool "$A_REP2" paused)" == "false" ]] && ok "P14 A: the finished campaign reads complete and not paused" || bad "P14 A: finished campaign report: $A_REP2"
[[ "$(c14_cevents "$C14A_C")" == "pause,resume" && "$(c14_cevents "$C14B_C")" == "" ]] && ok "P14 A: campaign_events is exactly pause,resume for the paused campaign and empty for the control" \
  || bad "P14 A: campaign_events: paused='$(c14_cevents "$C14A_C")' control='$(c14_cevents "$C14B_C")'"
[[ "$(c14_pause_rows "$C14A_C")" == "0" ]] && ok "P14 A: the pause row is gone after the resume" || bad "P14 A: a pause row survived the resume"

# B. pause / resume of a FINISHED campaign: a no-op that stores nothing.
F_RESP="$(c14_post /v1/pause "$C14A_C" "$C14A_T")"; F_BODY="$(c14_body "$F_RESP")"
F_RESP2="$(c14_post /v1/resume "$C14A_C" "$C14A_T")"; F_BODY2="$(c14_body "$F_RESP2")"
[[ "$(c14_bool "$F_BODY" changed)" == "false" && "$(c14_str "$F_BODY" state)" == "complete" && "$(c14_bool "$F_BODY2" changed)" == "false" && "$(c14_pause_rows "$C14A_C")" == "0" && "$(c14_cevents "$C14A_C")" == "pause,resume" ]] \
  && ok "P14 B: pause and resume of a finished campaign are a no-op 200 (state complete, nothing stored, no event)" || bad "P14 B: finished-campaign pause/resume answered: $F_BODY / $F_BODY2"
# another tenant cannot pause it, and is told nothing about it
X_RESP="$(c14_post /v1/pause "$C14A_C" "$C14B_T")"; X_BODY="$(c14_body "$X_RESP")"
[[ "$(c14_code "$X_RESP")" == "200" && "$(c14_str "$X_BODY" state)" == "empty" && "$(c14_bool "$X_BODY" changed)" == "false" && "$(c14_pause_rows "$C14A_C")" == "0" ]] \
  && ok "P14 B: another tenant's pause of this campaign id is an empty no-op 200 (state empty), no existence signal" || bad "P14 B: cross-tenant pause answered: $X_RESP"

# =====================================================================================================================
# C. RESTART WHILE PAUSED: the Control (and the worker) are restarted, the campaign is still paused
# =====================================================================================================================
C14C_T="$(c14_tenant)"; C14C_C="$(PSQL1 "SELECT gen_random_uuid()" || true)"
c14_seed p14c "$C14_N_C" "$C14C_C" "$C14C_T"
[[ "$(c14_run_all "$C14C_T")" == "0" ]] && ok "P14 C: a campaign of $C14_N_C accepted (202)" || bad "P14 C: some runs were not 202"
if c14_wait 120 c14_sent_ge "$C14C_C" 1; then ok "P14 C: the campaign is running (>=1 sent)"; else bad "P14 C: nothing was sent within 120 s (states: $(c14_states "$C14C_C"))"; fi
C_RESP="$(c14_post /v1/pause "$C14C_C" "$C14C_T")"
[[ "$(c14_code "$C_RESP")" == "200" && "$(c14_bool "$(c14_body "$C_RESP")" changed)" == "true" ]] && ok "P14 C: paused ($(c14_body "$C_RESP"))" || bad "P14 C: pause answered: $C_RESP"
if c14_wait 90 c14_inflight_zero "$C14C_C"; then ok "P14 C: in-flight items finished before the restart"; else bad "P14 C: items still in flight 90 s after the pause"; fi
sleep 2
C_S0="$(c14_sink_count p14c)"; C_Q0="$(c14_n "$C14C_C" queued)"; C_ST0="$(c14_states "$C14C_C")"; C_EV0="$(c14_job_events "$C14C_C")"
[[ "$C_Q0" -ge 2 ]] && ok "P14 C: $C_Q0 items are unclaimed at the restart — the window after it is non-vacuous" || bad "P14 C: only $C_Q0 queued items at the restart (states: $C_ST0)"

CTRL_START0="$(c14_container_start control)"; WRK_START0="$(c14_container_start worker)"
C_T_RESTART="$(PSQL1 "SELECT NOW()" || true)"
$DC stop control >/dev/null 2>&1 || true
$DC start control >/dev/null 2>&1 || true
if c14_wait 180 c14_ready; then ok "P14 C: the Control is back after being stopped and started (readyz 200)"; else bad "P14 C: the Control did not become ready again"; fi
CTRL_START1="$(c14_container_start control)"
[[ -n "$CTRL_START0" && -n "$CTRL_START1" && "$CTRL_START0" != "$CTRL_START1" ]] && ok "P14 C: the Control container really restarted (StartedAt $CTRL_START0 -> $CTRL_START1)" || bad "P14 C: the Control's StartedAt did not change ('$CTRL_START0' -> '$CTRL_START1') — no restart happened"
if c14_wait 180 c14_registered "$C_T_RESTART"; then ok "P14 C: the worker re-registered with the restarted Control (fresh heartbeat)"; else bad "P14 C: the worker did not re-register after the Control restart"; fi
C_T_WRESTART="$(PSQL1 "SELECT NOW()" || true)"
$DC restart worker >/dev/null 2>&1 || true
if c14_wait 120 c14_registered "$C_T_WRESTART"; then ok "P14 C: the worker was restarted too and registered again"; else bad "P14 C: the worker did not register after its restart"; fi
WRK_START1="$(c14_container_start worker)"
[[ -n "$WRK_START0" && -n "$WRK_START1" && "$WRK_START0" != "$WRK_START1" ]] && ok "P14 C: the worker container really restarted (StartedAt changed)" || bad "P14 C: the worker's StartedAt did not change — no restart happened"

# STILL PAUSED, as the restarted Control reads it from the database.
C_REP="$(c14_report "$C14C_C" "$C14C_T")"
[[ "$(c14_pause_rows "$C14C_C")" == "1" && "$(c14_bool "$C_REP" paused)" == "true" ]] && ok "P14 C: after BOTH restarts the pause row is still there and the restarted Control's report says paused:true" || bad "P14 C: after the restarts pause rows=$(c14_pause_rows "$C14C_C") report paused=$(c14_bool "$C_REP" paused)"
C_RESP2="$(c14_post /v1/pause "$C14C_C" "$C14C_T")"
[[ "$(c14_bool "$(c14_body "$C_RESP2")" changed)" == "false" && "$(c14_bool "$(c14_body "$C_RESP2")" paused)" == "true" ]] && ok "P14 C: a pause after the restart is a no-op (changed:false): the restarted Control already knew" || bad "P14 C: pause after the restart answered: $C_RESP2"

# The control for THIS window: a small campaign of another tenant, submitted after the restart, is sent by the restarted stack.
C14C2_T="$(c14_tenant)"; C14C2_C="$(PSQL1 "SELECT gen_random_uuid()" || true)"
c14_seed p14d "$C14_N_C2" "$C14C2_C" "$C14C2_T"
C2_S0="$(c14_sink_count p14d)"
[[ "$(c14_run_all "$C14C2_T")" == "0" ]] && ok "P14 C control: a campaign of $C14_N_C2 for another tenant accepted by the restarted Control" || bad "P14 C control: the control campaign's runs were not all 202"
sleep "$C14_WINDOW"
C_S1="$(c14_sink_count p14c)"; C_ST1="$(c14_states "$C14C_C")"; C_EV1="$(c14_job_events "$C14C_C")"; C2_S1="$(c14_sink_count p14d)"
[[ "$C_S1" == "$C_S0" ]] && ok "P14 C: NOTHING reached the sink for the paused campaign across the restarts and the ${C14_WINDOW} s window ($C_S0 -> $C_S1)" || bad "P14 C: the paused campaign's sink count moved $C_S0 -> $C_S1 after the restart"
[[ "$C_ST1" == "$C_ST0" && "$C_EV1" == "$C_EV0" ]] && ok "P14 C: the paused campaign's states and job_events did not move ('$C_ST0')" || bad "P14 C: the paused campaign moved: '$C_ST0' -> '$C_ST1', events $C_EV0 -> $C_EV1"
[[ "$C2_S1" -gt "$C2_S0" ]] && ok "P14 C control: in the same window the restarted Control and worker SENT the other tenant's campaign ($C2_S0 -> $C2_S1)" || bad "P14 C control: the restarted stack sent nothing for the control campaign ($C2_S0 -> $C2_S1) — the window proves nothing"

# Resume and finish.
CR_RESP="$(c14_post /v1/resume "$C14C_C" "$C14C_T")"
[[ "$(c14_bool "$(c14_body "$CR_RESP")" changed)" == "true" && "$(c14_bool "$(c14_body "$CR_RESP")" paused)" == "false" ]] && ok "P14 C: resumed after the restarts" || bad "P14 C: resume answered: $CR_RESP"
if c14_wait 300 c14_sent_eq "$C14C_C" "$C14_N_C"; then ok "P14 C: the campaign finished after the resume: all $C14_N_C items sent"; else bad "P14 C: the campaign did not finish within 300 s (states: $(c14_states "$C14C_C"))"; fi
if c14_wait 300 c14_sent_eq "$C14C2_C" "$C14_N_C2"; then ok "P14 C control: the control campaign finished"; else bad "P14 C control: the control campaign did not finish (states: $(c14_states "$C14C2_C"))"; fi
sleep 3
[[ "$(c14_recipients_not_once p14c "$C14_N_C")" == "0" ]] && ok "P14 C: every recipient has exactly one message in the sink after the restarts and the resume" || bad "P14 C: $(c14_recipients_not_once p14c "$C14_N_C") recipients do not have exactly one message"
[[ "$(c14_cevents "$C14C_C")" == "pause,resume" ]] && ok "P14 C: campaign_events is exactly pause,resume (the restart wrote none and the repeat pause wrote none)" || bad "P14 C: campaign_events = '$(c14_cevents "$C14C_C")'"

# =====================================================================================================================
# D. CANCEL OF A PAUSED CAMPAIGN
# =====================================================================================================================
C14D_T="$(c14_tenant)"; C14D_C="$(PSQL1 "SELECT gen_random_uuid()" || true)"
c14_seed p14e "$C14_N_D" "$C14D_C" "$C14D_T"
[[ "$(c14_run_all "$C14D_T")" == "0" ]] && ok "P14 D: a campaign of $C14_N_D accepted (202)" || bad "P14 D: some runs were not 202"
if c14_wait 120 c14_sent_ge "$C14D_C" 1; then ok "P14 D: the campaign is running (>=1 sent)"; else bad "P14 D: nothing was sent within 120 s"; fi
D_RESP="$(c14_post /v1/pause "$C14D_C" "$C14D_T")"
[[ "$(c14_bool "$(c14_body "$D_RESP")" changed)" == "true" ]] && ok "P14 D: paused" || bad "P14 D: pause answered: $D_RESP"
if c14_wait 90 c14_inflight_zero "$C14D_C"; then ok "P14 D: in-flight items finished"; else bad "P14 D: items still in flight 90 s after the pause"; fi
sleep 2
D_SENT0="$(c14_n "$C14D_C" sent)"; D_Q0="$(c14_n "$C14D_C" queued)"; D_S0="$(c14_sink_count p14e)"
[[ "$D_Q0" -ge 2 ]] && ok "P14 D: $D_Q0 items are unclaimed (queued) at the cancel" || bad "P14 D: only $D_Q0 queued items — nothing for the cancel to cancel"
DC_RESP="$(c14_post /v1/cancel "$C14D_C" "$C14D_T")"; DC_BODY="$(c14_body "$DC_RESP")"
[[ "$(c14_code "$DC_RESP")" == "200" && "$(c14_int "$DC_BODY" cancelled)" == "$D_Q0" && "$(c14_int "$DC_BODY" in_flight)" == "0" && "$(c14_int "$DC_BODY" already_terminal)" == "$D_SENT0" ]] \
  && ok "P14 D: cancel of the paused campaign -> cancelled=$D_Q0 in_flight=0 already_terminal=$D_SENT0 (exactly the unclaimed items were cancelled)" || bad "P14 D: cancel answered: $DC_RESP (want cancelled=$D_Q0 already_terminal=$D_SENT0)"
[[ "$(c14_n "$C14D_C" queued)" == "0" && "$(c14_n "$C14D_C" cancelled)" == "$D_Q0" && "$(c14_n "$C14D_C" sent)" == "$D_SENT0" ]] && ok "P14 D: no item is queued: $(c14_states "$C14D_C")" || bad "P14 D: states after the cancel: $(c14_states "$C14D_C")"
[[ "$(c14_pause_rows "$C14D_C")" == "0" && "$(c14_cevents "$C14D_C")" == "pause,released_by_cancel" ]] && ok "P14 D: the cancel released the pause (campaign_events = pause,released_by_cancel; no pause row)" || bad "P14 D: pause rows=$(c14_pause_rows "$C14D_C") events='$(c14_cevents "$C14D_C")'"
D_REP="$(c14_report "$C14D_C" "$C14D_T")"
echo "$D_REP" | grep -q '"is_complete":true' && [[ "$(c14_bool "$D_REP" paused)" == "false" ]] && ok "P14 D: the cancelled campaign reads complete and not paused" || bad "P14 D: report after the cancel: $(c14_totals "$D_REP") paused=$(c14_bool "$D_REP" paused)"
sleep 6
[[ "$(c14_sink_count p14e)" == "$D_S0" && "$D_S0" == "$D_SENT0" ]] && ok "P14 D: the sink holds exactly the $D_SENT0 delivered messages and does not move after the cancel" || bad "P14 D: sink count $D_S0 -> $(c14_sink_count p14e) (sent $D_SENT0)"
D_ST="$(c14_states "$C14D_C")"
DP_RESP="$(c14_post /v1/pause "$C14D_C" "$C14D_T")"; DR_RESP="$(c14_post /v1/resume "$C14D_C" "$C14D_T")"
[[ "$(c14_bool "$(c14_body "$DP_RESP")" changed)" == "false" && "$(c14_str "$(c14_body "$DP_RESP")" state)" == "cancelled" && "$(c14_bool "$(c14_body "$DR_RESP")" changed)" == "false" && "$(c14_states "$C14D_C")" == "$D_ST" && "$(c14_pause_rows "$C14D_C")" == "0" ]] \
  && ok "P14 D: pause and resume of the cancelled campaign are a no-op 200 (state cancelled): nothing is un-cancelled and nothing is stored" || bad "P14 D: pause/resume of the cancelled campaign answered: $(c14_body "$DP_RESP") / $(c14_body "$DR_RESP") (states '$D_ST' -> '$(c14_states "$C14D_C")')"

# --- ALWAYS leave the Control and the worker running -------------------------------------------------------------------------
c14_ready || $DC start control >/dev/null 2>&1 || true
[[ "$(PSQL "SELECT status FROM send_managed.boxes WHERE id='${WORKER_UUID}'" || true)" == "active" ]] || $DC up -d --no-deps worker >/dev/null 2>&1 || true
