/**
 * Release-aware catalog search: the pure scorer that picks the catalog
 * edition closest to a source file among a book's sibling releases.
 *
 * Pure module — no Svelte, no fetch, no I/O. The caller (the match page)
 * hydrates `SourceReleaseHints` from the source and the sibling releases
 * from the catalog, then feeds them here. The scorer never writes and never
 * feeds the save path: it only tells the caller which edition the evidence
 * supports, and says "not uniquely supported" (leaving "Choose edition" to
 * the user) whenever the evidence cannot single one out.
 *
 * The position and credit-name rules are ported from the match page
 * (positionFromText, normalizeSeriesPosition, splitCreditNames,
 * releaseRuntimeMs) so the scorer is self-contained and testable.
 */

/** One source side of the comparison: what the source file claims about
 *  itself, plus the candidate release set member to score it against. */
export interface ReleaseScoreInput {
	/** Source narrator credits (from SourceReleaseHints.Narrators). Empty
	 *  when the source asserts no narrators. */
	sourceNarrators: string[];
	/** Source runtime in ms; 0 = unknown. */
	sourceRuntimeMs: number;
	/** Source date claim ('' = unknown), e.g. a year or a full date. */
	sourceDate: string;
	/** Source publisher claim ('' = unknown). */
	sourcePublisher: string;
	/** Source volume claim; 0 = none. */
	sourceVolume: number;
	/** Source language claim ('' / absent = unknown). */
	sourceLanguage?: string;
	/** The candidate release. */
	release: {
		id: string;
		title: string;
		subtitle?: string | null;
		runtimeLengthMs: number;
		runtimeLengthSec: number;
		releaseDate: string | null;
		people?: { role: { name: string }; person: { name: string } }[];
		/** Release publisher credits (present on catalog detail payloads);
		 *  optional so callers that do not hydrate them still score. */
		publishers?: { id?: string; name: string }[];
		/** Release language; optional as above. */
		language?: { name: string } | null;
	};
}

/** The scorer's answer for one release. */
export interface ReleaseScore {
	id: string;
	/** 0..1 closeness to the source. */
	score: number;
	/** The source's narrator credits overlap the release's narrator credits.
	 *  False when either side asserts no narrators. */
	narratorMatch: boolean;
	/** The release asserts a position that conflicts with the source's volume
	 *  claim: the release must not be chosen. */
	volumeConflict: boolean;
	/** True only when this release is the single viable, non-conflicting,
	 *  narrator-matching candidate in its set. Set by pickClosestRelease;
	 *  scoreRelease alone cannot know set uniqueness and leaves it false. */
	uniquelySupported: boolean;
}

/** pickClosestRelease's answer: the uniquely supported release (null when
 *  the set does not single one out) and every input ranked by score. */
export interface PickClosestReleases {
	best: ReleaseScore | null;
	ranked: ReleaseScore[];
}

/** Single position words a title or subtitle may spell out. Shared with the
 *  match page so both sides read positions with the same vocabulary. */
export const POSITION_WORDS: Record<string, number> = {
	one: 1,
	two: 2,
	three: 3,
	four: 4,
	five: 5,
	six: 6,
	seven: 7,
	eight: 8,
	nine: 9,
	ten: 10
};

/** Reads ONE position from a title or subtitle, in the forms real records
 *  use: `3`, `#3`, `Warlock 3`, `Book 3`, `Book Three`, `Volume 3`,
 *  `Volume Three`. A bare number is a position on its own; a WORD form
 *  (`one`…`ten`) needs its `book`/`volume`/`number` marker, so a word inside
 *  a title ("The Three-Body Problem") is not mistaken for a position.
 *  Scanning runs right to left, so the LAST assertion wins ("Warlock, Book 3"
 *  reads 3, "Book 3, Unabridged" reads none). A colon segment is not
 *  scanned: its trailing number is subtitle content, not the position. A
 *  4-digit number is a year, not a position. A range ("Books 1-3") asserts
 *  two positions, so it reads null. Shared with the match page so the
 *  scorer and the page read positions with the same rules. */
export function positionFromText(text: string | null | undefined): number | null {
	if (!text) return null;
	// The subtitle boundary is ": " (a colon WITH a following space), so the
	// colon inside "Carre: Starship" is part of the title. A stripped author
	// credit leaves " : Starship …", whose leading separator would poison the
	// read; trim it first.
	const segment = (text.replace(/^\s*[-–—:]+/, '').split(/:\s/)[0] ?? text).trim();
	// A range ("Books 1-3", "Books 1–3", "1—3") asserts two positions, so it
	// reads no single position: the documented rule the Go port enforces with
	// inlineRangePattern (`[0-9]+\s*[-–—]\s*[0-9]+`, any digit count, hyphen,
	// en dash, and em dash). Checked before tokenizing so a box set/omnibus
	// is not treated as asserting its range endpoint.
	const lowerSegment = segment.toLowerCase();
	if (/[0-9]+\s*[-–—]\s*[0-9]+/.test(lowerSegment)) return null;
	// "#3" tokenizes as one token so the ordinal form is read as a unit;
	// every other word/number token is alphanumeric. A '#' consumes the WHOLE
	// digit run: "#2024" is one out-of-width token (a year), never split into
	// "#202" + "4" — the split would let the full-position parser report
	// volume 4 while the explicit parser reports 202, and neither should
	// assert a position under the four-digit rule.
	const tokens = lowerSegment.match(/#[0-9]+|[a-z0-9]+/g);
	if (!tokens) return null;
	// Right to left: the last assertion a record makes wins. A 4-digit number
	// is a year (title content), not a position: the scan keeps looking past it.
	// A zero-valued read is never an asserted position (matching the Go port's
	// val >= 1 guard): "000", "#0", and "Book 0" keep scanning instead of
	// asserting 0, which the volume guard would otherwise treat as a real
	// conflicting position.
	for (let i = tokens.length - 1; i >= 0; i--) {
		const token = tokens[i];
		if (token.startsWith('#')) {
			// Out-of-width hash tokens (four or more digits) assert no
			// position: a year, not a volume. Keep scanning.
			if (!/^#[0-9]{1,3}$/.test(token)) continue;
			const value = parseInt(token.slice(1), 10);
			if (value > 0) return value;
			continue;
		}
		if (token === 'book' || token === 'volume' || token === 'number') {
			const value = tokens[i + 1];
			if (!value) return null;
			if (/^\d{1,3}$/.test(value)) {
				const position = parseInt(value, 10);
				if (position > 0) return position;
				return null;
			}
			return POSITION_WORDS[value] ?? null;
		}
		if (/^\d{1,3}$/.test(token)) {
			const position = parseInt(token, 10);
			if (position > 0) return position;
		}
	}
	return null;
}

/** The explicit-marker half of a position read: `#N`, `Book N`, `Volume N`,
 *  `Number N`, and their word forms. A bare number is NEVER a position here,
 *  which is what lets a title's later colon segments ("Warlock: Book 2",
 *  "Warlock: 2") be read safely: only an explicit marker asserts. */
export function explicitPositionFromText(text: string | null | undefined): number | null {
	if (!text) return null;
	const segment = (text.replace(/^\s*[-–—:]+/, '').split(/:\s/)[0] ?? text).trim();
	// The same range rule as positionFromText: a later colon segment
	// ("Collection: Volume 1-3") asserts a range, not a single position, so
	// it reads none. Checked before tokenizing.
	const lowerSegment = segment.toLowerCase();
	if (/[0-9]+\s*[-–—]\s*[0-9]+/.test(lowerSegment)) return null;
	// Same whole-digit-run rule as positionFromText: a '#' consumes the whole
	// digit run, and an out-of-width token (a year) asserts no position.
	const tokens = lowerSegment.match(/#[0-9]+|[a-z0-9]+/g);
	if (!tokens) return null;
	for (let i = tokens.length - 1; i >= 0; i--) {
		const token = tokens[i];
		if (token.startsWith('#')) {
			if (!/^#[0-9]{1,3}$/.test(token)) continue;
			const value = parseInt(token.slice(1), 10);
			if (value > 0) return value;
			continue;
		}
		if (token === 'book' || token === 'volume' || token === 'number') {
			const value = tokens[i + 1];
			if (!value) return null;
			if (/^\d{1,3}$/.test(value)) {
				const position = parseInt(value, 10);
				if (position > 0) return position;
				return null;
			}
			return POSITION_WORDS[value] ?? null;
		}
		// A bare number is subtitle content, not a position: keep scanning.
	}
	return null;
}

/** The position a release title asserts, read SEGMENT-AWARE: the first
 *  `: `-separated segment uses the full position rules, later segments only
 *  explicit markers (#N, Book N, Volume N, Number N, word forms) — never a
 *  bare number. "Warlock: Book 2" reads 2; "Warlock: 2" reads none. */
export function titlePosition(title: string | null | undefined): number | null {
	if (!title) return null;
	const trimmed = title.replace(/^\s*[-–—:]+/, '');
	const segments = trimmed.split(/:\s/);
	for (let i = 0; i < segments.length; i++) {
		const position = i === 0 ? positionFromText(segments[i]) : explicitPositionFromText(segments[i]);
		if (position !== null) return position;
	}
	return null;
}

/** The position a candidate release asserts for itself: its title first
 *  (segment-aware), then its subtitle. Null when the release asserts no
 *  single position — which is not a rejection: the volume guard only compares
 *  two asserted positions. The catalog's series position is NOT read here:
 *  the release detail payload carries no series relation (the upstream
 *  /releases/{id} response has no series field and the Go decoder drops it),
 *  so a series-position arm could never fire for real payloads. */
function releasePosition(release: ReleaseScoreInput['release']): number | null {
	const fromTitle = titlePosition(release.title);
	if (fromTitle !== null) return fromTitle;
	return positionFromText(release.subtitle ?? null);
}

/** Splits one credit tag into normalized names: `,`/`;`/`&`/`and`
 *  separators (the Go creditSeparator), whitespace-trimmed and lowercased.
 *  Shared with the match page (mirrors the Go splitCreditNames). */
export function splitCreditNames(value: string): string[] {
	const parts = value.split(/\s*(?:,|;|&|\band\b)\s*/i);
	const out: string[] = [];
	for (const part of parts) {
		const name = part.trim().toLowerCase();
		if (name && !out.includes(name)) out.push(name);
	}
	return out;
}

/** The narrator credits a release asserts, split like source credits. */
function releaseNarratorNames(release: ReleaseScoreInput['release']): string[] {
	const names: string[] = [];
	for (const entry of release.people ?? []) {
		const role = entry?.role?.name?.toLowerCase();
		const name = entry?.person?.name ?? '';
		if (role !== 'narrator' || !name) continue;
		for (const part of splitCreditNames(name)) names.push(part);
	}
	return names;
}

/** The narrator credits the source asserts, split like release credits. */
function sourceNarratorNames(sourceNarrators: string[]): string[] {
	const names: string[] = [];
	for (const value of sourceNarrators) {
		for (const part of splitCreditNames(value)) names.push(part);
	}
	return names;
}

/** The release's runtime in ms: runtimeLengthMs when present, else
 *  runtimeLengthSec × 1000, else 0 (unknown). Shared with the match page. */
export function releaseRuntimeMs(release: ReleaseScoreInput['release']): number {
	if (release.runtimeLengthMs) return release.runtimeLengthMs;
	if (release.runtimeLengthSec) return release.runtimeLengthSec * 1000;
	return 0;
}

/** The UTC year of a date string, or '' when it does not parse. Shared with
 *  the match page. */
export function yearOf(value: string | null | undefined): string {
	if (!value) return '';
	const date = new Date(value);
	return Number.isNaN(date.getTime()) ? '' : String(date.getUTCFullYear());
}

/** Runtime proximity as 0..1 closeness: the absolute difference relative to
 *  the larger of the two runtimes. 1 = exact, closer = higher. Either side
 *  unknown (0) yields no signal. */
function runtimeProximity(sourceMs: number, releaseMs: number): number {
	if (sourceMs <= 0 || releaseMs <= 0) return 0;
	const larger = Math.max(sourceMs, releaseMs);
	if (larger <= 0) return 0;
	const diff = Math.abs(sourceMs - releaseMs);
	const proximity = 1 - diff / larger;
	return proximity < 0 ? 0 : proximity;
}

/** True when both sides assert a date and they agree. Agreement is year-level
 *  when both parse (a source "2008" claim and a release "2008-05-01T…" date
 *  agree); otherwise exact string equality. */
function dateAgreement(sourceDate: string, releaseDate: string | null): boolean {
	if (!sourceDate || !releaseDate) return false;
	const sourceYear = yearOf(sourceDate);
	const releaseYear = yearOf(releaseDate);
	if (sourceYear && releaseYear) return sourceYear === releaseYear;
	return sourceDate.trim().toLowerCase() === releaseDate.trim().toLowerCase();
}

/** True when both sides assert a publisher and they agree (case-insensitive
 *  against any release publisher credit). */
function publisherAgreement(sourcePublisher: string, release: ReleaseScoreInput['release']): boolean {
	const source = sourcePublisher.trim().toLowerCase();
	if (!source) return false;
	for (const publisher of release.publishers ?? []) {
		const name = publisher?.name?.trim().toLowerCase();
		if (name && name === source) return true;
	}
	return false;
}

/** True when both sides assert a language and they agree (case-insensitive). */
function languageAgreement(sourceLanguage: string | undefined, release: ReleaseScoreInput['release']): boolean {
	const source = (sourceLanguage ?? '').trim().toLowerCase();
	const target = (release.language?.name ?? '').trim().toLowerCase();
	return source !== '' && source === target;
}

/** Component weights: the narrator match is the strongest signal, then
 *  runtime proximity; date/publisher/language are small bonuses. The weights
 *  sum to 1, so the score stays in 0..1. */
const WEIGHT_NARRATOR = 0.5;
const WEIGHT_RUNTIME = 0.3;
const WEIGHT_DATE = 0.1;
const WEIGHT_PUBLISHER = 0.05;
const WEIGHT_LANGUAGE = 0.05;

/** Scores one candidate release against the source's claims. `uniquelySupported`
 *  is left false here: set uniqueness is a property of the whole set and only
 *  pickClosestRelease can judge it. */
export function scoreRelease(input: ReleaseScoreInput): ReleaseScore {
	const sourceNames = sourceNarratorNames(input.sourceNarrators);
	const targetNames = releaseNarratorNames(input.release);
	const narratorMatch =
		sourceNames.length > 0 && targetNames.some((name) => sourceNames.includes(name));

	const position = releasePosition(input.release);
	const volumeConflict = input.sourceVolume > 0 && position !== null && position !== input.sourceVolume;

	let score = 0;
	if (narratorMatch) score += WEIGHT_NARRATOR;
	score += runtimeProximity(input.sourceRuntimeMs, releaseRuntimeMs(input.release)) * WEIGHT_RUNTIME;
	if (dateAgreement(input.sourceDate, input.release.releaseDate)) score += WEIGHT_DATE;
	if (publisherAgreement(input.sourcePublisher, input.release)) score += WEIGHT_PUBLISHER;
	if (languageAgreement(input.sourceLanguage, input.release)) score += WEIGHT_LANGUAGE;
	if (score > 1) score = 1;

	return {
		id: input.release.id,
		score,
		narratorMatch,
		volumeConflict,
		uniquelySupported: false
	};
}

/** A candidate is viable when it does not conflict on volume and the narrator
 *  evidence supports it: the source asserts no narrators (nothing to match),
 *  or the release's narrator credits overlap the source's. A release whose
 *  narrator credits disagree with (or are missing while the source asserts)
 *  the source's is not a reliable unique pick. */
function isViable(input: ReleaseScoreInput, score: ReleaseScore): boolean {
	if (score.volumeConflict) return false;
	return sourceNarratorNames(input.sourceNarrators).length === 0 || score.narratorMatch;
}

/** Picks the catalog edition closest to the source among the candidate set.
 *
 *  Returns `best = null` unless EXACTLY one release is uniquely supported —
 *  viable, non-conflicting, and narrator-matching (or the source asserts no
 *  narrators). When tags are missing, siblings tie, or details failed, the
 *  caller leaves "Choose edition" to the user. `ranked` carries every input
 *  ordered by score (highest first, input order preserved on ties) so the
 *  caller can still render the siblings and their distinguishing attributes. */
export function pickClosestRelease(inputs: ReleaseScoreInput[]): PickClosestReleases {
	const scored = inputs.map((input) => ({ input, score: scoreRelease(input) }));
	const ranked = scored
		.map((entry) => entry.score)
		.sort((a, b) => b.score - a.score);

	const viable = scored.filter((entry) => isViable(entry.input, entry.score));
	if (viable.length !== 1) return { best: null, ranked };

	const best = viable[0].score;
	best.uniquelySupported = true;
	return { best, ranked };
}