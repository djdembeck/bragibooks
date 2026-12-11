import type { SourceASINEvidence } from './types.js';

/** The source-extraction validator: the canonical B-prefix ASIN form the
 *  backend's deriveSourceASIN produces. Unchanged. */
const ASIN_PATTERN = /^B[A-Z0-9]{9}$/;
/** The add-URL prefill validator: the backend contract (audiobookdb.
 *  IsValidASIN accepts any ten uppercase alphanumerics). Widened from the
 *  canonical B-prefix form so a legacy US ASIN like 024145526X that the
 *  registry's US search actually returns still prefills the URL, the
 *  accessible name, and the batch qualifier consistently. */
const PREFILL_ASIN_PATTERN = /^[A-Z0-9]{10}$/;
/** Deliberately the canonical AudiobookDB instance, not
 *  `settings.audiobookdb_base_url`: that setting points at the JSON:API the app
 *  reads from, while the public site stays the authority for new catalog
 *  entries. A custom base URL therefore never gets an invented add endpoint —
 *  the handoff always lands on the page a person can actually sign in to and
 *  submit. Settings → AudiobookDB states the same constraint to the operator. */
export const AUDIOBOOKDB_ADD_URL = 'https://audiobookdb.org/add';

export type MissingReleaseState = 'present' | 'ambiguous' | 'missing' | 'unknown';
export type MissingReleaseContext = 'batch' | 'editor' | 'search';

export interface MissingReleaseView {
	state: MissingReleaseState;
	asin: string | null;
	count: number;
	countCapped: boolean;
	provenance: 'embedded' | 'filename' | null;
	addUrl: string;
	/** The stored US-region counterpart of the source ASIN, when a
	 *  normalization scan has settled it. The add handoff prefers this over
	 *  the source ASIN (the operator is US-only); null when no US variant is
	 *  known or the source ASIN is already US. */
	usAsin: string | null;
	/** The raw source ASIN (the identifier the source file carries), kept so
	 *  the handoff can show both labeled ASINs when both are known. */
	sourceAsin: string | null;
}

export interface MissingReleaseInline {
	lead: string;
	linkText: string;
	tail: string;
	/** A short visible qualifier naming the ASIN situation, so the batch
	 *  scan can tell "an ASIN was found and will be prefilled" from "no
	 *  source ASIN found" without opening the block. */
	qualifier?: string;
}

/** Normalize the API projection into the four states the nudge can speak to.
 *  A unique value is prefilled only when the backend marked the extraction
 *  complete and unambiguous; anything else degrades to the generic add link.
 *  When a stored US variant is present it becomes the ONE chosen prefill: it
 *  drives the add URL, the accessible link name, and the batch qualifier. */
export function missingReleaseView(
	evidence: SourceASINEvidence | null | undefined
): MissingReleaseView {
	const rawValue = typeof evidence?.value === 'string' ? evidence.value.trim().toUpperCase() : '';
	const rawCount = typeof evidence?.count === 'number' ? evidence.count : 0;
	const capped = evidence?.count_truncated === true;
	const rawUsAsin = typeof evidence?.us_asin === 'string' ? evidence.us_asin.trim().toUpperCase() : '';

	if (
		evidence?.status === 'present' &&
		ASIN_PATTERN.test(rawValue) &&
		rawCount <= 1 &&
		!capped
	) {
		const provenance =
			evidence.source === 'embedded' || evidence.source === 'filename'
				? evidence.source
				: null;
		// One chosen prefill: the US variant when present and valid, else the
		// source ASIN (existing behavior).
		const prefill =
			rawUsAsin && PREFILL_ASIN_PATTERN.test(rawUsAsin) ? rawUsAsin : rawValue;
		return {
			state: 'present',
			asin: prefill,
			count: 1,
			countCapped: false,
			provenance,
			addUrl: audiobookDbAddUrl(prefill),
			usAsin: rawUsAsin && PREFILL_ASIN_PATTERN.test(rawUsAsin) ? rawUsAsin : null,
			sourceAsin: rawValue
		};
	}

	if (evidence?.status === 'ambiguous') {
		const count = Number.isInteger(rawCount) && rawCount > 0 ? rawCount : 0;
		return {
			state: 'ambiguous',
			asin: null,
			count,
			countCapped: capped || count < 2,
			provenance: null,
			addUrl: AUDIOBOOKDB_ADD_URL,
			usAsin: null,
			sourceAsin: null
		};
	}

	if (evidence?.status === 'missing') {
		return {
			state: 'missing',
			asin: null,
			count: 0,
			countCapped: false,
			provenance: null,
			addUrl: AUDIOBOOKDB_ADD_URL,
			usAsin: null,
			sourceAsin: null
		};
	}

	return {
		state: 'unknown',
		asin: null,
		count: 0,
		countCapped: false,
		provenance: null,
		addUrl: AUDIOBOOKDB_ADD_URL,
		usAsin: null,
		sourceAsin: null
	};
}

export function audiobookDbAddUrl(asin?: string | null): string {
	const normalized = (asin ?? '').trim().toUpperCase();
	if (!PREFILL_ASIN_PATTERN.test(normalized)) return AUDIOBOOKDB_ADD_URL;
	return `${AUDIOBOOKDB_ADD_URL}?asin=${encodeURIComponent(normalized)}`;
}

export function missingReleaseBody(view: MissingReleaseView): string {
	if (view.state === 'present') {
		return "No record matched this source. If it isn't in the catalog, add it to AudiobookDB — the ASIN is filled in for you.";
	}
	if (view.state === 'missing') {
		return "No record matched this source. If it isn't in the catalog, you can add it manually. No ASIN was found in this source.";
	}
	if (view.state === 'ambiguous') {
		const count = view.countCapped || view.count < 2 ? 'multiple ASINs' : `${view.count} different ASINs`;
		return `No record matched this source. If it isn't in the catalog, you can add it manually. This source contains ${count}, so none was prefilled.`;
	}
	return "No record matched this source. If it isn't in the catalog, you can add it manually. No source ASIN is available to prefill.";
}

export function missingReleaseInline(
	view: MissingReleaseView,
	context: MissingReleaseContext
): MissingReleaseInline {
	if (context === 'batch') {
		const qualifier =
			view.state === 'present' && view.asin
				? view.usAsin
					? `US ASIN ${view.usAsin} found; it will be prefilled (source ASIN ${view.sourceAsin}).`
					: `ASIN ${view.asin} found; it will be prefilled.`
				: view.state === 'ambiguous'
					? 'Multiple source ASINs found; none prefilled.'
					: view.state === 'missing'
						? 'No source ASIN found.'
						: undefined;
		return {
			lead: 'Choose one in Review, or ',
			linkText: 'add it to AudiobookDB',
			// The handoff is an external detour: say what comes back. The
			// link opens in a new tab (the batch keeps its place), and the
			// record becomes searchable once the lookup queue has cleared.
			tail: ' (new tab). Once it is in the catalog, retry the lookup or search again.',
			qualifier
		};
	}
	if (context === 'editor') {
		return {
			lead: 'Not the right book? ',
			linkText: 'Add to AudiobookDB',
			tail: view.state === 'present' ? '.' : ' manually.',
			// Show both labeled ASINs when both are known, so the wrong-match
			// editor handoff names the US ASIN and the source ASIN alike.
			qualifier: missingReleaseBothAsinsQualifier(view)
		};
	}
	return {
		lead: 'Not finding it? ',
		linkText: 'Add to AudiobookDB',
		tail: '.',
		qualifier: missingReleaseBothAsinsQualifier(view)
	};
}

// missingReleaseBothAsinsQualifier names both the source and US ASINs when
// both are known; null otherwise (the handoff behaves exactly as today).
function missingReleaseBothAsinsQualifier(view: MissingReleaseView): string | undefined {
	if (view.state === 'present' && view.usAsin && view.sourceAsin) {
		return `Source ASIN ${view.sourceAsin} · US ASIN ${view.usAsin} will be prefilled.`;
	}
	return undefined;
}

/** The accessible name must start with the visible link text (WCAG 2.5.3):
 *  screen readers announce the full name, so the visible label cannot be
 *  paraphrased away. */
export function missingReleaseLinkLabel(
	view: MissingReleaseView,
	linkText: string
): string {
	if (view.state === 'present' && view.asin) {
		return `${linkText} with ASIN ${view.asin} (opens in a new tab)`;
	}
	return `${linkText} (opens in a new tab)`;
}

/** The visible ASIN situation line shown beside the add handoff when both the
 *  source ASIN and its US counterpart are known. Returns null when only the
 *  source ASIN is known (the handoff behaves exactly as today). */
export function missingReleaseAsinNote(view: MissingReleaseView): string | null {
	if (view.state !== 'present' || !view.usAsin || !view.sourceAsin) return null;
	return `Source ASIN ${view.sourceAsin} · US ASIN ${view.usAsin}`;
}

export function missingReleaseProvenanceLabel(
	provenance: MissingReleaseView['provenance']
): string {
	if (provenance === 'embedded') return "from the file's tags";
	if (provenance === 'filename') return 'from the source name';
	return 'from the source';
}

export const MISSING_RELEASE_HELPER =
	"Opens in a new tab. Sign in or create an account; entries may be reviewed. Once it's in the catalog, search again.";

/** The focused no-match block waits for a settled lookup: neither an in-flight
 *  search nor a failed one can stand in for a completed empty result. */
export function showPanelNudge(state: {
	loading: boolean;
	error: boolean;
	searching: boolean;
	searchError: boolean;
}): boolean {
	return !state.loading && !state.error && !state.searching && !state.searchError;
}

/** The focused no-match block yields to the zero-result search repeat: both
 *  sit in the same inspector when a search comes back empty, and the repeat
 *  under the search box is the closer affordance to the action it offers.
 *  Rendering the block too would put two identical handoffs on one screen. */
export function showBlockNudge(state: {
	loading: boolean;
	error: boolean;
	searching: boolean;
	searchError: boolean;
	searched: boolean;
	resultCount: number;
}): boolean {
	if (state.searched && state.resultCount === 0) return false;
	return showPanelNudge(state);
}

/** The wrong-match footer belongs to a loaded record and disappears while its
 *  catalog record or edition is changing. Search state is deliberately not
 *  part of this gate: the footer is the operator's wrong-match escape, not a
 *  claim that the catalog lacks the book. */
export function showEditorNudge(state: {
	selected: boolean;
	loading: boolean;
	error: boolean;
	releaseLoading: boolean;
	releaseError: boolean;
}): boolean {
	return (
		state.selected &&
		!state.loading &&
		!state.error &&
		!state.releaseLoading &&
		!state.releaseError
	);
}
