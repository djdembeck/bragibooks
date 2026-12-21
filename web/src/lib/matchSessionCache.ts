/**
 * The Match page's cross-navigation lookup session cache.
 *
 * Navigating away from Match and back used to re-run every AudiobookDB
 * lookup: the page's $effect fires loadPending on every mount, which
 * rebuilds all candidates and enqueues a lookup for each one. With 146
 * pending items that is ~146 ASIN/title searches, book-detail fetches,
 * release fetches, and evidence requests — every one spending the upstream
 * free-tier quota the 429 queue exists to protect.
 *
 * This module holds each row's SETTLED lookup state in a browser-tab-scoped
 * in-memory store, so navigating back hydrates rows instantly and fires no
 * lookups. The operator can still force a re-lookup per row (Retry, bulk
 * retry) and from focused review (picks, Verify, edition changes); the
 * server-side response cache (internal/api/catalogcache.go) covers a reload,
 * a new tab, or a different device.
 *
 * Module-owned state:
 * - `lookup`: one settled row's cacheable state, keyed by book id.
 * - `choices`: the operator's row choices (inclusion, override), separate
 *   from the lookup entry so an unsettled row's inclusion survives a
 *   navigation and a forced re-lookup keeps its choices.
 * - the catalog-source fingerprint + generation, so a Settings change that
 *   swaps the AudiobookDB endpoint/key clears the cached lookups.
 * - mount leases, so a destroyed instance's in-flight runs cannot commit.
 *
 * Client-only: the app runs with ssr = false (routes/+layout.ts), so there
 * is no server-rendered copy of this module state to reconcile.
 */

import type { CleanedAdbError } from '#lib/adbError.js';
import type { AudiobookDBBook, AudiobookDBRelease } from '#lib/types.js';

/** Structural copy of the page's CandidateDetails (+page.svelte). */
export interface CachedDetails {
	book: AudiobookDBBook | null;
	release: AudiobookDBRelease | null;
	detailLoaded: boolean;
}

/** Structural copy of the page's MatchAttempt (+page.svelte). */
export interface CachedAttempt {
	kind: 'asin' | 'title-search' | 'gate' | 'fetch';
	query?: string;
	results?: number;
	outcome: 'matched' | 'none' | 'rejected' | 'failed' | 'queued';
}

/** One settled row's cacheable state. An allowlist, never a spread. */
export interface SettledRow {
	/** Lookup-input fingerprint (page-side): invalidates the entry when it
	 *  changes (the source ASIN, search query, authors, hints, or path
	 *  changed while the book id stayed the same). */
	fingerprint: string;
	/** The run generation (candidate.seq) that committed this entry. Stored
	 *  so a late evidence response can be fenced to the generation it
	 *  belongs to. */
	seq: number;
	selectedBookId: string | null;
	selectedReleaseId: string | null;
	details: CachedDetails;
	manualPick: boolean;
	asinPick: boolean;
	attempts: CachedAttempt[] | null;
	searchResults: AudiobookDBBook[];
	error: CleanedAdbError | null;
	releaseError: CleanedAdbError | null;
}

/** Operator choices, written synchronously by the edit handlers. Separate
 *  from SettledRow so an unsettled row's inclusion survives navigation. */
export interface RowChoices {
	included: boolean;
	/** Present only when overrideDirty is true; otherwise the fresh server
	 *  value (book.upstream_override) wins on hydrate. */
	upstreamOverride?: boolean | null;
	overrideDirty?: boolean;
}

const lookup = new Map<number, SettledRow>();
const choices = new Map<number, RowChoices>();
let catalogSourceFp: string | null = null;
let sourceGeneration = 0;
const mountedLeases = new Set<symbol>();
// The highest run generation any instance has reached. candidate.seq is
// per-component and restarts at 0 on every remount, so a fresh run would
// repeat the seq numbers a dead instance's in-flight evidence request
// still carries. The patchEvidence fence compares the stored entry's seq
// with the response's seq, so a stale response (old mount, seq 1) could
// pass that check against a new run that also reached seq 1 with the same
// selection and overwrite the fresh evidence. nextSeq floors every new run
// above the highest generation this tab has seen, so identities never
// repeat across mounts.
let seqFloor = 0;

/** Allocates the next run generation for a row. Monotonic across the whole
 *  tab: every run ever started raises the floor, so a remount's first run
 *  never repeats a dead instance's seq. */
export function nextSeq(): number {
	seqFloor += 1;
	return seqFloor;
}

/** Starts one component instance's lease. Every commit a live run makes
 *  checks its lease: a destroyed instance's late settle must not write the
 *  cache. */
export function beginMount(): symbol {
	const lease = Symbol('match-session-lease');
	mountedLeases.add(lease);
	return lease;
}

/** False once endMount(lease) ran (the component was destroyed). */
export function isMounted(lease: symbol): boolean {
	return mountedLeases.has(lease);
}

/** Invalidates a lease: its instance's late runs may not commit. */
export function endMount(lease: symbol): void {
	mountedLeases.delete(lease);
}

/** Drops ONLY the lookup entry (keeps the row's choices). A forced
 *  re-lookup path calls this so an in-flight or later settle cannot
 *  re-insert a stale entry. */
export function invalidateLookup(bookId: number): void {
	lookup.delete(bookId);
}

/** Drops the lookup AND choices entry (removal/prune): the row is gone. */
export function forgetRow(bookId: number): void {
	lookup.delete(bookId);
	choices.delete(bookId);
}

/** Drops every lookup entry (keeps choices): the catalog source changed. */
export function invalidateCatalogSource(): void {
	lookup.clear();
	sourceGeneration += 1;
}

export function getSettledRow(bookId: number): SettledRow | undefined {
	return lookup.get(bookId);
}

/** Every book id with a lookup or choices entry (the prune reads this). */
export function listCachedRowIds(): number[] {
	const ids = new Set<number>([...lookup.keys(), ...choices.keys()]);
	return [...ids];
}

/** Inserts or updates one settled entry. Never deletes: the only deletes
 *  are invalidateLookup/forgetRow/invalidateCatalogSource/resetMatchSession. */
export function setSettledRow(bookId: number, row: SettledRow): void {
	lookup.set(bookId, row);
}

export function getChoices(bookId: number): RowChoices | undefined {
	return choices.get(bookId);
}

/** MERGE: { ...(getChoices(id) ?? { included }), ...choices } — a partial
 *  write never clobbers upstreamOverride/overrideDirty. */
export function setChoices(bookId: number, patch: RowChoices): void {
	choices.set(bookId, { ...getChoices(bookId), ...patch });
}

/** Compares the catalog-source fingerprint to the stored value, stores it,
 *  and returns true (invalidating every lookup entry, keeping choices) when
 *  it CHANGED. The first call returns false and just stores. */
export function syncCatalogSource(fp: string): boolean {
	if (catalogSourceFp === fp) return false;
	catalogSourceFp = fp;
	invalidateCatalogSource();
	return true;
}

/** The current catalog-source generation. A run captures it at start;
 *  commits from an older generation are refused. */
export function getSourceGeneration(): number {
	return sourceGeneration;
}

/** Snapshots the current generation for a run. */
export function captureGeneration(): number {
	return sourceGeneration;
}

/** Tests: drop every entry, the fingerprint, the generation, and the
 *  leases. A module-scoped Map survives a test unmount by design; without
 *  this seam a later test would hydrate an earlier test's settled rows and
 *  skip the lookups it asserts on. */
export function resetMatchSession(): void {
	lookup.clear();
	choices.clear();
	catalogSourceFp = null;
	sourceGeneration = 0;
	seqFloor = 0;
	mountedLeases.clear();
}