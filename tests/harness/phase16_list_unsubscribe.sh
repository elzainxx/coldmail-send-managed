#!/usr/bin/env bash
# phase16_list_unsubscribe.sh — the per-recipient UNSUBSCRIBE LINK in the message HEADERS, LIVE (Phase 5 S4, send_managed_0032, ADR-0019).
# Drives the running compose stack (real Control, real worker over real mTLS, real Postgres, real Mailpit as the SMTP sink), sourced by
# run.sh AFTER phase15_item_cancelled.sh and reusing phase3_send.sh's $DC / $PSQL / $PSQL1 / $PLTOK / $ADMKEY / $WORKER_UUID / ok / bad and
# its pool + account fixtures (default_shared_pool_id still points at the suite pool). NEVER mocks (CLAUDE.md Rule 3). It runs on the CI
# runner only.
#
# WHAT ONLY THE WHOLE PIPE CAN PROVE: the platform writes public.job_items.unsubscribe_url, POST /v1/run freezes it into
# send_managed.jobs.unsubscribe_url, the dispatcher puts `List-Unsubscribe: <URL>` and `List-Unsubscribe-Post: List-Unsubscribe=One-Click`
# on push_job.send.headers, the worker writes them, and the SMTP server (Mailpit) receives them. The assertions read the message Mailpit
# RECEIVED over SMTP (its /raw), not anything the module says about itself. In this stack the table is the dev fixture and its only writer
# is the harness's superuser connection ($PSQL), so the platform's write is a direct INSERT through it.
#
# EACH CLAIM HAS ITS PAIRED CONTROL IN THE SAME CAMPAIGN. A campaign of TWO items, one with a link and one without:
#   * the first one's message holds BOTH headers, each exactly once, inside the header block, the URL byte for byte;
#   * the second one's message holds NEITHER (not in the header block, not anywhere in the message).
# A module that always added the headers, never added them, added them twice, added them to the body, or took the link of the wrong item
# fails one of the two halves. send_managed.jobs and send_logs.headers are read back for the same two items.
#
# A RESTART DOES NOT CHANGE THAT. Part B runs a second pair under dispatch_mode = accept_and_defer (intake accepts and freezes the items,
# nothing is claimed: observed for a window), stops and starts the Control, restarts the worker, and only then lets dispatch resume. The
# link that goes on the wire is the one frozen in the database before the restart, and the pair's absence for the no-link item survives it
# too. dispatch_mode is put back to `serving` on every path (the suite leaves the stack as it found it).
#
# NOTE: sourced by run.sh (`set -euo pipefail`). Do not re-set shell options. Every command tolerates failure explicitly so `set -e` never
# kills the run mid-suite, and the Control, the worker and dispatch_mode are ALWAYS left running / `serving`.

C16_API="http://localhost:8080"
C16_MAILPIT="http://localhost:8025"

# --- helpers ----------------------------------------------------------------------------------------------------------
c16_wait() { # $1=seconds $2..=command: poll once a second until the command succeeds
  local n="$1" _
  shift
  for _ in $(seq 1 "$n"); do
    if "$@"; then return 0; fi
    sleep 1
  done
  return 1
}
c16_tenant() { # prints a fresh tenant id after creating its user
  local t
  t="$(PSQL1 "SELECT gen_random_uuid()" || true)"
  PSQL "INSERT INTO public.users (id,email,is_active) VALUES ('$t','p16-$t@sender.local',true) ON CONFLICT (id) DO NOTHING" >/dev/null || true
  echo "$t"
}
c16_seed() { # $1=campaign $2=tenant $3=recipient $4=unsubscribe_url ("" = NULL) -> prints the item id
  local expr="NULL"
  [[ -n "$4" ]] && expr="'$4'"
  PSQL1 "INSERT INTO public.job_items (campaign_id,user_id,recipient_email,rendered_subject,rendered_body,unsubscribe_url,reply_to,status) VALUES ('$1','$2','$3','List-Unsubscribe suite','<p>p16 $3</p>',$expr,'reply@ourdomain.com','pending') RETURNING id" || true
}
c16_run() { # $1=item $2=tenant -> HTTP code
  curl -s -o /dev/null -w '%{http_code}' -X POST "$C16_API/v1/run" -H "Authorization: Bearer $PLTOK" -H 'content-type: application/json' \
    -d "{\"job_item_id\":\"$1\",\"user_id\":\"$2\"}" || true
}
c16_job_state() { PSQL "SELECT state FROM send_managed.jobs WHERE job_item_id='$1'" || true; }
c16_sent() { [[ "$(c16_job_state "$1")" == "sent" ]]; }
c16_queued() { [[ "$(c16_job_state "$1")" == "queued" ]]; }
c16_sink_count() { # $1=recipient address -> messages in the sink addressed to it
  local n
  n="$(curl -s "$C16_MAILPIT/api/v1/messages?limit=500" | grep -o "\"Address\":\"$1\"" | wc -l | tr -d ' ')" || true
  echo "${n:-0}"
}
# c16_msg_id finds the id of the newest message addressed to $1 by reading the mailbox LIST (each message's "ID" precedes its own "To" in the
# JSON), NOT by a `query=to:` filter: the platform's phase-4 spec flags that /api/v1/messages may ignore `query` (the search endpoint is
# /api/v1/search), in which case `head -1` would read the newest message of ANY recipient and pass only because sends are sequential.
c16_msg_id() {
  curl -s "$C16_MAILPIT/api/v1/messages?limit=500" | grep -oE '"ID":"[^"]+"|"To":\[[^]]*\]' \
    | awk -v a="\"Address\":\"$1\"" '/^"ID"/ {id=$0; sub(/^"ID":"/, "", id); sub(/"$/, "", id); next} index($0, a) {print id; exit}' || true
}
c16_raw() { # $1=recipient -> the message Mailpit received for that recipient, CR stripped (CRLF on the wire); empty unless its To header IS the recipient
  local id raw
  id="$(c16_msg_id "$1")"
  [[ -n "$id" ]] || return 0
  raw="$(curl -s "$C16_MAILPIT/api/v1/message/$id/raw" | tr -d '\r')"
  # the second guard: whatever the list said, the message handed back must be addressed to the recipient, or nothing is returned
  if printf '%s\n' "$raw" | awk '/^$/ {exit} {print}' | grep -qxF "To: $1"; then printf '%s\n' "$raw"; fi
}
c16_header_block() { printf '%s\n' "$1" | awk '/^$/ {exit} {print}'; }
c16_ready() { [[ "$(curl -s -o /dev/null -w '%{http_code}' "$C16_API/readyz" 2>/dev/null || true)" == "200" ]]; }
c16_registered() { # $1=db clock taken BEFORE the restart: a heartbeat newer than it is a fresh registration
  local live
  live="$(PSQL "SELECT status='active' AND last_heartbeat_at >= '$1'::timestamptz FROM send_managed.boxes WHERE id='${WORKER_UUID}'" || true)"
  [[ "$live" == "t" ]]
}
c16_container_start() { docker inspect -f '{{.State.StartedAt}}' "$($DC ps -q "$1" 2>/dev/null | head -1)" 2>/dev/null || true; }
c16_mode() { # $1=dispatch_mode value -> HTTP code of the admin PUT
  curl -s -o /dev/null -w '%{http_code}' -X PUT "$C16_API/v1/admin/config/dispatch_mode" -H "Authorization: Bearer $ADMKEY" -H 'content-type: application/json' -d "{\"value\":\"$1\"}" || true
}

# c16_check <label> <recipient> <expected url or ""> -> ok/bad lines about the message the sink holds for the recipient
c16_check() {
  local label="$1" rcpt="$2" url="$3" raw hb n_lu n_lu_any n_post n_post_any n_all
  raw="$(c16_raw "$rcpt" || true)"
  if [[ -z "$raw" ]]; then bad "$label: could not find the message for $rcpt in Mailpit"; return 0; fi
  [[ "$(c16_sink_count "$rcpt")" == "1" ]] && ok "$label: the sink holds exactly one message for $rcpt" || bad "$label: the sink holds $(c16_sink_count "$rcpt") message(s) for $rcpt, want 1"
  hb="$(c16_header_block "$raw")"
  n_all="$(printf '%s\n' "$raw" | grep -ci '^List-Unsubscribe' || true)"
  n_lu_any="$(printf '%s\n' "$hb" | grep -ci '^List-Unsubscribe:' || true)"
  n_post_any="$(printf '%s\n' "$hb" | grep -ci '^List-Unsubscribe-Post:' || true)"
  if [[ -n "$url" ]]; then
    n_lu="$(printf '%s\n' "$hb" | grep -cxF "List-Unsubscribe: <$url>" || true)"
    n_post="$(printf '%s\n' "$hb" | grep -cxF "List-Unsubscribe-Post: List-Unsubscribe=One-Click" || true)"
    [[ "$n_lu" == "1" && "$n_lu_any" == "1" ]] && ok "$label: the received header block holds List-Unsubscribe: <URL> exactly once, the URL byte for byte" \
      || bad "$label: List-Unsubscribe lines: $n_lu exact / $n_lu_any in all (want 1 / 1) — header block (cat -A): $(printf '%s\n' "$hb" | cat -A | head -20)"
    [[ "$n_post" == "1" && "$n_post_any" == "1" ]] && ok "$label: the received header block holds List-Unsubscribe-Post: List-Unsubscribe=One-Click exactly once" \
      || bad "$label: List-Unsubscribe-Post lines: $n_post exact / $n_post_any in all (want 1 / 1)"
    [[ "$n_all" == "2" ]] && ok "$label: the pair appears nowhere else in the message (2 List-Unsubscribe lines in all, both in the header block)" \
      || bad "$label: $n_all List-Unsubscribe* lines in the whole message, want 2"
  else
    [[ "$n_all" == "0" ]] && ok "$label: the message holds NEITHER header (no List-Unsubscribe* line anywhere in it)" \
      || bad "$label: a message without a link holds $n_all List-Unsubscribe* line(s): $(printf '%s\n' "$raw" | grep -i '^List-Unsubscribe' | head -4)"
  fi
  if printf '%s\n' "$raw" | grep -qF "$CANARY"; then bad "$label: the SMTP credential canary appears in the delivered message"; else ok "$label: the credential canary is absent from the delivered message"; fi
}

# c16_check_rows <label> <item> <expected url or ""> -> the frozen column and the debug record
c16_check_rows() {
  local label="$1" item="$2" url="$3" col slog
  if [[ -n "$url" ]]; then
    col="$(PSQL "SELECT unsubscribe_url FROM send_managed.jobs WHERE job_item_id='$item'" || true)"
    [[ "$col" == "$url" ]] && ok "$label: send_managed.jobs.unsubscribe_url holds the platform's link verbatim" || bad "$label: jobs.unsubscribe_url = '$col', want '$url'"
    slog="$(PSQL "SELECT headers->>'List-Unsubscribe' || ' | ' || (headers->>'List-Unsubscribe-Post') FROM send_managed.send_logs WHERE job_id=(SELECT id FROM send_managed.jobs WHERE job_item_id='$item')" || true)"
    [[ "$slog" == "<$url> | List-Unsubscribe=One-Click" ]] && ok "$label: send_logs.headers records the pair the message carried" || bad "$label: send_logs.headers pair = '$slog'"
  else
    col="$(PSQL "SELECT unsubscribe_url IS NULL FROM send_managed.jobs WHERE job_item_id='$item'" || true)"
    [[ "$col" == "t" ]] && ok "$label: send_managed.jobs.unsubscribe_url is NULL for the item without a link" || bad "$label: jobs.unsubscribe_url IS NULL = '$col', want t"
    slog="$(PSQL "SELECT (headers->>'List-Unsubscribe' IS NULL AND headers->>'List-Unsubscribe-Post' IS NULL) FROM send_managed.send_logs WHERE job_id=(SELECT id FROM send_managed.jobs WHERE job_item_id='$item')" || true)"
    [[ "$slog" == "t" ]] && ok "$label: send_logs.headers carries neither header for the item without a link" || bad "$label: send_logs.headers neither = '$slog', want t"
  fi
}

# c16_restore: ALWAYS leave dispatch serving, the Control ready and the worker registered
c16_restore() {
  [[ "$(c16_mode serving)" == "200" ]] || bad "P16: could not put dispatch_mode back to serving"
  c16_ready || $DC start control >/dev/null 2>&1 || true
  [[ "$(PSQL "SELECT status FROM send_managed.boxes WHERE id='${WORKER_UUID}'" || true)" == "active" ]] || $DC up -d --no-deps worker >/dev/null 2>&1 || true
}

# --- the worker must be registered and active; the observation window is read from the live config ------------------------
c16_active=0
st=""
for _ in $(seq 1 60); do
  st="$(PSQL "SELECT status FROM send_managed.boxes WHERE id='${WORKER_UUID}'" || true)"
  [[ "$st" == "active" ]] && { c16_active=1; break; }
  sleep 1
done
[[ "$c16_active" == "1" ]] && ok "P16: the worker is registered and active before the List-Unsubscribe suite starts" || bad "P16: the worker is not active (status: ${st:-?}) — the live List-Unsubscribe suite cannot run"
[[ "$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='dispatch_mode'" || true)" == "serving" ]] && ok "P16: dispatch_mode reads serving before the suite starts (precondition)" || bad "P16: dispatch_mode is not serving at the start — an earlier suite left the stack deferring"

# The window in which an item that WAS claimable would certainly have been claimed and sent: one dispatch tick, the longest per-lane
# delay, and margin. Both numbers are the live dials.
C16_TICK_MS="$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='dispatch_tick_interval_ms'" || true)"
C16_DELAY_MAX="$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='send_delay_max_sec'" || true)"
C16_TICK_MS="${C16_TICK_MS:-1000}"; C16_DELAY_MAX="${C16_DELAY_MAX:-7}"
C16_TICK_S=$(( (C16_TICK_MS + 999) / 1000 ))
C16_WINDOW=$(( C16_TICK_S + C16_DELAY_MAX + 8 ))
C16_SETTLE=$(( 2 * C16_TICK_S + 2 ))
echo "  P16: observation window = dispatch tick ${C16_TICK_MS} ms + send_delay_max ${C16_DELAY_MAX} s + 8 s margin = ${C16_WINDOW} s (from the live config)"

C16_TAG="$(PSQL1 "SELECT substr(md5(random()::text), 1, 10)" || true)"

# =====================================================================================================================
# A. A CAMPAIGN OF TWO: one item with a link, one without, sent by the running stack
# =====================================================================================================================
C16A_T="$(c16_tenant)"; C16A_C="$(PSQL1 "SELECT gen_random_uuid()" || true)"
C16A_URL="https://platform.example.net/u/p16-${C16_TAG}-a?src=p16&k=1"
C16A_R1="p16a1-${C16_TAG}@example.com"; C16A_R2="p16a2-${C16_TAG}@example.com"
C16A_I1="$(c16_seed "$C16A_C" "$C16A_T" "$C16A_R1" "$C16A_URL")"
C16A_I2="$(c16_seed "$C16A_C" "$C16A_T" "$C16A_R2" "")"
[[ -n "$C16A_I1" && -n "$C16A_I2" && "$C16A_I1" != "$C16A_I2" ]] && ok "P16 A: seeded a campaign of two job_items for a fresh tenant (one with an unsubscribe_url, one without)" || bad "P16 A: could not seed the two items ('${C16A_I1:-}' / '${C16A_I2:-}')"
[[ "$(c16_run "$C16A_I1" "$C16A_T")" == "202" && "$(c16_run "$C16A_I2" "$C16A_T")" == "202" ]] && ok "P16 A: both items accepted by /v1/run (202)" || bad "P16 A: a run was not 202"
if c16_wait 120 c16_sent "$C16A_I1" && c16_wait 120 c16_sent "$C16A_I2"; then ok "P16 A: both items were sent"; else bad "P16 A: not both sent within 120 s (states: $(c16_job_state "$C16A_I1") / $(c16_job_state "$C16A_I2"))"; fi
sleep 2
c16_check "P16 A item WITH a link" "$C16A_R1" "$C16A_URL"
c16_check "P16 A item WITHOUT a link (the paired control)" "$C16A_R2" ""
c16_check_rows "P16 A item WITH a link" "$C16A_I1" "$C16A_URL"
c16_check_rows "P16 A item WITHOUT a link" "$C16A_I2" ""
P16_DESC="$(curl -s "$C16_API/v1/describe" -H "Authorization: Bearer $PLTOK" || true)"
echo "$P16_DESC" | grep -q '"list_unsubscribe":true' && ok "P16 A: GET /v1/describe advertises capabilities.list_unsubscribe=true" || bad "P16 A: describe does not advertise list_unsubscribe: $(echo "$P16_DESC" | head -c 400)"
A_RAW1_BEFORE="$(c16_raw "$C16A_R1" || true)"

# =====================================================================================================================
# B. A RESTART DOES NOT CHANGE THAT: the pair is frozen, the Control and the worker are restarted, then the items are sent
# =====================================================================================================================
C16B_T="$(c16_tenant)"; C16B_C="$(PSQL1 "SELECT gen_random_uuid()" || true)"
C16B_URL="https://platform.example.net/u/p16-${C16_TAG}-b?src=p16&k=2"
C16B_R1="p16b1-${C16_TAG}@example.com"; C16B_R2="p16b2-${C16_TAG}@example.com"

[[ "$(c16_mode accept_and_defer)" == "200" ]] && ok "P16 B: dispatch_mode set to accept_and_defer (intake continues, nothing is claimed)" || bad "P16 B: could not set dispatch_mode accept_and_defer"
sleep "$C16_SETTLE"
C16B_I1="$(c16_seed "$C16B_C" "$C16B_T" "$C16B_R1" "$C16B_URL")"
C16B_I2="$(c16_seed "$C16B_C" "$C16B_T" "$C16B_R2" "")"
[[ "$(c16_run "$C16B_I1" "$C16B_T")" == "202" && "$(c16_run "$C16B_I2" "$C16B_T")" == "202" ]] && ok "P16 B: both items accepted (202) while dispatch defers" || bad "P16 B: a run was not 202 under accept_and_defer"
[[ "$(c16_job_state "$C16B_I1")" == "queued" && "$(c16_job_state "$C16B_I2")" == "queued" ]] && ok "P16 B: both jobs exist and are queued" || bad "P16 B: job states $(c16_job_state "$C16B_I1") / $(c16_job_state "$C16B_I2"), want queued / queued"
sleep "$C16_WINDOW"
[[ "$(c16_sink_count "$C16B_R1")" == "0" && "$(c16_sink_count "$C16B_R2")" == "0" ]] && c16_queued "$C16B_I1" && c16_queued "$C16B_I2" \
  && ok "P16 B: after a ${C16_WINDOW} s window NOTHING was sent: both jobs are still queued and the sink holds nothing for them (the items are frozen, not sent)" \
  || bad "P16 B: the deferral did not hold (sink $(c16_sink_count "$C16B_R1")/$(c16_sink_count "$C16B_R2"), states $(c16_job_state "$C16B_I1") / $(c16_job_state "$C16B_I2"))"
B_COL1="$(PSQL "SELECT unsubscribe_url FROM send_managed.jobs WHERE job_item_id='$C16B_I1'" || true)"
B_COL2="$(PSQL "SELECT unsubscribe_url IS NULL FROM send_managed.jobs WHERE job_item_id='$C16B_I2'" || true)"
[[ "$B_COL1" == "$C16B_URL" && "$B_COL2" == "t" ]] && ok "P16 B: before the restart the frozen rows hold the link / NULL" || bad "P16 B: frozen rows before the restart: '$B_COL1' / '$B_COL2'"
# the platform's row is changed AFTER the freeze: the module must not look at it again (the link on the wire is the frozen one)
PSQL "UPDATE public.job_items SET unsubscribe_url='https://platform.example.net/u/CHANGED-AFTER-FREEZE' WHERE id='$C16B_I1'" >/dev/null || true

CTRL_START0="$(c16_container_start control)"; WRK_START0="$(c16_container_start worker)"
C16_T_RESTART="$(PSQL1 "SELECT NOW()" || true)"
$DC stop control >/dev/null 2>&1 || true
$DC start control >/dev/null 2>&1 || true
if c16_wait 180 c16_ready; then ok "P16 B: the Control is back after being stopped and started (readyz 200)"; else bad "P16 B: the Control did not become ready again"; fi
CTRL_START1="$(c16_container_start control)"
[[ -n "$CTRL_START0" && -n "$CTRL_START1" && "$CTRL_START0" != "$CTRL_START1" ]] && ok "P16 B: the Control container really restarted (StartedAt changed)" || bad "P16 B: the Control's StartedAt did not change ('$CTRL_START0' -> '$CTRL_START1') — no restart happened"
if c16_wait 180 c16_registered "$C16_T_RESTART"; then ok "P16 B: the worker re-registered with the restarted Control"; else bad "P16 B: the worker did not re-register after the Control restart"; fi
C16_T_WRESTART="$(PSQL1 "SELECT NOW()" || true)"
$DC restart worker >/dev/null 2>&1 || true
if c16_wait 120 c16_registered "$C16_T_WRESTART"; then ok "P16 B: the worker was restarted too and registered again"; else bad "P16 B: the worker did not register after its restart"; fi
WRK_START1="$(c16_container_start worker)"
[[ -n "$WRK_START0" && -n "$WRK_START1" && "$WRK_START0" != "$WRK_START1" ]] && ok "P16 B: the worker container really restarted (StartedAt changed)" || bad "P16 B: the worker's StartedAt did not change — no restart happened"
[[ "$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='dispatch_mode'" || true)" == "accept_and_defer" && "$(c16_sink_count "$C16B_R1")" == "0" ]] \
  && ok "P16 B: the restarted Control still defers (dispatch_mode is database state) and nothing was sent across the restart" || bad "P16 B: after the restart dispatch_mode or the sink moved"

# resume: the items go out, carrying what was frozen before the restart
[[ "$(c16_mode serving)" == "200" ]] && ok "P16 B: dispatch_mode set back to serving" || bad "P16 B: could not set dispatch_mode serving"
if c16_wait 180 c16_sent "$C16B_I1" && c16_wait 180 c16_sent "$C16B_I2"; then ok "P16 B: after the restart and the resume both items were sent"; else bad "P16 B: not both sent after the resume (states: $(c16_job_state "$C16B_I1") / $(c16_job_state "$C16B_I2"))"; fi
sleep 2
c16_check "P16 B item WITH a link, after a restart" "$C16B_R1" "$C16B_URL"
c16_check "P16 B item WITHOUT a link, after a restart (the paired control)" "$C16B_R2" ""
c16_check_rows "P16 B item WITH a link" "$C16B_I1" "$C16B_URL"
c16_check_rows "P16 B item WITHOUT a link" "$C16B_I2" ""
B_RAW1="$(c16_raw "$C16B_R1" || true)"
if printf '%s\n' "$B_RAW1" | grep -qF "CHANGED-AFTER-FREEZE"; then bad "P16 B: the platform's later change of the link reached the wire — the module re-read public.job_items after the freeze"; else ok "P16 B: the platform's later change of the row did not reach the wire (the frozen link is what is sent)"; fi

# the message of part A is unchanged by the restart (a sink read again after it is the same bytes, still one message)
A_RAW1_AFTER="$(c16_raw "$C16A_R1" || true)"
[[ -n "$A_RAW1_BEFORE" && "$A_RAW1_BEFORE" == "$A_RAW1_AFTER" && "$(c16_sink_count "$C16A_R1")" == "1" ]] && ok "P16 B: part A's delivered message is byte-identical after the restart and nothing was sent a second time" || bad "P16 B: part A's message changed or was duplicated across the restart (sink $(c16_sink_count "$C16A_R1"))"

# --- ALWAYS leave dispatch serving, the Control ready and the worker running ----------------------------------------------
c16_restore
[[ "$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='dispatch_mode'" || true)" == "serving" ]] && ok "P16: dispatch_mode is serving again at the end of the suite" || bad "P16: dispatch_mode was left at '$(PSQL "SELECT value->>'v' FROM send_managed.config WHERE key='dispatch_mode'" || true)'"
