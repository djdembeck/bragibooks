/**
 * The in-queue signal for a directory listing: a source path is in the
 * pipeline when the server reports a book already at it (pending, matched,
 * or processing). Re-importing it would duplicate the queue item (the
 * server reuses the existing book row), so Import grays the entry out and
 * keeps it out of the selection.
 */
import type { DirectoryEntry } from '#lib/types.js';

/** Whether a listing entry is owned by a book already in the pipeline.
 *  The flag is optional (older responses may omit it): absent means
 *  "unknown", which reads as not in queue — the listing never fails
 *  because the signal is unavailable. */
export function isInQueue(entry: DirectoryEntry): boolean {
	return entry.in_queue === true;
}

/** The word a grayed-out in-queue row states beside its name. One
 *  vocabulary for both desktop and phone rows. */
export const IN_QUEUE_LABEL = 'Already in queue';
