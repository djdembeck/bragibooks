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
 * Remove path-like runs before the fallback phrase tests. A path is data:
 * a directory named `permission denied` or `rate limit` must not be read as
 * the cause of the failure. A run starts at a slash or a drive prefix and
 * ends at a colon followed by whitespace, a quote, a newline, or the end of
 * the text. Spaces stay inside the run because paths may contain them.
 */
function stripPathRuns(text: string): string {
	const out: string[] = [];
	let i = 0;
	while (i < text.length) {
		const startsPath =
			text[i] === '/' || text[i] === '\\' || /^[A-Za-z]:[\\/]/.test(text.slice(i, i + 3));
		if (!startsPath) {
			out.push(text[i]);
			i++;
			continue;
		}
		let j = i;
		while (j < text.length) {
			const c = text[j];
			if (c === '\n' || c === '"' || c === "'") break;
			if (c === ':' && (j + 1 >= text.length || /\s/.test(text[j + 1]))) {
				j++;
				break;
			}
			j++;
		}
		out.push(' ');
		i = j;
	}
	return out.join('');
}

/**
 * Backend-native Go errors: the api layer writes `{"error": "<message>"}`
 * straight from os/exec/DB. Map the actionable ones to a plain sentence and
 * keep the offending path visible so the operator knows which setting to fix.
 * Returns null when the text is not a recognised backend error.
 */
function backendMessage(working: string): string | null {
	// The fallback tests below scan free text, so they read `bare`, where
	// path runs are removed. The path-capturing regexes keep `working`.
	const bare = stripPathRuns(working);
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
	if (/no such file or directory|ENOENT/i.test(bare)) {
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
	if (/permission denied/i.test(bare)) {
		return 'The server has no permission to access that path — check its permissions in Settings.';
	}

	// `not a directory` from the stdlib; `invalid argument` is what
	// readDirectory returns when the path exists but is a file.
	if (/not a directory/i.test(bare) || /^invalid argument$/i.test(working.trim())) {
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
		const bare = stripPathRuns(value);
		if (/rate limit/i.test(bare) || /audiobookdb\s+429\b/i.test(bare)) return true;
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

export function cleanAdbError(message: string): CleanedAdbError {
	const raw = message;
	let working = message;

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

	// Strip frontend/proxy prefixes: `API 502: `, `audiobookdb ...: `
	working = working.replace(/^API \d{3}:\s*/, '');
	working = working.replace(/^audiobookdb [^:]+:\s*/, '');

	// Backend-native Go errors (os/exec) from the API's {"error": "..."} envelope.
	// Checked before the rate limit: an ENOENT/permission path that merely
	// contains "429" is a missing directory, not an upstream limit.
	const backend = backendMessage(working);
	if (backend) {
		return { message: backend, rateLimited: false, needsSettings: true, raw };
	}

	if (isAdbRateLimited(raw)) {
		return {
			message:
				'AudiobookDB rate limit reached — wait a minute and retry, or add an API key in Settings for higher limits (free account).',
			rateLimited: true,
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
					needsSettings: 'needsSettings' in cleaned && cleaned.needsSettings === true
				};
			}
		}
	}
	const msg =
		e instanceof Error ? e.message : typeof e === 'string' ? e : String(e ?? 'Unknown error');
	return cleanAdbError(msg);
}
