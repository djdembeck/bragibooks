import { describe, expect, it } from 'vitest';
import { cleanAdbError } from './adbError';

// The job error the API persists when m4b-merge's startup validation fails.
const M4B_MERGE_NOT_WRITABLE =
	'm4b-merge: exit status 1: Error: Completed directory is not writable: Permission denied (os error 13)\n';

describe('cleanAdbError write-permission mapping', () => {
	it('names the completed directory the API probed', () => {
		const cleaned = cleanAdbError(
			'm4b-merge: exit status 1: completed directory "/erotica/completed" is not writable: permission denied'
		);
		expect(cleaned.message).toBe(
			'The server can’t write to "/erotica/completed" — permission denied. Check that the directory is writable by the Bragi Books service.'
		);
		expect(cleaned.needsSettings).toBe(true);
		expect(cleaned.rateLimited).toBe(false);
	});

	it('reports the innermost Go verb+path for a create failure', () => {
		const cleaned = cleanAdbError(
			'create job output dir /erotica/books/job1.tmp: mkdir /erotica/books/job1.tmp: permission denied'
		);
		expect(cleaned.message).toBe(
			'The server can’t write to "/erotica/books/job1.tmp" — permission denied. Check that the directory is writable by the Bragi Books service.'
		);
		expect(cleaned.needsSettings).toBe(true);
	});

	it('still reports a write failure when the child names no path', () => {
		const cleaned = cleanAdbError(M4B_MERGE_NOT_WRITABLE);
		expect(cleaned.message).toBe(
			'The server can’t write to a configured directory — permission denied. Check that the directory is writable by the Bragi Books service.'
		);
		expect(cleaned.message).not.toContain('read');
	});

	it('keeps a not-a-directory cause instead of blaming permissions', () => {
		const cleaned = cleanAdbError(
			'completed directory "/erotica/books/file" is not writable: /erotica/books/file is not a directory'
		);
		expect(cleaned.message).toBe(
			'That path exists but is not a directory — pick a directory in Settings.'
		);
	});

	it('keeps a read-only mount cause', () => {
		const cleaned = cleanAdbError(
			'output directory "/media/books" is not writable: read-only file system'
		);
		expect(cleaned.message).toBe(
			'The server can’t write to "/media/books" — the file system is read-only. Remount it writable or pick another directory in Settings.'
		);
	});

	it('keeps a full-disk cause', () => {
		const cleaned = cleanAdbError(
			'completed directory "/media/books" is not writable: no space left on device'
		);
		expect(cleaned.message).toBe(
			'The server can’t write to "/media/books" — the disk is full. Free space or pick another directory in Settings.'
		);
	});

	it('passes any other write-cause detail through', () => {
		const cleaned = cleanAdbError(
			'output directory "/mnt/nfs" is not writable: input/output error'
		);
		expect(cleaned.message).toBe(
			'The server can’t write to "/mnt/nfs" — input/output error. Check the output and completed directory paths in Settings.'
		);
	});

	it('keeps read denials read-oriented', () => {
		const cleaned = cleanAdbError('cannot read src_dir /input/x: open /input/x: permission denied');
		expect(cleaned.message).toBe(
			'The server can’t read "/input/x" — permission denied. Check that the directory is readable by the Bragi Books service.'
		);
	});

	it('does not blame a directory when the denial names no verb', () => {
		const cleaned = cleanAdbError('the server answered: permission denied');
		expect(cleaned.message).toBe(
			'The server has no permission to access that path — check its permissions in Settings.'
		);
	});

	it('keeps the no-audio rejection for a directory name with punctuation', () => {
		const message =
			"no audio files found in /srv/books/Collector's permission denied: rate limit: the directory contains no .mp3, .m4a, or .m4b files";
		const cleaned = cleanAdbError(`API 400: ${JSON.stringify({ error: message })}`);
		expect(cleaned.message).toBe(message);
		expect(cleaned.rateLimited).toBe(false);
	});

	it('keeps rate-limit detection when the upstream detail mentions a route', () => {
		const cleaned = cleanAdbError(
			'API 502: {"errors":[{"detail":"Requests to /api/books exceeded the rate limit"}]}'
		);
		expect(cleaned.rateLimited).toBe(true);
	});
});

describe('cleanAdbError outage scope', () => {
	it('scopes the AudiobookDB outage copy to proxy/ADB-sourced failures', () => {
		const cases: Array<{
			name: string;
			input: string;
			expectOutage: boolean;
			expectRateLimited: boolean;
		}> = [
			{
				name: 'local 500 keeps its own message (no Settings link)',
				input: 'API 500: {"error":"query books: sql: no rows in result set"}',
				expectOutage: false,
				expectRateLimited: false
			},
			{
				name: 'proxy 502 carries the outage copy and settingsUrl',
				input: 'API 502: {"error":"audiobookdb search: audiobookdb 502: bad gateway"}',
				expectOutage: true,
				expectRateLimited: false
			},
			{
				name: 'proxy 502 get-book frame carries the outage copy',
				input: 'API 502: {"error":"audiobookdb get book: audiobookdb 502: upstream failure"}',
				expectOutage: true,
				expectRateLimited: false
			},
			{
				name: 'transport failure inside the proxy frame carries the outage copy',
				// internal/api/search.go wraps the client error with
				// `audiobookdb search: %v`; the client wraps every transport
				// failure as `audiobookdb request failed: …`, so the frame the
				// API writes is `audiobookdb search: audiobookdb request failed: …`.
				input:
					'API 502: {"error":"audiobookdb search: audiobookdb request failed: dial tcp 10.0.0.5:8443: connect: connection refused"}',
				expectOutage: true,
				expectRateLimited: false
			},
			{
				name: 'ASIN lookup transport failure carries the outage copy',
				input:
					'API 502: {"error":"audiobookdb ASIN lookup: audiobookdb request failed: context deadline exceeded"}',
				expectOutage: true,
				expectRateLimited: false
			},
			{
				name: 'a transport failure on a non-ADB path is NOT an outage',
				input: 'API 502: {"error":"cover request failed (URL details redacted)"}',
				expectOutage: false,
				expectRateLimited: false
			},
			{
				name: '404 body with 502 digits is NOT an outage',
				input: 'API 404: {"error":"no record for B0D502XYZ9"}',
				expectOutage: false,
				expectRateLimited: false
			},
			{
				name: 'rate-limit path is unaffected',
				input: 'API 429: {"error":"audiobookdb search: audiobookdb 429: rate limit reached"}',
				expectOutage: false,
				expectRateLimited: true
			}
		];
		for (const testCase of cases) {
			const cleaned = cleanAdbError(testCase.input);
			const isOutage = cleaned.message.includes('could not be reached');
			expect(isOutage, testCase.name).toBe(testCase.expectOutage);
			expect(cleaned.rateLimited, testCase.name).toBe(testCase.expectRateLimited);
			if (testCase.expectOutage) {
				expect(cleaned.settingsUrl, testCase.name).toBe('/settings');
			}
			// The rate-limit path also carries settingsUrl (the API-key
			// hint); only the non-rate-limit, non-outage cases must not.
			if (!testCase.expectOutage && !testCase.expectRateLimited) {
				expect(cleaned.settingsUrl, testCase.name).toBeUndefined();
			}
		}
	});
});
