/** ISO 639 codes may be stored where a human-readable language name is
 *  expected (legacy imports, ffprobe tags). A stored catalog name like
 *  "English" is already a label and must pass through untouched. */
const LANGUAGE_CODE = /^[a-z]{2,3}(?:[-_][a-z0-9]{2,8})*$/i;

const languageNames: Intl.DisplayNames | undefined = (() => {
	try {
		return new Intl.DisplayNames(['en'], { type: 'language' });
	} catch {
		return undefined;
	}
})();

/** Name a stored language value for display: ISO 639 codes become their
 *  English label ("eng" → "English") and the standard undetermined
 *  identifier becomes "Undetermined". Expanded names and codes with no
 *  known label are returned unchanged. */
export function languageLabel(value: string | null | undefined): string {
	const raw = (value ?? '').trim();
	if (!raw || !LANGUAGE_CODE.test(raw)) return raw;
	if (raw.split(/[-_]/)[0].toLowerCase() === 'und') return 'Undetermined';
	let label: string | undefined;
	try {
		label = languageNames?.of(raw);
	} catch {
		// A stored value can be structurally invalid; show it as stored.
		return raw;
	}
	// Intl echoes an unknown code back verbatim; keep the stored spelling.
	return label && label.toLowerCase() !== raw.toLowerCase() ? label : raw;
}
