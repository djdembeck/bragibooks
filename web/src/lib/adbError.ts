/**
 * Central cleaner for errors surfaced from the AudiobookDB pipeline.
 *
 * Raw messages look like:
 *   `API 502: audiobookdb get book: audiobookdb 429: {"errors":[{...}]}`
 * — a frontend prefix, the Go proxy's context, the upstream status, and
 * a JSON:API body. Operators should never see the JSON.
 */

export interface CleanedAdbError {
	/** One human sentence; never JSON. */
	message: string;
	/** True when the upstream limit is the ADB rate limit (429). */
	rateLimited: boolean;
	/** True when the fix lives in the Settings page (bad path, binary, API key). */
	needsSettings?: boolean;
	/** Where the fix lives, when the sentence names it: the error block links
	 *  it instead of leaving the operator to find it. */
	settingsUrl?: string;
	/** The original message, for "Technical detail" expandables. */
	raw: string;
}

const JSON_BODY_RE = /\{[\s\S]*\}/;

function extractJson(text: string): Record<string, unknown> | null {
	const m = text.match(JSON_BODY_RE);
	if (!m) return null;
	try {
		const parsed = JSON.parse(m[0]) as Record<string, unknown>;
		return parsed && typeof parsed === 'object' ? parsed : null;
	} catch {
		return null;
	}
}

/** Walk a JSON:API errors[] body to its most human entry. */
function jsonApiMessage(body: Record<string, unknown>): string | null {
	const errors = body.errors;
	if (!Array.isArray(errors) || errors.length === 0) return null;
	const first = errors[0] as Record<string, unknown>;
	const detail = typeof first.detail === 'string' ? first.detail : '';
	const title = typeof first.title === 'string' ? first.title : '';
	return detail.trim() || title.trim() || null;
}

/**
 * Backend-native Go errors: the api layer writes `{"error": "<message>"}`
 * straight from os/exec/DB. Map the actionable ones to a plain sentence and
 * keep the offending path visible so the operator knows which setting to fix.
 * Returns null when the text is not a recognised backend error.
 */
function backendMessage(working: string): string | null {
	// ENOENT, in any verb-prefixed form the stdlib uses:
	//   `stat /input: no such file or directory`
	//   `cannot read src_dir /x: open /x: no such file or directory`
	// Path must not contain ':' so the leading `cannot read src_dir ...:` frame
	// is skipped and the innermost verb+path wins.
	const missing = working.match(
		/(?:stat|open|read|lstat|readdirent|chdir)\s+([^:]+):\s*(?:no such file or directory|ENOENT)/i
	);
	if (missing) {
		return `Source directory "${missing[1].trim()}" is not found on the server — check the path in Settings.`;
	}
	if (/no such file or directory|ENOENT/i.test(working)) {
		return 'A file the server needed is missing — check the configured paths in Settings.';
	}

	const denied = working.match(
		/(?:stat|open|read|lstat|readdirent|chdir)\s+([^:]+):\s*permission denied/i
	);
	if (denied) {
		return `The server can’t read "${denied[1].trim()}" — permission denied. Check that the directory is readable by the Bragi Books service.`;
	}
	// Write/create failures. The API names the setting it probed
	// (`completed directory "/x" is not writable: permission denied`), while
	// m4b-merge reports `... is not writable` with no path. The cause after
	// the colon decides the sentence: only a real permission denial gets the
	// permissions advice — a regular file, a read-only mount, or a full disk
	// keeps its cause, since changing permissions cannot fix those.
	const notWritable = working.match(/(?:"([^"]+)"|'([^']+)')?\s*is not writable:?\s*([^\n]*)/i);
	if (notWritable) {
		const path = (notWritable[1] ?? notWritable[2] ?? '').trim();
		const cause = notWritable[3].trim();
		const target = path ? `"${path}"` : 'a configured directory';
		if (/permission denied|EACCES/i.test(cause)) {
			return `The server can’t write to ${target} — permission denied. Check that the directory is writable by the Bragi Books service.`;
		}
		if (/not a directory|ENOTDIR/i.test(cause)) {
			return 'That path exists but is not a directory — pick a directory in Settings.';
		}
		if (/read-only file system|EROFS/i.test(cause)) {
			return `The server can’t write to ${target} — the file system is read-only. Remount it writable or pick another directory in Settings.`;
		}
		if (/no space left on device|ENOSPC|quota exceeded|EDQUOT/i.test(cause)) {
			return `The server can’t write to ${target} — the disk is full. Free space or pick another directory in Settings.`;
		}
		return `The server can’t write to ${target}${cause ? ` — ${cause}` : ''}. Check the output and completed directory paths in Settings.`;
	}
	const writeDenied = working.match(
		/(?:mkdir|create|rename|write|chmod|remove)\s+([^:]+):\s*permission denied/i
	);
	if (writeDenied) {
		return `The server can’t write to "${writeDenied[1].trim()}" — permission denied. Check that the directory is writable by the Bragi Books service.`;
	}
	if (/permission denied/i.test(working)) {
		return 'The server has no permission to access that path — check its permissions in Settings.';
	}

	// `not a directory` from the stdlib; `invalid argument` is what
	// readDirectory returns when the path exists but is a file.
	if (/not a directory/i.test(working) || /^invalid argument$/i.test(working.trim())) {
		return 'That path exists but is not a directory — pick a directory in Settings.';
	}

	if (
		/executable file not found|m4b-merge binary not found|m4b-merge start: exec|exec: .*not found/i.test(
			working
		)
	) {
		return 'The m4b-merge tool is not installed or not on the server’s PATH — set the correct binary path in Settings.';
	}

	return null;
}

/**
 * The proxy's `audiobookdb 429:` frame and the JSON:API "rate limit" body
 * title are the two signals that the upstream limiter fired. A bare "429"
 * elsewhere (a path, a count, a timestamp) is not.
 */
function isAdbRateLimited(text: string): boolean {
	const body = extractJson(text);
	const walk = (value: string) => {
		if (/rate limit/i.test(value) || /audiobookdb\s+429\b/i.test(value)) return true;
		const inner = extractJson(value);
		if (inner) {
			const msg = jsonApiMessage(inner);
			if (msg && walk(msg)) return true;
			const detail = inner.error ?? inner.detail ?? inner.message;
			if (typeof detail === 'string' && detail && walk(detail)) return true;
		}
		return false;
	};
	if (walk(text)) return true;
	return body ? walk(JSON.stringify(body)) : false;
}

/** Recognized AudiobookDB frames, anchored as a leading prefix: the proxy's
 *  context wrapper, the client's request wrapper, and the status frames the
 *  client embeds. Anchoring matters: a LOCAL error that merely QUOTES one of
 *  these frames in its detail (a 500 whose body echoes `invalid status
 *  filter: audiobookdb 503:`) must not be classified from the quoted text. */
const ADB_FRAME_RE = /^(?:audiobookdb\s+)+(?:\d{3}|search|get book|get release|ASIN lookup|request failed):/i;

/** The status frame the client embeds inside its request wrappers
 *  (`audiobookdb search: audiobookdb 502: …`), recognized at the leading
 *  edge of a segment only. The leading \s* tolerates the space that
 *  follows the wrapper frame's colon (the slice starts there). The
 *  repeated `audiobookdb` prefix tolerates the doubled frame the wire
 *  carries (`audiobookdb audiobookdb 429: …`): writeUpstreamRateLimit
 *  formats `audiobookdb %s: %v` with context `audiobookdb search`, and
 *  the client's StatusError adds its own frame, so the doubled prefix
 *  would otherwise defeat the anchored match. */
const ADB_STATUS_FRAME_RE = /^\s*(?:audiobookdb\s+)+(\d{3})\b/i;

export function cleanAdbError(message: string): CleanedAdbError {
	const raw = message;
	let working = message;

	// Decode the outer API envelope FIRST (the `API <code>: <body>` wrapper
	// and its JSON `error` field), then recognize the AudiobookDB frames
	// ONLY as leading prefixes of the resulting text. A frame that sits
	// anywhere else — inside a local error's detail text — is a quotation,
	// not the origin: the frame scan stays anchored, so a local 500 that
	// quotes `audiobookdb 503:` keeps its own classification. The envelope
	// decode applies ONLY when the text starts with the `API <code>:`
	// wrapper: a bare JSON body (the proxy's `{"errors":[…]}` detail) must
	// not be unwrapped here, or the frame behind it is lost.
	if (/^API \d{3}:\s*/.test(working)) {
		// The envelope body is the text IMMEDIATELY after the prefix: a
		// JSON match anywhere in the text would grab a nested JSON:API body
		// that sits behind an AudiobookDB frame, and the frame would be
		// lost before it is recognized.
		const afterPrefix = working.replace(/^API \d{3}:\s*/, '');
		// The end-anchored test must tolerate the trailing newline every Go
		// error body carries: the API layer writes each body with
		// json.Encoder.Encode and passes res.text() untrimmed, so a real
		// envelope is `{"error":"…"}\n`. A `$` that demands the text end at
		// `}` would defeat the decode on every such body (the wrapped 404/410
		// would fall to the outage copy, the 429/401/403 would lose their
		// classification). Trim trailing whitespace before the anchored test.
		const envelope = /^[\s\S]*?\{[\s\S]*\}\s*$/.test(afterPrefix)
			? extractJson(afterPrefix)
			: null;
		if (envelope && /^\s*\{/.test(afterPrefix)) {
			const inner = envelope.error ?? envelope.detail ?? envelope.message;
			if (typeof inner === 'string' && inner.trim()) {
				working = inner.trim();
			} else if (jsonApiMessage(envelope)) {
				working = jsonApiMessage(envelope)!;
			}
		}
	}
	// Strip the API prefix so the frame is at the leading edge. The
	// `audiobookdb …:` frame strip happens AFTER the frame recognition
	// below: stripping it first would expose an inner status frame as a
	// wrapper frame and lose the wrapper's context.
	working = working.replace(/^API \d{3}:\s*/, '');

	// Recognize the AudiobookDB frame at the leading edge. The frame is
	// EITHER a wrapper (`audiobookdb search:`, `audiobookdb get book:`)
	// OR a status frame (`audiobookdb 404:`). A status frame carries the
	// status directly; a wrapper frame's status is the next nested status
	// frame. Anchored: a quoted frame inside a detail never matches.
	const frame = ADB_FRAME_RE.exec(working);
	let innerStatus: number | null = null;
	if (frame) {
		// A status frame IS the status: `audiobookdb 404: …`. The repeated
		// prefix tolerates the doubled form the wire carries
		// (`audiobookdb audiobookdb 429: …`): the leading frame was already
		// matched by ADB_FRAME_RE, so the status read here must accept the
		// same doubled prefix or the doubled 429 frame reads as a wrapper.
		const directStatus = /^(?:audiobookdb\s+)+(\d{3})\b/i.exec(frame[0]);
		if (directStatus) {
			innerStatus = Number(directStatus[1]);
		} else if (!/^audiobookdb request failed:/i.test(frame[0])) {
			// A wrapper frame: read the status from the nested status frame
			// right after it, at the detail boundary. The `request failed`
			// wrapper is a TRANSPORT failure: it carries no upstream status,
			// so a status frame quoted inside its detail is a quotation, not
			// the origin's status.
			const rest = working.slice(frame[0].length);
			const statusMatch = ADB_STATUS_FRAME_RE.exec(rest);
			if (statusMatch) innerStatus = Number(statusMatch[1]);
		}
	}
	// A recognized leading frame, or null. Downstream gates compare this
	// against null (a boolean would make every `!== null` check true).
	const proxyFrame: RegExpExecArray | null = frame;

	// Strip the leading frame prefix (wrapper or status) for the display
	// text: the operator sees the detail, not the frame. The repeated
	// prefix tolerates the doubled form the wire carries
	// (`audiobookdb audiobookdb search: …`), so the doubled prefix does not
	// leak into the operator's message.
	working = working.replace(/^(?:audiobookdb\s+)+[^:]+:\s*/, '');

	// Nested bodies: the proxy wraps upstream text in {"error": "<text>"},
	// and that text may itself carry a JSON:API body.
	for (let i = 0; i < 3; i++) {
		const body = extractJson(working);
		if (!body) break;
		const api = jsonApiMessage(body);
		if (api) {
			working = api;
			continue;
		}
		const inner = body.error ?? body.detail ?? body.message;
		if (typeof inner === 'string' && inner.trim()) {
			working = inner;
			continue;
		}
		break;
	}

	// The queue pre-pass rejection (StartProcessing) is already an operator
	// sentence, and the directory inside it is data. Match the fixed frame
	// before the heuristics below: a path may contain punctuation or words
	// such as "permission denied" or "rate limit", and must not be read as
	// the cause. Keep this in step with the message written in
	// internal/api/processing.go (StartProcessing).
	if (/^no audio files found in [\s\S]+: the directory contains no \.mp3, \.m4a, or \.m4b files$/.test(working)) {
		return { message: working, rateLimited: false, raw };
	}

	// Backend-native Go errors (os/exec) from the API's {"error": "..."} envelope.
	// Checked before the rate limit: an ENOENT/permission path that merely
	// contains "429" is a missing directory, not an upstream limit. Gated on
	// NO recognized leading AudiobookDB frame: once a frame is present, the
	// upstream status owns the classification — a framed 404/429 whose detail
	// happens to carry filesystem wording ("file not found", "permission
	// denied") is an upstream outcome, not a local filesystem error, and must
	// not receive local-FS Settings advice.
	const backend = proxyFrame === null ? backendMessage(working) : null;
	if (backend) {
		return { message: backend, rateLimited: false, needsSettings: true, raw };
	}

	// The upstream limiter fired: the rate-limit path owns the row. An inner
	// 429 (captured from the frame) is the rate limit. Otherwise keep the
	// existing behavior: a bare 5xx with no ADB frame whose body trips the
	// rate-limit classifier (a "rate limit" detail, or an `audiobookdb 429`
	// frame buried in the detail) is still a rate limit. The detail text only
	// reaches this fallback when there is NO recognized ADB frame to decide
	// from; it never overrides a frame's own status below.
	// The frameless fallback only fires when NO AudiobookDB frame appears
	// anywhere in the text: a local error that QUOTES a frame in its detail
	// (a 500 echoing `invalid status filter: audiobookdb 503: rate limit
	// reached`) is not a rate limit.
	if (innerStatus === 429 || (proxyFrame === null && !/(?:audiobookdb\s+)+(?:\d{3}|search|get book|get release|ASIN lookup|request failed):/i.test(raw) && isAdbRateLimited(raw))) {
		return {
			message:
				'AudiobookDB rate limit reached — wait a minute and retry, or add an API key in Settings for higher limits (free account).',
			rateLimited: true,
			settingsUrl: '/settings',
			raw
		};
	}

	// An ADB frame carries a recognized upstream status. A 404 or 410 (Gone)
	// is a MISSING RECORD, not an unreachable service: it reads as a plain
	// message with no outage copy and no Settings link. Any OTHER 4xx (a 400
	// malformed request, and 401/403 whose wrapped handling is below) is NOT
	// a missing record: the proxy wraps every upstream StatusError the same
	// way, so labeling them "record not found" would be false copy for an
	// auth failure and would drop the Settings recovery target. A 5xx (or a
	// transport failure, which carries no status) inside the frame IS an
	// outage. The detail text is display-only; it never decides where the
	// error originated.
	if (proxyFrame !== null && (innerStatus === 404 || innerStatus === 410)) {
		// Keep the detail the unwrap loop already extracted: a wrapped
		// 410's JSON:API body ("This edition was removed…") is replaced by
		// its plain detail sentence above, so re-parsing `working` as JSON
		// would find nothing and drop the detail the loop kept. Return it
		// whenever it is a usable sentence; only fall back to the generic
		// message when no detail survived. The non-JSON arm strips the
		// nested status frame first: the wrapper frame was already stripped
		// above, but the wrapped 404/410 detail still begins with its own
		// `audiobookdb 404:` frame (e.g. `audiobookdb 410: this edition was
		// removed`), and that raw frame must never reach the operator.
		const body = extractJson(working);
		const detail = body
			? jsonApiMessage(body)
			: working.replace(/^audiobookdb\s+\d{3}:\s*/i, '').trim();
		return { message: detail || 'AudiobookDB record not found.', rateLimited: false, raw };
	}

	// The API key was rejected. The proxy wraps every upstream StatusError
	// (including 401/403) as an HTTP 502, so the captured inner status
	// decides: a wrapped 401/403 is an API-key rejection, NOT an outage —
	// the service RESPONDED. Reserve "could not be reached" for transport
	// failures and upstream 5xx.
	if (proxyFrame !== null && (innerStatus === 401 || innerStatus === 403)) {
		return {
			message:
				'AudiobookDB rejected the API key or the account’s access — check the key in Settings.',
			rateLimited: false,
			needsSettings: true,
			settingsUrl: '/settings',
			raw
		};
	}

	// Any OTHER framed upstream 4xx (a 400 malformed request, a 422
	// validation failure) is a REQUEST REJECTION, not an outage: the
	// service responded and rejected the request itself. The detail the
	// unwrap loop extracted explains what to correct, so it stays visible
	// instead of being thrown away behind outage copy with a Settings
	// link that cannot fix a rejected request. Retry and status checks
	// cannot fix it either, so no retry guidance is offered.
	if (proxyFrame !== null && innerStatus !== null && innerStatus >= 400 && innerStatus < 500) {
		// The nested status frame the unwrap loop kept (`audiobookdb 400: …`)
		// must not leak into the operator's message: strip it, like the
		// 404/410 branch does. A JSON:API body was already replaced by its
		// plain detail above, so only the raw frame remains to strip.
		const detail = working.replace(/^(?:audiobookdb\s+)+\d{3}:\s*/i, '').trim();
		return {
			message: detail
				? `AudiobookDB rejected the request — ${detail}`
				: 'AudiobookDB rejected the request.',
			rateLimited: false,
			raw
		};
	}

	// The upstream itself failed (a 5xx from AudiobookDB, or a proxy that
	// could not reach it): never render the raw envelope text. The operator
	// can only retry, so the sentence says so. The sentence is only true when
	// the failure carries AudiobookDB context: the API's OWN 5xx endpoints
	// (query books 500, engine preview 502) are local failures the Settings
	// link does not fix, and a bare 502/503/504 digit can sit inside an
	// unrelated body (a 404 "no record for B0D502…" trips a bare digit
	// match). The proxy's `audiobookdb <verb>:` frame names the failed
	// request and is the upstream signal; the status only confirms it.
	// The proxy's frame names the request (`audiobookdb search:`,
	// `audiobookdb ASIN lookup:`). A transport failure inside the ADB client
	// (client.go wraps every request error as `audiobookdb request failed: …`)
	// arrives INSIDE that frame, so the proxy context may already be stripped
	// when the message is cleaned: recognize the inner frame too, or the raw
	// transport text reaches the operator instead of the recovery copy.
	const adbProxyFrame = 
		/^audiobookdb (?:\d{3}|search|get book|get release|ASIN lookup|request failed):/i.test(working);
	if (proxyFrame !== null || adbProxyFrame) {
		return {
			message: 'AudiobookDB could not be reached — retry, or check its status in Settings.',
			// A structured recovery target: the sentence names Settings, and
			// the row's error block can link it instead of leaving the
			// operator to find it.
			settingsUrl: '/settings',
			rateLimited: false,
			raw
		};
	}

	if (/cannot unmarshal|json: /i.test(working)) {
		return {
			message: 'AudiobookDB returned a record the pipeline couldn’t read — try Custom search below.',
			rateLimited: false,
			raw
		};
	}

	// Anything still JSON-looking is a failure of the walker — say so plainly.
	if (working.includes('{') && working.includes('"')) {
		return {
			message: 'AudiobookDB returned an unexpected error — retry, or check Status in Settings.',
			rateLimited: false,
			raw
		};
	}

	if (working.length > 200) working = `${working.slice(0, 200)}…`;
	return { message: working, rateLimited: false, raw };
}

/**
 * Normalise anything a catch block can receive into a CleanedAdbError.
 * Prefers the cleaned result already attached to an ApiError (see api.ts)
 * so the original raw payload survives; falls back to cleaning the message.
 */
export function toCleanedError(e: unknown): CleanedAdbError {
	if (e && typeof e === 'object' && 'cleaned' in e) {
		const cleaned: unknown = e.cleaned;
		if (cleaned && typeof cleaned === 'object' && 'message' in cleaned && 'raw' in cleaned) {
			const { message, raw } = cleaned;
			if (typeof message === 'string' && typeof raw === 'string') {
				return {
					message,
					raw,
					rateLimited: 'rateLimited' in cleaned && cleaned.rateLimited === true,
					needsSettings: 'needsSettings' in cleaned && cleaned.needsSettings === true,
					settingsUrl:
						'settingsUrl' in cleaned && typeof cleaned.settingsUrl === 'string'
							? cleaned.settingsUrl
							: undefined
				};
			}
		}
	}
	const msg =
		e instanceof Error ? e.message : typeof e === 'string' ? e : String(e ?? 'Unknown error');
	return cleanAdbError(msg);
}
