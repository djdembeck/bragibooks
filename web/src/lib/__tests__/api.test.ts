import { describe, expect, it } from 'vitest';
import { ApiError, get } from '../api';

/** A minimal Response stub: the api's get() reads status, headers, ok,
 *  text(), and json(). */
function stubResponse(init: {
	status: number;
	headers?: Record<string, string>;
	body?: string;
}): Response {
	const headers = new Headers(init.headers);
	return {
		ok: init.status >= 200 && init.status < 300,
		status: init.status,
		headers,
		text: async () => init.body ?? '',
		json: async () => JSON.parse(init.body ?? '{}')
	} as unknown as Response;
}

describe('ApiError', () => {
	it('carries the parsed Retry-After value', () => {
		const error = new ApiError(429, 'rate limit', 5000);
		expect(error.status).toBe(429);
		expect(error.retryAfterMs).toBe(5000);
		expect(error.message).toContain('rate limit');
	});

	it('defaults retryAfterMs to null', () => {
		const error = new ApiError(502, 'bad gateway');
		expect(error.retryAfterMs).toBeNull();
	});

	it('keeps the cleaned message behavior', () => {
		const error = new ApiError(429, 'audiobookdb search: audiobookdb 429: {"errors":[{"detail":"rate limit reached"}]}');
		expect(error.cleaned.rateLimited).toBe(true);
		expect(error.cleaned.message).toContain('rate limit');
	});
});

describe('get', () => {
	it('parses a numeric Retry-After header into milliseconds', async () => {
		const original = globalThis.fetch;
		globalThis.fetch = async () =>
			stubResponse({ status: 429, headers: { 'Retry-After': '30' }, body: '{"error":"rate limit"}' });
		try {
			await expect(get('/search')).rejects.toMatchObject({ retryAfterMs: 30000 });
		} finally {
			globalThis.fetch = original;
		}
	});

	it('leaves retryAfterMs null when the header is absent', async () => {
		const original = globalThis.fetch;
		globalThis.fetch = async () => stubResponse({ status: 502, body: '{"error":"boom"}' });
		try {
			await expect(get('/search')).rejects.toMatchObject({ retryAfterMs: null });
		} finally {
			globalThis.fetch = original;
		}
	});

	it('parses an HTTP-date Retry-After header into milliseconds', async () => {
		// RFC 9110 permits an HTTP-date as well as a delay in seconds. The
		// proxy forwards the header verbatim, so the client must honor the
		// upstream deadline instead of dropping it.
		const original = globalThis.fetch;
		globalThis.fetch = async () =>
			stubResponse({ status: 429, headers: { 'Retry-After': 'Thu, 01 Dec 2028 16:41:10 GMT' }, body: '{}' });
		try {
			const error = await get('/search').catch((e: unknown) => e);
			expect(error).toBeInstanceOf(ApiError);
			expect((error as ApiError).retryAfterMs).toBeCloseTo(
				Date.parse('Thu, 01 Dec 2028 16:41:10 GMT') - Date.now(),
				-3
			);
		} finally {
			globalThis.fetch = original;
		}
	});

	it('reads a past HTTP-date Retry-After as zero', async () => {
		const original = globalThis.fetch;
		globalThis.fetch = async () =>
			stubResponse({ status: 429, headers: { 'Retry-After': 'Thu, 01 Dec 2022 16:41:10 GMT' }, body: '{}' });
		try {
			await expect(get('/search')).rejects.toMatchObject({ retryAfterMs: 0 });
		} finally {
			globalThis.fetch = original;
		}
	});

	it('leaves retryAfterMs null for an unparseable header', async () => {
		const original = globalThis.fetch;
		globalThis.fetch = async () =>
			stubResponse({ status: 429, headers: { 'Retry-After': 'soon' }, body: '{}' });
		try {
			await expect(get('/search')).rejects.toMatchObject({ retryAfterMs: null });
		} finally {
			globalThis.fetch = original;
		}
	});
});