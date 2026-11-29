import { describe, expect, it } from 'vitest';
import {
	cancelDispatch,
	newPreviewBatchState,
	plan,
	settle,
	type PreviewBatchState
} from '../previewBatch';

function state(): PreviewBatchState {
	return newPreviewBatchState();
}

function wanted(...ids: number[]): Map<number, string> {
	return new Map(ids.map((id) => [id, `payload-${id}`]));
}

describe('plan', () => {
	it('dispatches up to the concurrency cap and queues the rest', () => {
		const s = state();
		const d = plan(s, wanted(1, 2, 3, 4, 5), 3);
		expect(d.map((x) => x.id).sort((a, b) => a - b)).toEqual([1, 2, 3]);
		expect(s.inFlight).toEqual(new Set([1, 2, 3]));
		expect(s.queue).toEqual(new Set([4, 5]));
		expect(s.previews).toEqual({ 1: '', 2: '', 3: '' });
	});

	it('advances the queue by one slot as requests settle', () => {
		const s = state();
		plan(s, wanted(1, 2, 3, 4), 3);
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'a.m4b' });
		const d = plan(s, wanted(1, 2, 3, 4), 3);
		// id 1 is settled: its value stands, and id 4 takes the freed slot.
		expect(d.map((x) => x.id)).toEqual([4]);
		expect(s.previews[1]).toBe('a.m4b');
		expect(s.inFlight).toEqual(new Set([2, 3, 4]));
	});

	it('keeps a settled value standing while its payload is unchanged', () => {
		const s = state();
		plan(s, wanted(1), 3);
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'a.m4b' });
		const d = plan(s, wanted(1), 3);
		expect(d).toEqual([]);
		expect(s.previews[1]).toBe('a.m4b');
	});

	it('re-requests an id whose payload changed while its value stood', () => {
		const s = state();
		plan(s, wanted(1), 3);
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'a.m4b' });
		const d = plan(s, new Map([[1, 'payload-1-v2']]), 3); // new payload
		expect(d.map((x) => x.payload)).toEqual(['payload-1-v2']);
		// The stale value is replaced by a pending slot until the new fetch lands.
		expect(s.previews[1]).toBe('');
	});

	it('clears a stale settled path when the payload changes under a saturated cap', () => {
		const s = state();
		// Dispatch ids 1, 2, 3 (cap 3); id 4 waits in the queue.
		plan(s, wanted(1, 2, 3, 4), 3);
		// Settle id 1 to a real path, then re-plan so id 4 takes the freed
		// slot: the cap is now SATURATED with 2, 3, 4 in flight, and id 1 is
		// settled (not in flight) with a visible path.
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'a.m4b' });
		plan(s, wanted(1, 2, 3, 4), 3);
		expect(s.inFlight).toEqual(new Set([2, 3, 4]));
		expect(s.previews[1]).toBe('a.m4b');
		// Now id 1's payload changes while NO request for it is in flight:
		// the replacement is queued, but under the saturated cap it cannot
		// dispatch.
		const d = plan(
			s,
			new Map([
				[1, 'payload-1-v2'],
				[2, 'payload-2'],
				[3, 'payload-3'],
				[4, 'payload-4']
			]),
			3
		);
		// id 1 is queued, not dispatched (the cap is full of 2, 3, 4).
		expect(d).toEqual([]);
		// The STALE settled path must be cleared, not left visible: a
		// nonempty previews[1] would let Save see a settled name that does
		// not belong to the current payload.
		expect(s.previews[1]).toBe('');
		// Free a slot (id 2 settles): the queued replacement for id 1
		// dispatches, and on settle the NEW path lands.
		settle(s, 2, 'payload-2', 1, { ok: true, value: 'b.m4b' });
		const d2 = plan(
			s,
			new Map([
				[1, 'payload-1-v2'],
				[2, 'payload-2'],
				[3, 'payload-3'],
				[4, 'payload-4']
			]),
			3
		);
		expect(d2.map((x) => x.payload)).toEqual(['payload-1-v2']);
		expect(s.previews[1]).toBe('');
	});

	it('does not carry a failure streak into a changed payload', () => {
		const s = state();
		// Fail payload-1 twice: a persistent failure streak accumulates.
		plan(s, wanted(1), 3);
		settle(s, 1, 'payload-1', 1, { ok: false });
		expect(s.failCount.get(1)).toBe(1);
		const d1 = plan(s, wanted(1), 3);
		expect(d1.map((x) => x.payload)).toEqual(['payload-1']);
		settle(s, 1, 'payload-1', 2, { ok: false });
		expect(s.failCount.get(1)).toBe(2);
		// The payload changes (a new edition): the old edition's failure
		// streak must NOT carry over — the new payload starts at zero, so it
		// dispatches immediately (no inherited backoff).
		const d2 = plan(s, new Map([[1, 'payload-1-v2']]), 3);
		expect(s.failCount.get(1)).toBeUndefined();
		expect(d2.map((x) => x.payload)).toEqual(['payload-1-v2']);
		// A single failure of the NEW payload is a fresh streak (count 1),
		// not the inherited 2.
		settle(s, 1, 'payload-1-v2', d2[0].gen, { ok: false });
		expect(s.failCount.get(1)).toBe(1);
	});

	it('lets a valid current preview stand while a superseded request is outstanding', () => {
		const s = state();
		// Dispatch A; it stays OUTSTANDING (never settles until the end).
		const da = plan(s, new Map([[1, 'A']]), 3);
		expect(da.map((x) => x.payload)).toEqual(['A']);
		// Switch to B while A is in flight: B requeues and dispatches.
		const db = plan(s, new Map([[1, 'B']]), 3);
		expect(db.map((x) => x.payload)).toEqual(['B']);
		// B settles successfully (A is still outstanding).
		settle(s, 1, 'B', db[0].gen, { ok: true, value: 'b.m4b' });
		// The id is still inFlight (A outstanding), but B's valid path
		// STANDS: plan with B wanted does NOT re-dispatch and does NOT clear
		// the path (the older A request is a no-op on settle).
		const d = plan(s, new Map([[1, 'B']]), 3);
		expect(d).toEqual([]);
		expect(s.previews[1]).toBe('b.m4b');
		// The late A settle must not disturb B's settled path.
		settle(s, 1, 'A', da[0].gen, { ok: true, value: 'a.m4b' });
		expect(s.previews[1]).toBe('b.m4b');
		expect(s.inFlight).toEqual(new Set());
	});

	it('keeps a failure streak across replans while a superseded request is outstanding', () => {
		const s = state();
		// Dispatch A; it stays OUTSTANDING (never settles).
		const da = plan(s, new Map([[1, 'A']]), 3);
		// Switch to B while A is in flight: B dispatches.
		const db = plan(s, new Map([[1, 'B']]), 3);
		// B fails (A still outstanding).
		settle(s, 1, 'B', db[0].gen, { ok: false });
		expect(s.failCount.get(1)).toBe(1);
		// Replan with B wanted: the id is inFlight (A outstanding) but this
		// is a SAME-payload retry (payloadFor === B), so the failure streak
		// is NOT reset by the in-flight branch. B re-dispatches under spare
		// capacity.
		const d2 = plan(s, new Map([[1, 'B']]), 3);
		expect(d2.map((x) => x.payload)).toEqual(['B']);
		expect(s.failCount.get(1)).toBe(1); // streak preserved
		// B fails again: the persistent threshold (2) is reached.
		settle(s, 1, 'B', d2[0].gen, { ok: false });
		expect(s.failCount.get(1)).toBe(2);
		// Replan: the streak (2) survives the in-flight branch (same-payload
		// retry), so the persistent-failure threshold remains reachable.
		const d3 = plan(s, new Map([[1, 'B']]), 3);
		expect(d3.map((x) => x.payload)).toEqual(['B']);
		expect(s.failCount.get(1)).toBe(2); // streak preserved
	});

	it('lets a failed current payload retry while a superseded request is outstanding', () => {
		const s = state();
		// Dispatch payload A; it stays OUTSTANDING (never settles yet).
		const da = plan(s, new Map([[1, 'A']]), 3);
		expect(da.map((x) => x.payload)).toEqual(['A']);
		// The payload switches to B while A is in flight: B requeues and
		// dispatches (A's superseded request is still outstanding, under one
		// slot).
		const db = plan(s, new Map([[1, 'B']]), 3);
		expect(db.map((x) => x.payload)).toEqual(['B']);
		// B FAILS (owning settle). A is still outstanding (inFlight keeps 1).
		settle(s, 1, 'B', db[0].gen, { ok: false });
		expect(s.inFlight).toEqual(new Set([1]));
		// The failed CURRENT payload B must NOT be mistaken for an in-flight
		// request: with spare capacity, plan requeues/dispatches B again (it
		// is not skipped).
		const db2 = plan(s, new Map([[1, 'B']]), 3);
		expect(db2.map((x) => x.payload)).toEqual(['B']);
		// The LATE A settle (superseded) must not disturb B's retry: it is a
		// state no-op (not the latest generation), B stays in flight, and the
		// id is not requeued.
		settle(s, 1, 'A', da[0].gen, { ok: true, value: 'a.m4b' });
		expect(s.inFlight).toEqual(new Set([1]));
		expect(s.previews[1]).toBe('');
		const db3 = plan(s, new Map([[1, 'B']]), 3);
		expect(db3).toEqual([]);
	});

	it('keeps the newer generation slot when an older generation settles', () => {
		const s = state();
		plan(s, wanted(1), 3); // gen 1 in flight for payload-1
		// The payload changes while gen 1 is in flight: the id requeues and
		// gen 2 takes a slot for the fresh payload. The id now has TWO
		// requests outstanding under ONE slot.
		const d = plan(s, new Map([[1, 'payload-1-v2']]), 3);
		expect(d.map((x) => x.payload)).toEqual(['payload-1-v2']);
		expect(s.inFlight).toEqual(new Set([1]));
		// Gen 1 finally resolves: it must NOT paint and must NOT release
		// the slot the newer dispatch owns — its request is still
		// outstanding, so the id's one slot stays counted.
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'STALE.m4b' });
		expect(s.previews[1]).toBe(''); // newer slot untouched, not STALE
		expect(s.inFlight).toEqual(new Set([1])); // slot RETAINED
		// The slot stands for the in-flight replacement: no re-dispatch.
		const d2 = plan(s, new Map([[1, 'payload-1-v2']]), 3);
		expect(d2).toEqual([]);
		// The replacement (dispatch gen 3) settles: the value lands and
		// the slot is released.
		settle(s, 1, 'payload-1-v2', 3, { ok: true, value: 'NEW.m4b' });
		expect(s.previews[1]).toBe('NEW.m4b');
		expect(s.inFlight).toEqual(new Set());
	});

	it('requeues a failed fetch so it retries on the next plan', () => {
		const s = state();
		plan(s, wanted(1), 3);
		settle(s, 1, 'payload-1', 1, { ok: false });
		expect(s.previews).toEqual({});
		expect(s.inFlight).toEqual(new Set());
		const d = plan(s, wanted(1), 3);
		expect(d.map((x) => x.id)).toEqual([1]);
	});

	it('prunes ids that are no longer wanted before deferring', () => {
		const s = state();
		plan(s, wanted(1, 2, 3, 4, 5), 3); // in flight 1,2,3; queued 4,5
		// id 2 (in flight) and id 4 (queued) disappear; id 2's response lands.
		settle(s, 2, 'payload-2', 1, { ok: true, value: 'b.m4b' });
		const d = plan(s, wanted(1, 3, 5), 3);
		// id 4 is gone (pruned, not dispatched); the freed slot goes to id 5.
		expect(d.map((x) => x.id)).toEqual([5]);
		expect(s.inFlight).toEqual(new Set([1, 3, 5]));
		expect(s.queue).toEqual(new Set());
		expect(s.previews[2]).toBeUndefined();
	});
});

describe('settle', () => {
	it('lands a response only for the payload the request was made for', () => {
		const s = state();
		plan(s, wanted(1), 3);
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'a.m4b' });
		expect(s.previews[1]).toBe('a.m4b');
	});

	it('re-dispatches a superseded id once its original payload is wanted again', () => {
		const s = state();
		plan(s, new Map([[1, 'p-1']]), 1); // id 1 dispatched, gen 1
		// The payload changes while in flight: gen bumped to 2, the
		// replacement cannot dispatch (cap saturated by the in-flight
		// request).
		const d2 = plan(s, new Map([[1, 'p-1-v2'], [2, 'p-2']]), 1);
		expect(d2).toEqual([]);
		// Re-plan with the same new payload: gen bumped to 3, still no
		// dispatch.
		const d3 = plan(s, new Map([[1, 'p-1-v2'], [2, 'p-2']]), 1);
		expect(d3).toEqual([]);
		// The superseded gen-1 request settles: it must not paint, and the
		// pending slot is dropped.
		settle(s, 1, 'p-1', 1, { ok: true, value: 'STALE.m4b' });
		expect(s.previews[1]).not.toBe('STALE.m4b');
		expect(s.inFlight).toEqual(new Set());
		// The payload reverts: the id must be re-dispatched, not treated
		// as already settled by a leftover payload record.
		const d4 = plan(s, new Map([[1, 'p-1']]), 1);
		expect(d4.map((x) => x.id)).toEqual([1]);
	});

	it('releases the slot when the id was wanted at dispatch but is not anymore', () => {
		const s = state();
		plan(s, wanted(1), 3);
		plan(s, wanted(2), 3); // id 1 no longer wanted; its slot is freed
		expect(s.inFlight).toEqual(new Set([2]));
		// The in-flight gen-1 response for id 1 must not resurrect it.
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'a.m4b' });
		expect(s.previews[1]).toBeUndefined();
		expect(s.inFlight).toEqual(new Set([2]));
	});
});

describe('generation accounting', () => {
	it('retains the slot for a superseded request under a saturated cap', () => {
		const s = state();
		plan(s, wanted(1, 2, 3), 3); // all three slots in flight, gen 1
		// id 1's payload changes while the cap is SATURATED: the
		// replacement cannot dispatch, so its request never goes out.
		// The stale in-flight response must be invalidated NOW.
		plan(s, new Map([[1, 'p1-v2'], [2, 'p2'], [3, 'p3']]), 3);
		expect(s.inFlight).toEqual(new Set([1, 2, 3])); // slot retained
		// Gen 1 for id 1 settles: it must not paint (payload changed) and,
		// being the last outstanding request, it releases the slot and
		// clears the pending slot so the next plan requeues the id.
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'STALE.m4b' });
		expect(s.previews[1]).toBeUndefined();
		expect(s.inFlight).toEqual(new Set([2, 3]));
		const d = plan(s, new Map([[1, 'p1-v2'], [2, 'p2'], [3, 'p3']]), 3);
		expect(d.map((x) => x.id)).toEqual([1]);
		expect(d.map((x) => x.payload)).toEqual(['p1-v2']);
	});

	it('releases the slot only when the owning generation settles', () => {
		const s = state();
		plan(s, wanted(1), 3); // dispatch gen 1
		// Payload change: the supersede bumps the latest generation and the
		// replacement dispatches under gen 3; gen 1 stays outstanding.
		plan(s, new Map([[1, 'payload-1-v2']]), 3);
		// Both requests outstanding: the id holds its ONE slot.
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'STALE.m4b' });
		expect(s.inFlight).toEqual(new Set([1])); // older settle: retained
		// The owning (newer) generation fails: the slot is released so the
		// id retries on the next plan.
		settle(s, 1, 'payload-1-v2', 3, { ok: false });
		expect(s.inFlight).toEqual(new Set());
		expect(s.previews[1]).toBeUndefined();
		const d = plan(s, new Map([[1, 'payload-1-v2']]), 3);
		expect(d.map((x) => x.id)).toEqual([1]);
	});

	it('lets a late older settle release the slot after the newer one already settled', () => {
		const s = state();
		plan(s, wanted(1), 3); // dispatch gen 1
		// The supersede bump moves the latest generation past gen 1, and
		// the replacement dispatches under gen 3.
		plan(s, new Map([[1, 'payload-1-v2']]), 3);
		// The NEWER request settles first: the value lands, but the slot
		// is retained while the superseded gen 1 is still outstanding.
		settle(s, 1, 'payload-1-v2', 3, { ok: true, value: 'NEW.m4b' });
		expect(s.previews[1]).toBe('NEW.m4b');
		expect(s.inFlight).toEqual(new Set([1]));
		// Gen 1 settles late: it must not repaint and it releases the slot.
		settle(s, 1, 'payload-1', 1, { ok: true, value: 'STALE.m4b' });
		expect(s.previews[1]).toBe('NEW.m4b');
		expect(s.inFlight).toEqual(new Set());
	});

	it('does not treat an invalidated request as the active payload', () => {
		const s = state();
		const wantedAll = new Map([
			[1, 'A'],
			[2, 'X'],
			[3, 'Z']
		]);
		// Both fetch budget units are held: id 1 (payload A) and id 2
		// (payload X). id 3 waits in the queue.
		plan(s, wantedAll, 2);
		expect(s.inFlight).toEqual(new Set([1, 2]));
		// id 1's payload changes under the saturated budget: B queues, and
		// the outstanding A request is invalidated.
		plan(
			s,
			new Map([
				[1, 'B'],
				[2, 'X'],
				[3, 'Z']
			]),
			2
		);
		expect(s.activePayload.has(1)).toBe(false);
		// The operator switches BACK to A while the original A request is
		// still outstanding. The invalidated request must not be treated
		// as active; A is queued for a fresh dispatch.
		plan(s, wantedAll, 2);
		// id 2 settles, freeing one budget unit. The fresh A dispatch goes
		// out, but id 3 must wait: old A + fresh A already fill the cap.
		settle(s, 2, 'X', 1, { ok: true, value: 'x.m4b' });
		const d = plan(s, wantedAll, 2);
		expect(d.map((x) => x.id)).toEqual([1]);
		expect(d.map((x) => x.payload)).toEqual(['A']);
		expect(s.inFlight).toEqual(new Set([1]));
		expect(s.queue).toEqual(new Set([3]));
	});

	it('releases the budget for a canceled dispatch that never started', () => {
		const s = state();
		const d = plan(s, wanted(1), 2);
		expect(s.inFlight).toEqual(new Set([1]));
		cancelDispatch(s, 1, 'payload-1', d[0].gen);
		expect(s.inFlight).toEqual(new Set());
		expect(s.outstanding.get(1)).toBeUndefined();
		// The canceled row is requeued and can dispatch immediately.
		const d2 = plan(s, wanted(1), 2);
		expect(d2.map((x) => x.id)).toEqual([1]);
	});

	it('leaves a newer active dispatch alone when canceling a superseded one', () => {
		const s = state();
		const a = plan(s, new Map([[1, 'A']]), 2);
		const b = plan(s, new Map([[1, 'B']]), 2);
		expect(b.map((x) => x.payload)).toEqual(['B']);
		cancelDispatch(s, 1, 'A', a[0].gen);
		expect(s.activePayload.get(1)).toBe('B');
		expect(s.outstanding.get(1)).toBe(1);
		expect(s.inFlight).toEqual(new Set([1]));
	});
});

describe('plan + settle together', () => {
	it('serves a full batch past the cap in waves', () => {
		const s = state();
		const ids = [1, 2, 3, 4, 5];
		plan(s, wanted(...ids), 3);
		for (const id of [1, 2, 3]) settle(s, id, `payload-${id}`, 1, { ok: true, value: `${id}.m4b` });
		plan(s, wanted(...ids), 3);
		for (const id of [4, 5]) settle(s, id, `payload-${id}`, 1, { ok: true, value: `${id}.m4b` });
		const d = plan(s, wanted(...ids), 3);
		expect(d).toEqual([]);
		for (const id of ids) expect(s.previews[id]).toBe(`${id}.m4b`);
	});
});
