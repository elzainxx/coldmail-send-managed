package dispatch

import (
	"fmt"
	"strings"
	"time"
)

// buildHeaders constructs the §8 minimum guaranteed header set. The Control owns Message-ID and
// Date generation, so send_logs.headers and the bytes the worker sends are the SAME set (§8.1). The
// worker adds only transport-mandatory MIME framing; it never invents or reorders these (§8.1).
//
//	From       "Name" <addr>, or bare <addr> when from_name is NULL (P3-5: address-only).
//	To         recipient (single in Phase 3).
//	Subject    rendered subject (frozen at job creation).
//	Reply-To   omitted when the job has no reply_to (nullable, §8.1).
//	Message-ID <messageID> (Control-generated; doubles as the §4.3 idempotency fallback id).
//	Date       RFC 5322 send time.
//
// messageID must already be angle-bracketed "<...>". sentAt is the send-time timestamp.
func buildHeaders(fromName, fromAddress, recipient, subject, replyTo, messageID string, sentAt time.Time) map[string]string {
	h := map[string]string{
		"From":       formatFrom(fromName, fromAddress),
		"To":         recipient,
		"Subject":    subject,
		"Message-ID": messageID,
		"Date":       sentAt.Format(time.RFC1123Z), // RFC 5322-compatible date
	}
	if strings.TrimSpace(replyTo) != "" {
		h["Reply-To"] = replyTo
	}
	return h
}

// formatFrom renders the From header: quoted display-name + angle-addr when a name is present,
// bare angle-addr otherwise (P3-5 — no platform-wide default display name).
func formatFrom(fromName, fromAddress string) string {
	if strings.TrimSpace(fromName) == "" {
		return "<" + fromAddress + ">"
	}
	// Quote the display name and escape any embedded quotes/backslashes (RFC 5322 quoted-string).
	escaped := strings.ReplaceAll(fromName, "\\", "\\\\")
	escaped = strings.ReplaceAll(escaped, "\"", "\\\"")
	return fmt.Sprintf("%q <%s>", escaped, fromAddress)
}

// messageIDFor builds the Control-generated Message-ID "<uuid@sending-domain>" (§8.1). The
// sending-domain is derived from from_address; the uuid source is the job id (Phase 8 P8-5
// coordinated refinement — a deterministic-from-job_id id STRENGTHENS the idempotency backstop:
// a crash-after-250 resend of the SAME job looks like the SAME message, and distinct jobs still
// get distinct unique ids). Phase 3 adopts the job-id source now since it costs nothing and never
// weakens idempotency.
func messageIDFor(jobID, fromAddress string) string {
	return "<" + jobID + "@" + sendingDomain(fromAddress) + ">"
}

// sendingDomain extracts the domain from an email address (the part after the last '@').
func sendingDomain(addr string) string {
	if i := strings.LastIndex(addr, "@"); i >= 0 && i+1 < len(addr) {
		return addr[i+1:]
	}
	return "localhost"
}

// hasCRLF reports whether s contains a CR or LF (or a NUL). These are the SMTP header/body
// separators; a value carrying one could inject extra headers (e.g. a Bcc) or split into the body
// when composed into the DATA payload. The Control owns the header set, so it rejects such a value
// here rather than emit poisoned wire bytes (defense-in-depth even though Phase 3 content is
// first-party platform content).
func hasCRLF(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

// validateNoInjection checks every header-bound value + the envelope recipient/from for CR/LF/NUL.
// Returns the offending field name (or "" if clean) so the caller can requeue with a slug rather
// than transmit a header/body-injection payload (§8.1; SMTP header-injection guard).
func validateNoInjection(fromName, fromAddress, recipient, subject, replyTo string) string {
	switch {
	case hasCRLF(fromName):
		return "from_name"
	case hasCRLF(fromAddress):
		return "from_address"
	case hasCRLF(recipient):
		return "recipient"
	case hasCRLF(subject):
		return "subject"
	case hasCRLF(replyTo):
		return "reply_to"
	}
	return ""
}

// sendText is the plain-text alternative that goes on the wire (workerproto.Send.Text) for a claimed job:
// the job's rendered_text (frozen at run from the platform's public.job_items.rendered_text), or "" when the
// message has none. NULL, the empty string and a string with no non-whitespace character are ONE meaning,
// "no text part" (Phase 3 close-out B3: a new field cannot be ambiguous), and "" is omitted from the frame
// (`text,omitempty`), so such a message is built by the worker exactly as it always was, byte for byte.
// Anything else is returned VERBATIM: no trimming, no re-wrapping, no normalisation here (the worker owns the
// MIME rendering). services/worker/src/assemble.js textPartOf applies the same rule on its side.
func sendText(rendered *string) string {
	if rendered == nil || strings.TrimSpace(*rendered) == "" {
		return ""
	}
	return *rendered
}

// --- Phase 5 S4 (send_managed_0032, ADR-0019): the List-Unsubscribe pair ---------------------------------------
//
// Mailbox providers require `List-Unsubscribe` and `List-Unsubscribe-Post: List-Unsubscribe=One-Click` (RFC 8058) from a
// bulk sender. The platform writes one per-recipient https URL into public.job_items.unsubscribe_url; POST /v1/run copies it
// into send_managed.jobs.unsubscribe_url; this file turns it into the two headers the worker puts on the message.
//
// These are PROTOCOL constants (a header name, the one fixed value RFC 8058 defines, the RFC 5322 line limit), not tunables:
// there is no operator choice to make about any of them, so there is no config key (CLAUDE.md Rule 1 governs values an operator
// can reasonably retune).
const (
	headerListUnsubscribe     = "List-Unsubscribe"
	headerListUnsubscribePost = "List-Unsubscribe-Post"
	// listUnsubscribePostValue is the fixed RFC 8058 section 3.1 value that tells a mailbox provider the URL accepts the
	// one-click POST.
	listUnsubscribePostValue = "List-Unsubscribe=One-Click"
	// unsubscribeURLScheme: the platform's URL is https, always (a plain http link would put a recipient's one-click token on
	// the wire in the clear).
	unsubscribeURLScheme = "https://"
	// maxHeaderLineOctets is RFC 5322 section 2.1.1's MUST: a line is at most 998 octets, the CRLF excluded. The header is one
	// line whose URL cannot be folded (white space is not allowed inside it, and a fold inside the angle brackets would
	// split the URL), so the URL has to fit: 998 - len("List-Unsubscribe: <") - len(">") octets.
	maxHeaderLineOctets = 998
)

// maxUnsubscribeURLOctets is the longest URL that still gives a legal header line: 998 minus the name, the colon, the space and
// the two angle brackets (978 today).
const maxUnsubscribeURLOctets = maxHeaderLineOctets - len(headerListUnsubscribe) - len(": <>")

// unsubscribeURLRefusal says WHY a stored unsubscribe_url cannot go into a header. The text is a short slug for the Control's
// log keyed by the job id; it NEVER carries the URL (the URL holds a per-recipient capability, and an internal reason is
// never serialized to a client in any case: CLAUDE.md Rule 5).
type unsubscribeURLRefusal struct{ reason string }

func (r *unsubscribeURLRefusal) Error() string { return "unsubscribe_url " + r.reason }

// listUnsubscribeHeaders is the HEADER-SAFE BUILDER of the List-Unsubscribe pair. A NIL url (the column is NULL) returns (nil,
// nil): the message carries neither header, exactly the message this module sent before the column existed. Anything else must be
// a URL that is safe to put on one header line, or the builder REFUSES it and returns no header at all (never half of the pair,
// never a "cleaned" value: a send without a working link is not what the platform asked for, and silently dropping or editing
// the value would hide that):
//
//   - it starts with `https://` and has something after it;
//   - every byte is printable ASCII (0x21-0x7E): so no CR, no LF, no NUL, no tab, no space, no other control character and no
//     DEL (a header-injection value would need one), and nothing outside ASCII (a header is 7-bit text, RFC 5322 section 2.2);
//   - it contains neither `<` nor `>`: the value is written inside one pair of angle brackets, so either would let a value
//     end the URL early and append a second one (RFC 2369 allows several URLs in one header);
//   - the whole header line fits RFC 5322's 998 octets.
//
// The jobs_unsubscribe_url_check CHECK (send_managed_0032) already refuses whitespace, control characters, `<` and `>` at run time;
// this is the second, independent line of defence at the place that actually composes the header (CHECK constraints can be
// dropped or not validated, and a stored value has no history). It is also stricter, on purpose, about what a LINE can carry: the
// CHECK says what the platform may store, this says what can be sent.
//
// A successful result holds EXACTLY two entries, each name once: `List-Unsubscribe: <URL>` and
// `List-Unsubscribe-Post: List-Unsubscribe=One-Click`. The value of the second never depends on the URL.
func listUnsubscribeHeaders(rawURL *string) (map[string]string, *unsubscribeURLRefusal) {
	if rawURL == nil {
		return nil, nil
	}
	u := *rawURL
	switch {
	case u == "":
		return nil, &unsubscribeURLRefusal{"is empty"}
	case len(u) > maxUnsubscribeURLOctets:
		return nil, &unsubscribeURLRefusal{"is too long for one header line"}
	case !strings.HasPrefix(u, unsubscribeURLScheme) || len(u) == len(unsubscribeURLScheme):
		return nil, &unsubscribeURLRefusal{"is not an https URL"}
	}
	for i := 0; i < len(u); i++ {
		switch b := u[i]; {
		case b < 0x21 || b == 0x7f:
			return nil, &unsubscribeURLRefusal{"holds a space or a control character"}
		case b >= 0x80:
			return nil, &unsubscribeURLRefusal{"holds a non-ASCII byte"}
		case b == '<' || b == '>':
			return nil, &unsubscribeURLRefusal{"holds an angle bracket"}
		}
	}
	return map[string]string{
		headerListUnsubscribe:     "<" + u + ">",
		headerListUnsubscribePost: listUnsubscribePostValue,
	}, nil
}

// mergeHeaders copies extra into dst. The two maps never share a name (buildHeaders' set is From, To, Subject, Message-ID, Date,
// Reply-To, and a test pins that it never holds a List-Unsubscribe name in any case), so each header of the pair appears exactly
// once on the wire: a Go map holds one value per key and the worker writes one line per key.
func mergeHeaders(dst, extra map[string]string) {
	for k, v := range extra {
		dst[k] = v
	}
}
