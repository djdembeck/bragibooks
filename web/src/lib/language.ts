/** The ISO 639-2 identifier for an undetermined language. ffprobe writes
 *  it as a source tag, and legacy imports can store it as books.language;
 *  it is not a language name, so the UI names it.
 *
 *  Every other stored value is shown as stored. books.language holds the
 *  catalog's expanded names, and a short name can look like a code: "Ga"
 *  names the Ga language, it is not the Irish tag "ga". */
export function languageLabel(value: string | null | undefined): string {
	const raw = (value ?? '').trim();
	return raw.toLowerCase() === 'und' ? 'Undetermined' : raw;
}
