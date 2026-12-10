import { describe, expect, it } from 'vitest';
import {
	explicitPositionFromText,
	pickClosestRelease,
	positionFromText,
	scoreRelease,
	titlePosition,
	type ReleaseScoreInput
} from '../releaseScoring';

function narrator(name: string) {
	return { role: { name: 'narrator' }, person: { name } };
}

function input(overrides: {
	narrators?: string[];
	runtimeMs?: number;
	date?: string;
	publisher?: string;
	language?: string;
	volume?: number;
	release?: Partial<ReleaseScoreInput['release']>;
} = {}): ReleaseScoreInput {
	return {
		sourceNarrators: overrides.narrators ?? [],
		sourceRuntimeMs: overrides.runtimeMs ?? 0,
		sourceDate: overrides.date ?? '',
		sourcePublisher: overrides.publisher ?? '',
		sourceLanguage: overrides.language,
		sourceVolume: overrides.volume ?? 0,
		release: {
			id: 'rel-1',
			title: 'The Book',
			subtitle: null,
			runtimeLengthMs: 0,
			runtimeLengthSec: 0,
			releaseDate: null,
			people: [],
			...overrides.release
		}
	};
}

describe('scoreRelease', () => {
	it('narrator match is case-insensitive', () => {
		const score = scoreRelease(
			input({ narrators: ['Tatiana Maslany'], release: { id: 'r', people: [narrator('TATIANA MASLANY')] } })
		);
		expect(score.narratorMatch).toBe(true);
	});

	it('narrator match splits multi-credit tags on both sides', () => {
		const multi = scoreRelease(
			input({ narrators: ['Sue McCormick'], release: { id: 'r', people: [narrator('Sue McCormick & John Smith')] } })
		);
		expect(multi.narratorMatch).toBe(true);
		const split = scoreRelease(
			input({ narrators: ['Sue McCormick, John Smith'], release: { id: 'r', people: [narrator('John Smith')] } })
		);
		expect(split.narratorMatch).toBe(true);
	});

	it('narrator credits that disagree do not match', () => {
		const score = scoreRelease(
			input({ narrators: ['Sue McCormick'], release: { id: 'r', people: [narrator('John Smith')] } })
		);
		expect(score.narratorMatch).toBe(false);
	});

	it('narrator match is false when the source asserts no narrators', () => {
		const score = scoreRelease(input({ release: { id: 'r', people: [narrator('John Smith')] } }));
		expect(score.narratorMatch).toBe(false);
	});

	it('runtime proximity favors the closer runtime', () => {
		const close = scoreRelease(input({ runtimeMs: 100000, release: { id: 'r', runtimeLengthMs: 105000 } }));
		const far = scoreRelease(input({ runtimeMs: 100000, release: { id: 'r', runtimeLengthMs: 200000 } }));
		expect(close.score).toBeGreaterThan(far.score);
	});

	it('unknown runtime adds no signal', () => {
		const unknown = scoreRelease(input({ release: { id: 'r', runtimeLengthMs: 105000 } }));
		expect(unknown.score).toBe(0);
	});

	it('runtimeLengthSec is the fallback runtime source', () => {
		const score = scoreRelease(input({ runtimeMs: 100000, release: { id: 'r', runtimeLengthSec: 100 } }));
		expect(score.score).toBeCloseTo(0.3);
	});

	it('date agreement adds a small bonus only when both sides have a value', () => {
		const agree = scoreRelease(input({ date: '2008', release: { id: 'r', releaseDate: '2008-09-01T00:00:00Z' } }));
		expect(agree.score).toBeCloseTo(0.1);
		const disagree = scoreRelease(input({ date: '2009', release: { id: 'r', releaseDate: '2008-09-01T00:00:00Z' } }));
		expect(disagree.score).toBe(0);
		const oneSided = scoreRelease(input({ date: '2008', release: { id: 'r' } }));
		expect(oneSided.score).toBe(0);
	});

	it('publisher and language agreement add small bonuses', () => {
		const publisher = scoreRelease(
			input({ publisher: 'Gollancz', release: { id: 'r', publishers: [{ name: 'Gollancz' }] } })
		);
		expect(publisher.score).toBeCloseTo(0.05);
		const language = scoreRelease(input({ language: 'English', release: { id: 'r', language: { name: 'english' } } }));
		expect(language.score).toBeCloseTo(0.05);
	});

	it('volume guard rejects a conflicting asserted position', () => {
		const conflict = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock Book 2' } }));
		expect(conflict.volumeConflict).toBe(true);
		const same = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock Book 3' } }));
		expect(same.volumeConflict).toBe(false);
	});

	it('a release asserting no position never conflicts', () => {
		const none = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock Unabridged' } }));
		expect(none.volumeConflict).toBe(false);
	});

	it('reads the position from the subtitle when the title asserts none', () => {
		const conflict = scoreRelease(input({ volume: 2, release: { id: 'r', title: 'Warlock', subtitle: 'Book 3' } }));
		expect(conflict.volumeConflict).toBe(true);
	});

	it('uniquelySupported stays false until pickClosestRelease judges the set', () => {
		const score = scoreRelease(
			input({ narrators: ['Sue McCormick'], release: { id: 'r', people: [narrator('Sue McCormick')] } })
		);
		expect(score.uniquelySupported).toBe(false);
	});
});

describe('pickClosestRelease', () => {
	it('picks the single viable release and marks it uniquely supported', () => {
		const inputs = [
			input({
				narrators: ['Tatiana Maslany'],
				runtimeMs: 45000000,
				date: '2008',
				release: {
					id: 'maslany',
					title: 'The Hunger Games',
					runtimeLengthMs: 45000000,
					releaseDate: '2008-09-01T00:00:00Z',
					people: [narrator('Tatiana Maslany')]
				}
			}),
			input({
				narrators: ['Tatiana Maslany'],
				runtimeMs: 45000000,
				date: '2008',
				release: {
					id: 'other',
					title: 'The Hunger Games',
					runtimeLengthMs: 45000000,
					releaseDate: '2008-09-01T00:00:00Z',
					people: [narrator('Other Reader')]
				}
			})
		];
		const { best, ranked } = pickClosestRelease(inputs);
		expect(best?.id).toBe('maslany');
		expect(best?.uniquelySupported).toBe(true);
		expect(ranked.map((score) => score.id)).toEqual(['maslany', 'other']);
	});

	it('ranks same-narrator siblings by runtime and date but leaves the pick to the user', () => {
		// Two McCormick editions both match the narrator signal: neither is
		// uniquely supported, but runtime/date still order the ranking.
		const inputs = [
			input({
				narrators: ['Sue McCormick'],
				runtimeMs: 45240000,
				date: '2019',
				release: {
					id: 'newer',
					title: 'Wordbook',
					runtimeLengthMs: 45240000,
					releaseDate: '2019-05-01T00:00:00Z',
					people: [narrator('Sue McCormick')]
				}
			}),
			input({
				narrators: ['Sue McCormick'],
				runtimeMs: 45240000,
				date: '2019',
				release: {
					id: 'older',
					title: 'Wordbook',
					runtimeLengthMs: 40000000,
					releaseDate: '2015-02-02T00:00:00Z',
					people: [narrator('Sue McCormick')]
				}
			})
		];
		const { best, ranked } = pickClosestRelease(inputs);
		expect(best).toBeNull();
		expect(ranked.map((score) => score.id)).toEqual(['newer', 'older']);
	});

	it('rejects the volume-conflicting sibling and keeps the matching one', () => {
		const inputs = [
			input({ volume: 3, release: { id: 'three', title: 'Warlock Book 3' } }),
			input({ volume: 3, release: { id: 'two', title: 'Warlock Book 2' } })
		];
		const { best, ranked } = pickClosestRelease(inputs);
		expect(best?.id).toBe('three');
		expect(best?.uniquelySupported).toBe(true);
		expect(scoreRelease(inputs[1]).volumeConflict).toBe(true);
		expect(ranked.every((score) => !score.uniquelySupported || score.id === 'three')).toBe(true);
	});

	it('leaves the pick open when the only candidate conflicts', () => {
		const inputs = [input({ volume: 3, release: { id: 'two', title: 'Warlock Book 2' } })];
		const { best } = pickClosestRelease(inputs);
		expect(best).toBeNull();
	});

	it('honors a tag-only volume claim: "Book 2" sibling is rejected, a no-position sibling wins', () => {
		// The source asserts volume 3 from a `part` tag with no title
		// position; the guard still rejects the sibling that asserts Book 2.
		const inputs = [
			input({ volume: 3, release: { id: 'two', title: 'The Warhammer Book 2' } }),
			input({ volume: 3, release: { id: 'plain', title: 'The Warhammer Unabridged' } })
		];
		const { best } = pickClosestRelease(inputs);
		expect(best?.id).toBe('plain');
		expect(scoreRelease(inputs[0]).volumeConflict).toBe(true);
	});

	it('reads a colon-segment volume marker as the release position', () => {
		const agree = scoreRelease(input({ volume: 2, release: { id: 'r', title: 'Warlock: Book 2' } }));
		expect(agree.volumeConflict).toBe(false);
		const conflict = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock: Book 2' } }));
		expect(conflict.volumeConflict).toBe(true);
		const word = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock: Volume Three' } }));
		expect(word.volumeConflict).toBe(false);
	});

	it('never reads a bare number in a later segment as a position', () => {
		const bare = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock: 2' } }));
		expect(bare.volumeConflict).toBe(false);
	});

	it('never reads a 4-digit number as a position', () => {
		const year = scoreRelease(input({ volume: 1, release: { id: 'r', title: 'Dune 2021' } }));
		expect(year.volumeConflict).toBe(false);
	});

	it('still reads a first-segment bare number as a position', () => {
		const first = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock 2' } }));
		expect(first.volumeConflict).toBe(true);
	});

	it('never reads a zero-valued token as an asserted position', () => {
		// A title whose only numeric token is zero reads no position, so it
		// must not conflict with a source volume claim (the Go port guards
		// val >= 1). "#0" and "Book 0" are zero reads too.
		const zero = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Series 000' } }));
		expect(zero.volumeConflict).toBe(false);
		const hashZero = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Series #0' } }));
		expect(hashZero.volumeConflict).toBe(false);
		const bookZero = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock Book 0' } }));
		expect(bookZero.volumeConflict).toBe(false);
		// A real position still reads and still conflicts: "Warlock 40" is 40.
		const real = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock 40' } }));
		expect(real.volumeConflict).toBe(true);
	});

	it('reads no position from a range title', () => {
		// "Books 1-3" asserts two positions, so it reads no single position and
		// never conflicts with a source volume claim (box set / omnibus).
		const range = scoreRelease(input({ volume: 2, release: { id: 'r', title: 'Warlock Books 1-3' } }));
		expect(range.volumeConflict).toBe(false);
		const bareRange = scoreRelease(input({ volume: 2, release: { id: 'r', title: 'Collection 1-3' } }));
		expect(bareRange.volumeConflict).toBe(false);
	});

	it('reads no position from an en dash or em dash range', () => {
		// The Go port's inlineRangePattern covers hyphen, en dash, and em
		// dash: "Collection Books 1–3" and "Collection 1—3" read no position
		// and never conflict with a source volume claim.
		const enDash = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Collection Books 1–3' } }));
		expect(enDash.volumeConflict).toBe(false);
		const emDash = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Collection 1—3' } }));
		expect(emDash.volumeConflict).toBe(false);
	});

	it('reads no position from a range in a later colon segment', () => {
		// The explicit-marker parser carries the same range rule: "Collection:
		// Volume 1-3" asserts a range in its later segment, not Book 1.
		const later = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Collection: Volume 1-3' } }));
		expect(later.volumeConflict).toBe(false);
		// An explicit marker WITHOUT a range still reads: "Collection: Book 2".
		const marker = scoreRelease(input({ volume: 2, release: { id: 'r', title: 'Collection: Book 2' } }));
		expect(marker.volumeConflict).toBe(false);
	});

	it('still reads a plain "Book 3" as a position', () => {
		const plain = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Warlock Book 3' } }));
		expect(plain.volumeConflict).toBe(false);
		const wrong = scoreRelease(input({ volume: 4, release: { id: 'r', title: 'Warlock Book 3' } }));
		expect(wrong.volumeConflict).toBe(true);
	});

	it('leaves the pick open when narrator tags are missing and siblings tie', () => {
		const inputs = [
			input({ release: { id: 'a', people: [narrator('Ann Reader')] } }),
			input({ release: { id: 'b', people: [narrator('Bob Reader')] } })
		];
		const { best, ranked } = pickClosestRelease(inputs);
		expect(best).toBeNull();
		expect(ranked.every((score) => !score.uniquelySupported)).toBe(true);
	});

	it('leaves the pick open on a tie between identical viable releases', () => {
		const inputs = [
			input({ narrators: ['Sue McCormick'], release: { id: 'a', people: [narrator('Sue McCormick')] } }),
			input({ narrators: ['Sue McCormick'], release: { id: 'b', people: [narrator('Sue McCormick')] } })
		];
		const { best } = pickClosestRelease(inputs);
		expect(best).toBeNull();
	});

	it('returns no best for an empty candidate set', () => {
		const { best, ranked } = pickClosestRelease([]);
		expect(best).toBeNull();
		expect(ranked).toEqual([]);
	});

	it('never splits a four-digit hash number into volume tokens', () => {
		// "#2024" is one out-of-width token (a year), never split into
		// "#202" + "4": neither reader may assert a position under the
		// four-digit rule. A three-digit hash still reads.
		expect(positionFromText('Series #2024')).toBeNull();
		expect(explicitPositionFromText('Series #2024')).toBeNull();
		expect(titlePosition('Series #2024')).toBeNull();
		expect(positionFromText('Series #202')).toBe(202);
		expect(explicitPositionFromText('Series #202')).toBe(202);
		// The scorer agrees: a four-digit hash never conflicts with a
		// source volume claim (it asserts no position).
		const year = scoreRelease(input({ volume: 4, release: { id: 'r', title: 'Series #2024' } }));
		expect(year.volumeConflict).toBe(false);
		const real = scoreRelease(input({ volume: 202, release: { id: 'r', title: 'Series #202' } }));
		expect(real.volumeConflict).toBe(false);
		const mismatch = scoreRelease(input({ volume: 3, release: { id: 'r', title: 'Series #202' } }));
		expect(mismatch.volumeConflict).toBe(true);
	});
});