/**
 * The jobs this browser tab session queued.
 *
 * The queue page's completion banner is the result of the user's own run:
 * a batch that finished in an earlier session must not be announced when
 * the queue page opens (its failure stays in Recent activity). Every queue
 * action records the job ids it created here, and the banner announces a
 * run only when all of its rows were queued from this tab session.
 *
 * sessionStorage, not localStorage: a new tab or a browser restart is a
 * new session, and a session that has queued nothing starts with no
 * banner. The dismissal marker (which run the user already closed) is the
 * separate, durable piece — see the queue page.
 *
 * Storage can be unavailable (private mode, blocked storage). The helpers
 * then degrade to "nothing recorded", which hides the banner rather than
 * claiming a result from an unrelated run.
 */

const QUEUED_JOBS_KEY = 'bragibooks_queue_session_jobs';

/** One entry per queued book. Bounded so a session that queues hundreds of
 *  books keeps a small marker; ids leave only after many later runs, by
 *  which time their banner has long since been decided. */
const MAX_TRACKED_JOBS = 1000;

/** The recorded job ids; empty when nothing was recorded or storage is
 *  unavailable. Malformed/stale values are ignored, never thrown. */
export function queuedJobIds(): string[] {
	try {
		const raw = sessionStorage.getItem(QUEUED_JOBS_KEY);
		if (!raw) return [];
		const parsed: unknown = JSON.parse(raw);
		if (!Array.isArray(parsed)) return [];
		return parsed.filter((id): id is string => typeof id === 'string' && id !== '');
	} catch {
		return [];
	}
}

/** Record the jobs a queue request created, so the banner can announce
 *  their run after a reload or a navigation within this tab session. */
export function recordQueuedJobs(jobIds: string[]): void {
	const fresh = jobIds.filter((id) => typeof id === 'string' && id !== '');
	if (fresh.length === 0) return;
	try {
		const known = new Set(queuedJobIds());
		for (const id of fresh) known.add(id);
		sessionStorage.setItem(QUEUED_JOBS_KEY, JSON.stringify([...known].slice(-MAX_TRACKED_JOBS)));
	} catch {
		// Storage unavailable — the banner stays live-only for this view.
	}
}

/** True when the run includes a row queued from this tab session, i.e. the
 *  banner would announce the user's own run rather than a stale result.
 *  One row is enough: a reprocess job has no batch id, so its run is the
 *  queue-order adjacency the banner already groups. An empty run never
 *  counts. */
export function runQueuedThisSession(jobIds: string[]): boolean {
	if (jobIds.length === 0) return false;
	const known = new Set(queuedJobIds());
	return jobIds.some((id) => known.has(id));
}
