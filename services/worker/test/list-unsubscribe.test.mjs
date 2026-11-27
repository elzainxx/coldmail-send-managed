// Phase 5 S4 (ADR-0019) — THE LIST-UNSUBSCRIBE PAIR on the worker side. The Control puts `List-Unsubscribe: <URL>` and
// `List-Unsubscribe-Post: List-Unsubscribe=One-Click` into push_job.send.headers for a job that has a link (and puts neither there
// for a job that has none); the worker writes one line per header it is handed. What these tests pin, each with its paired control:
//
//   1  EVERY VARIATION PROFILE (the golden cases: encoding / boundary rotation, content stages, header stages, header styles, the
//      kitchen sink), with the plain-text part absent and present: the header block of the assembled message holds each header
//      EXACTLY ONCE with the Control's value byte for byte; every OTHER header line and the whole body are exactly what they are
//      without the pair (the pair adds two lines and changes nothing else; a stage may MOVE a header, never rewrite or repeat it)
//      <- the same inputs without the pair carry neither header (a worker that invented them, or a stage that added them, fails)
//   2  THE WIRE: through the REAL worker (WorkerStream -> runSmtpSession) to a REAL SMTP server, the message the server accepts has
//      each header once, in the header block, with the URL intact, and no line of the message exceeds RFC 5322's 998 octets
//      <- a second job through the same path without the pair arrives without either header
//
// There is no DKIM / signing code in this module: the account's SMTP provider signs (if it signs) the bytes handed to DATA, and the
// wire group proves those bytes are the assembled message, so a provider's signature covers the pair exactly as it covers From.
//
// Run: node --test services/worker/test/list-unsubscribe.test.mjs   (Node 24)

import { test } from "node:test";
import assert from "node:assert/strict";
import crypto from "node:crypto";
import { assembleDataBytes } from "../src/assemble.js";
import { FIXED_JOB_ID, GOLDEN_CASES, goldenSend } from "./golden-cases.mjs";
import { makeStream, startFakeControl, waitFor } from "./control-helpers.mjs";
import { startSink } from "./sink.mjs";

const URL_OK = "https://platform.example.net/u/Zm9vYmFy-token_0123456789?src=mail&x=(1);y=2,3~4#f";
const LU = `<${URL_OK}>`;
const LUP = "List-Unsubscribe=One-Click";
const TEXT = "Hello,\nplain text alternative.";

const withPair = (send) => ({ ...send, headers: { ...send.headers, "List-Unsubscribe": LU, "List-Unsubscribe-Post": LUP } });

const headerBlock = (raw) => {
  const i = raw.indexOf("\r\n\r\n");
  assert.ok(i > 0, "no header/body separator in the message");
  return { lines: raw.slice(0, i).split("\r\n"), body: raw.slice(i + 4) };
};
const named = (lines, name) => lines.filter((l) => l.toLowerCase().startsWith(name.toLowerCase() + ":"));
const isPair = (l) => /^list-unsubscribe(-post)?:/i.test(l);

// ===== 1. EVERY VARIATION PROFILE ===================================================================================

test("S4 every golden profile, text absent and present: each header of the pair appears exactly once with the Control's value, and nothing else changes", () => {
  assert.ok(GOLDEN_CASES.length >= 19, `the golden set shrank to ${GOLDEN_CASES.length} cases (floor 19)`);
  let compared = 0;
  for (const c of GOLDEN_CASES) {
    for (const text of [undefined, TEXT]) {
      const base = text === undefined ? goldenSend(c.jobId) : { ...goldenSend(c.jobId), text };
      const without = headerBlock(assembleDataBytes(base, c.variation, c.jobId));
      const withP = headerBlock(assembleDataBytes(withPair(base), c.variation, c.jobId));
      const label = `${c.name} (${text === undefined ? "no text part" : "text part"})`;

      // exactly once, exact value, inside the header block (headerBlock cut at the first blank line)
      const lu = named(withP.lines, "List-Unsubscribe");
      const post = named(withP.lines, "List-Unsubscribe-Post");
      assert.equal(lu.filter((l) => !/^list-unsubscribe-post:/i.test(l)).length, 1, `${label}: List-Unsubscribe is not exactly once: ${JSON.stringify(lu)}`);
      assert.equal(post.length, 1, `${label}: List-Unsubscribe-Post is not exactly once: ${JSON.stringify(post)}`);
      assert.ok(withP.lines.includes(`List-Unsubscribe: ${LU}`), `${label}: the List-Unsubscribe line is not the Control's value verbatim`);
      assert.ok(withP.lines.includes(`List-Unsubscribe-Post: ${LUP}`), `${label}: the List-Unsubscribe-Post line is not the Control's value verbatim`);

      // the pair adds two lines and changes nothing else: same other lines in the same order, same body
      assert.deepEqual(withP.lines.filter((l) => !isPair(l)), without.lines, `${label}: the pair changed or reordered another header`);
      assert.equal(withP.body, without.body, `${label}: the pair changed the body`);
      assert.equal(withP.lines.length, without.lines.length + 2, `${label}: the pair added ${withP.lines.length - without.lines.length} lines, want 2`);

      // paired control: without the pair in send.headers neither header exists (no stage and no default adds one)
      assert.equal(without.lines.filter(isPair).length, 0, `${label}: a message built WITHOUT the pair carries a List-Unsubscribe header`);
      compared++;
    }
  }
  assert.equal(compared, GOLDEN_CASES.length * 2);
});

test("S4 the pair is the Control's value, never the worker's: the worker writes exactly what it is handed, and a different URL gives a different line", () => {
  const other = "https://other.example.org/unsub/AAAA";
  const a = headerBlock(assembleDataBytes({ ...goldenSend(), headers: { ...goldenSend().headers, "List-Unsubscribe": `<${other}>`, "List-Unsubscribe-Post": LUP } }, undefined, FIXED_JOB_ID));
  assert.ok(a.lines.includes(`List-Unsubscribe: <${other}>`));
  assert.ok(!a.lines.some((l) => l.includes(URL_OK)), "a URL the Control did not send appears in the message");
  // one header of the pair alone is written alone (the Control never sends half; the worker does not complete it)
  const half = headerBlock(assembleDataBytes({ ...goldenSend(), headers: { ...goldenSend().headers, "List-Unsubscribe": LU } }, undefined, FIXED_JOB_ID));
  assert.equal(named(half.lines, "List-Unsubscribe-Post").length, 0, "the worker invented a List-Unsubscribe-Post the Control did not send");
});

// ===== 2. THE WIRE ====================================================================================================

async function sendThroughWorker(send, variation, jobId) {
  const sink = await startSink();
  const reports = [];
  const frame = {
    type: "push_job", request_id: "req-unsub", job_id: jobId, attempt_token: 1,
    send: { recipient: send.recipient, from_address: send.from_address, subject: send.subject, body: send.body, headers: send.headers },
    smtp: { host: "127.0.0.1", port: sink.port, username: "u", secret: "S-" + crypto.randomBytes(8).toString("hex"), security: "starttls", operation_timeout_sec: 3 },
    lease_expires_at: new Date(Date.now() + 60_000).toISOString(),
    ...(variation ? { variation } : {}),
  };
  const control = await startFakeControl({
    onFrame: (msg, conn) => {
      if (msg.type === "register") { conn.reply({ type: "register_ack", request_id: msg.request_id, accepted: true }); setImmediate(() => conn.reply(frame)); }
      if (msg.type === "report") reports.push(msg);
    },
  });
  const stream = makeStream(control.port);
  try {
    await stream.start();
    assert.ok(await waitFor(() => reports.length === 1, 15000), "the worker never reported on the job");
    return { report: reports[0], accepted: sink.messages.slice() };
  } finally {
    stream.stop();
    await control.close();
    await sink.close();
  }
}

test("S4 wire: the SMTP server receives each header once, in the header block, URL intact, no line over 998 octets; a job without the pair arrives without either", async () => {
  // with the kitchen-sink variation ON (header style, user agent, precedence, rotations), the harshest profile
  const sink = GOLDEN_CASES.find((c) => c.name === "kitchen-sink");
  const withLink = await sendThroughWorker(withPair(goldenSend(sink.jobId)), sink.variation, sink.jobId);
  assert.equal(withLink.report.outcome, "accepted", `the worker's report was ${JSON.stringify(withLink.report)}`);
  assert.equal(withLink.accepted.length, 1, "the server must accept exactly one message");
  const m = headerBlock(withLink.accepted[0]);
  assert.equal(named(m.lines, "List-Unsubscribe").filter((l) => !/^list-unsubscribe-post:/i.test(l)).length, 1);
  assert.equal(named(m.lines, "List-Unsubscribe-Post").length, 1);
  assert.ok(m.lines.includes(`List-Unsubscribe: ${LU}`), "the URL on the wire is not the Control's value");
  assert.ok(m.lines.includes(`List-Unsubscribe-Post: ${LUP}`));
  assert.ok(!m.body.includes("List-Unsubscribe"), "a List-Unsubscribe line landed in the body");
  for (const line of withLink.accepted[0].split("\r\n")) assert.ok(Buffer.byteLength(line) <= 998, `a line of ${Buffer.byteLength(line)} octets exceeds RFC 5322's 998`);

  // paired control: the same worker, the same variation, a job WITHOUT the pair
  const without = await sendThroughWorker(goldenSend(sink.jobId), sink.variation, sink.jobId);
  assert.equal(without.report.outcome, "accepted");
  assert.equal(without.accepted.length, 1);
  assert.equal(headerBlock(without.accepted[0]).lines.filter(isPair).length, 0, "a message without the pair arrived with a List-Unsubscribe header");
});

test("S4 wire: a retry of the same job puts byte-identical headers on the wire (the pair is part of the duplicate guarantee)", async () => {
  const send = withPair(goldenSend());
  const one = await sendThroughWorker(send, undefined, FIXED_JOB_ID);
  const two = await sendThroughWorker(send, undefined, FIXED_JOB_ID);
  assert.equal(one.accepted[0], two.accepted[0], "a retry sent different bytes");
});
