<script lang="ts">
	import { onDestroy } from 'svelte';
	import { get, post, put, del, ApiError } from '#lib/api.js';
	import { Pencil, Trash2 } from '@lucide/svelte';
	import { PageHeader, Button, Alert, ErrorDetail, Skeleton, Spinner, DirPicker, Modal, PathFormatBuilder } from '#lib/components/index.js';
	import { parseParts, validateScheme, trimSegment } from '#lib/scheme.js';
	import { getEngineCapabilities, refreshEngineCapabilities } from '#lib/engineCapabilities.svelte.js';
	import type { AudiobookDBAPIKeyStatus, AudiobookDBQuotaResult, Settings, OutputProfile, IndexStatus, IndexState, OutputIndexStatus } from '#lib/types.js';
	import { delayedLoad, type DelayedLoadState } from '#lib/delayedLoad.svelte.js';
	import { toCleanedError, type CleanedAdbError } from '#lib/adbError.js';
	import { Save, FolderOpen, Check, Copy, Plus } from '@lucide/svelte';

	type PathField = 'input_dir' | 'output_dir' | 'completed_dir';

	const credentialOutcomes: Record<AudiobookDBAPIKeyStatus['outcome'], { label: string; hint?: string; historyLabel?: string }> = {
		accepted: { label: 'Key valid', historyLabel: 'Last lookup succeeded' },
		rejected: { label: 'Key rejected', hint: 'Check the key and make sure your AudiobookDB account email is verified.' },
		rate_limited: { label: 'Rate limited', hint: 'Try again later. Rate limits can apply even when you have daily units left.' },
		connection_error: { label: 'Connection failed', hint: "Check your server's connection to AudiobookDB and try again." },
		service_error: { label: 'AudiobookDB service error', hint: 'Try the lookup again later.' },
		unexpected_response: { label: 'Unreadable response', hint: 'Try again later.' },
		request_rejected: { label: 'Lookup rejected', hint: 'Try a different lookup.' },
		missing_scope: { label: 'Missing catalog permissions', hint: 'Use a key with the Catalog read and search preset.' }
	};

	const audiobookDBAPIAccess = 'https://audiobookdb.org/settings/api-key';
	const catalogRead = 'catalog:read';
	const catalogSearch = 'catalog:search';
	const scopeLabels = new Map([
		[catalogRead, 'Catalog read'],
		[catalogSearch, 'Catalog search'],
		['catalog:write', 'Catalog contributions and editing'],
		['catalog:repair', 'Catalog repair'],
		['shelves:read', 'Read own shelves'],
		['shelves:write', 'Write own shelves']
	]);
	const quotaMessages: Record<Exclude<AudiobookDBQuotaResult['state'], 'available'>, string> = {
		unsupported: 'This AudiobookDB endpoint does not offer a quota check yet. Catalog lookups are unchanged.',
		rejected: 'AudiobookDB did not accept this quota check. Catalog lookups may still work. Check the key and verify your account email.',
		rate_limited: 'AudiobookDB limited quota checks. Try again later. This does not tell you how many daily units are left.',
		unavailable: 'Could not check the key and quota. Try again later.',
		no_key: 'No active key. Reload Settings to see the current key status.'
	};

	let settings = $state<Settings | null>(null);
	let quotaResult = $state<AudiobookDBQuotaResult | null>(null);
	let quotaCheckedAt = $state<Date | null>(null);
	let quotaRequest = $state<AbortController | null>(null);
	const customAudiobookDBURL = $derived.by(() => {
		const url = settings?.audiobookdb_base_url?.trim();
		const base = url?.replace(/\/+$/, '');
		return base === 'https://api.audiobookdb.org/api' || base === 'https://audiobookdb.org/api' ? undefined : url;
	});
	let pickerOpen = $state(false);
	let pickerField = $state<PathField>('input_dir');
	// Source index status (GET /api/index). `indexStatus` mirrors the last
	// response; `indexRefreshing` marks the manual refresh in flight.
	let indexStatus = $state<IndexStatus | null>(null);
	let indexRefreshing = $state(false);
	let indexRefreshError = $state<string | null>(null);
	// The indexing preference as it is saved on the server, at load time and
	// after each save. The checkbox edits the draft `settings` object; until
	// Save lands, the server index is still off, so its live controls must
	// not be presented as operational.
	let indexingSaved = $state<boolean | null>(null);
	let outputIndexStatus = $state<OutputIndexStatus | null>(null);
	let outputIndexRefreshing = $state(false);
	let outputIndexRefreshError = $state<string | null>(null);
	let outputIndexSaved = $state<boolean | null>(null);
	// True when the operator toggled the output-indexing checkbox since the
	// last save/load. The echoed effective value (G4) is a DISPLAY value
	// only: save() strips it from the PUT body unless this is true, so an
	// unrelated save cannot submit the pin's effective true as an explicit
	// change the backend would persist (finding 4848470624).
	let outputIndexToggled = $state(false);
	// Generation counter for output-index status requests (C25). Every
	// consumer that applies a status response tags its dispatch with this
	// counter and applies the response only while its tag is still the
	// latest dispatched. An older response — a save-triggered read resolving
	// after a newer Refresh or effect read — must not clobber the
	// queued/running state the newer request owns, which would strand
	// outputIndexRefreshing true and leave Refresh disabled. Plain (not
	// $state): reading it must not re-run the $effects that use it.
	let outputIndexRequestGen = 0;
	// Refresh ownership (D17) is tracked separately from the status-read
	// generation: the generation guard orders STATUS READS, but a refresh's
	// state must survive a status read that supersedes its dispatch and
	// then fails. outputIndexRefreshOwned marks that a refresh POST owns the
	// current refreshing state; the owner clears it when its POST resolves
	// (success or failure), and a failed superseding status read recovers the
	// refresh state instead of stranding it true. Plain (not $state).
	let outputIndexRefreshOwned = false;
	// Tracks whether a superseding status read SUCCEEDED after the current
	// refresh POST was dispatched (R-05). A successful newer read owns the
	// state and its status must not be overwritten by the older POST
	// response. Plain (not $state): reading it must not re-run $effects.
	let outputIndexSupersedingReadApplied = false;
	// The server's scan generation the page has last APPLIED (finding #10).
	// The server generation is the authoritative ordering: a GET that reaches
	// the server BEFORE a POST queues its refresh describes the PREVIOUS scan
	// (an OLDER generation), and its response must not take priority over the
	// POST's newer queued state even though request order would give the GET
	// precedence. Comparing server generations — not just request order —
	// rejects that stale response. Plain (not $state): reading it must not
	// re-run $effects.
	let outputIndexAppliedGeneration = 0;
	// The server generation of the last superseding status read that was
	// APPLIED while a refresh POST owned the state (finding #10). The POST's
	// response overrides a superseding read whose generation is OLDER than
	// the POST's: the read describes the previous scan, the POST describes
	// the queued scan, and the queued scan is the state the operator just
	// created. Plain (not $state): reading it must not re-run $effects.
	let outputIndexSupersedingGeneration = 0;
	// True once a refresh has been dispatched (finding #3). A save-triggered
	// GET that read generation 0 before the first refresh and delivers after
	// the POST applied generation 1 would replace the queued status with the
	// old terminal status and stop polling; this flag makes the stale guard
	// active from the first refresh onward, independent of the applied
	// generation's value. Plain (not $state).
	let outputIndexRefreshDispatched = false;
	// The applied generation captured at the LAST refresh dispatch (finding
	// #E/#G), used by the refresh POST's own response reconciliation. Status
	// reads capture their OWN dispatch baseline: this POST baseline predates
	// the poller applying that refresh's terminal generation, so comparing a
	// gen-0 failure against it would mark a present root failure stale and
	// discard it. Plain (not $state).
	let outputIndexRefreshDispatchGeneration = 0;
	// The server generation of the last TERMINAL (complete/failed/stale/
	// disabled) status the page has OBSERVED through ANY consumer — the
	// poller included (finding #12). The POST reconciliation must preserve
	// an already observed terminal state even when a poller applied a
	// superseding generation before the POST response landed: a save-
	// triggered GET applying running1 before the POST queued generation 2,
	// then a poller applying complete2, would otherwise let the delayed
	// queued2 replace the completed status. This baseline tracks the
	// poller-applied terminal generation too, so the POST accepts only a
	// genuinely newer scan generation. Plain (not $state).
	let outputIndexObservedTerminalGeneration = 0;
	// Refresh dispatch epoch (finding #35): incremented at every refresh
	// dispatch. A poll tick captures the epoch at its dispatch; if the epoch
	// changed before the response lands, a refresh was dispatched AFTER the
	// poll's request went out — the poll's response predates the refresh, and
	// a gen-0 failure it carries describes the filesystem BEFORE the refresh
	// queued its scan. Such a response must not clear the busy flag or stop
	// polling while the refresh's scan may still be running. Plain (not
	// $state): reading it must not re-run $effects.
	let outputIndexRefreshDispatchEpoch = 0;
	// Applied-status revision (review findings on #657). Incremented every
	// time a status response is APPLIED to the page. A server scan generation
	// cannot order a gen-0 root failure (a root error bypasses it) or two
	// updates at the same generation, so every request captures this revision
	// at dispatch: if it changed before the response landed, the response may
	// predate what the page now shows. One-shot reads then confirm with one
	// bounded fresh GET instead of applying or silently dropping the
	// ambiguous result. Plain (not $state): reading it must not re-run
	// $effects.
	let outputIndexAppliedRevision = 0;

	const pickerTitles: Record<PathField, string> = {
		input_dir: 'Choose input directory',
		output_dir: 'Choose output directory',
		completed_dir: 'Choose completed directory'
	};

	function openPicker(field: PathField) {
		pickerField = field;
		pickerOpen = true;
	}

	function onPick(path: string) {
		if (!settings) return;
		settings[pickerField] = path;
		pickerOpen = false;
	}
	const dl: DelayedLoadState = delayedLoad({ delay: 200 });
	let saving = $state(false);
	let saved = $state(false);
	// True when the last Save click was stopped by form validation. Rendered
	// beside the button (the offending field may be far above the save bar)
	// and reset by the next save attempt.
	let validationBlocked = $state(false);
	let saveError = $state<CleanedAdbError | null>(null);
	// Auto-clear for the success message. Kept so a second save inside the
	// first message's 3 s window restarts the countdown instead of letting
	// the first timer cut the new confirmation short.
	let savedTimer: ReturnType<typeof setTimeout> | undefined;
	// The last binary value the SERVER confirmed. Initialized from the
	// loaded settings and updated only from successful saves: the draft
	// (settings.m4b_merge_binary) is mutated by the input before the save,
	// so comparing the response against it can never detect a swap.
	let serverConfirmedBinary = $state('');

	function resetQuotaCheck() {
		quotaRequest?.abort();
		quotaRequest = null;
		quotaResult = null;
		quotaCheckedAt = null;
	}

	// Set when the component is destroyed: a settings load that resolves
	// after teardown must not start the background quota check for a page
	// that is already gone (the operator left while GET /settings was pending).
	let destroyed = false;

	onDestroy(() => {
		destroyed = true;
		resetQuotaCheck();
	});

	async function checkAudiobookDBQuota() {
		if (!settings?.audiobookdb_api_key_set || saving || quotaRequest) return;
		const request = new AbortController();
		quotaRequest = request;
		quotaResult = null;
		quotaCheckedAt = null;
		try {
			const result = await post<AudiobookDBQuotaResult>('/settings/audiobookdb/quota', null, { signal: request.signal });
			if (request.signal.aborted) return;
			quotaResult = result;
			if (result.state === 'available') quotaCheckedAt = new Date();
		} catch {
			if (!request.signal.aborted) quotaResult = { state: 'unavailable' };
		} finally {
			if (quotaRequest === request) quotaRequest = null;
		}
		// A quota result that falls back to the passive lookup snapshot
		// (unsupported, rejected, rate_limited, unavailable, or no_key)
		// leaves the panel showing the last catalog observation. Refresh
		// it from GET /settings so a newer observation recorded in another
		// tab is shown; the quota endpoint itself is never re-requested.
		if (settings && quotaResult && quotaResult.state !== 'available') {
			// Re-register the controller for the refresh so resetQuotaCheck
			// can abort it: a key-changing save during the refresh must not
			// let this GET restore the previous credential's verdict.
			quotaRequest = request;
			try {
				const fresh = await get<Settings>('/settings', { signal: request.signal });
				if (request.signal.aborted || !settings) return;
				settings.audiobookdb_api_key_set = fresh.audiobookdb_api_key_set;
				settings.audiobookdb_api_key_env_managed = fresh.audiobookdb_api_key_env_managed;
				settings.audiobookdb_api_key_status = fresh.audiobookdb_api_key_status ?? null;
				// The same identity rule as the other GET consumers: a
				// credential change clears the fallback verdict and the
				// check results, so the old key's verdict is never shown
				// beside the new key's snapshot. Compare the raw identity
				// token against the last known one: the one-shot
				// _changed flag was already consumed by another tab's PUT,
				// so it reports false here even though the credential
				// moved (a no-op save would report the same token).
				if (settings.audiobookdb_api_key_id !== undefined && fresh.audiobookdb_api_key_id !== settings.audiobookdb_api_key_id) {
					resetQuotaCheck();
				}
				settings.audiobookdb_api_key_id = fresh.audiobookdb_api_key_id;
			} catch {
				// A failed or aborted refresh leaves the previous snapshot
				// shown.
			} finally {
				if (quotaRequest === request) quotaRequest = null;
			}
		}
	}

	async function load() {
		await dl.run(async () => {
			settings = await get<Settings>('/settings', {});
			indexingSaved = settings.indexing_enabled === true;
			outputIndexSaved = settings.output_indexing_enabled === true;
			// Seed the swap-detection baseline from the server's confirmed
			// value (see serverConfirmedBinary below).
			serverConfirmedBinary = settings.m4b_merge_binary;
		});
		// The background check runs once per page load so the operator never
		// has to click for the key's quota and permissions. A key-changing
		// save resets the results and the manual button re-checks; the
		// background check does not re-run on its own. A load that resolves
		// after teardown skips the check: the page is gone.
		if (!destroyed && settings?.audiobookdb_api_key_set) void checkAudiobookDBQuota();
	}

	$effect(() => {
		load();
	});

	// Fetch the index status once settings settle; the poller below keeps it
	// fresh only while a scan is in flight. A failed read just hides the
	// status line — the toggle and Refresh now are unaffected.
	$effect(() => {
		// Only when the server actually has indexing on (not a draft).
		if (!settings?.indexing_enabled || indexingSaved !== true) return;
		let cancelled = false;
		void get<IndexStatus>('/index')
			.then((st) => {
				// A response that resolves AFTER a manual refresh started
				// is older than the in-flight scan: applying it would
				// overwrite the queued running state with the pre-refresh
				// terminal, stop the poller while indexRefreshing is
				// still true, and leave Refresh disabled indefinitely.
				if (!cancelled && !indexRefreshing) indexStatus = st;
			})
			.catch(() => {});
		return () => {
			cancelled = true;
		};
	});

	// Poll the index while a scan is in flight; stop at any terminal status.
	// The generation guard means a stale terminal from a prior scan can never
	// be misread as this page's refresh completing.
	$effect(() => {
		const st = indexStatus?.state;
		if (!st || !['queued', 'running'].includes(st.status)) return;
		let cancelled = false;
		const gen = st.generation;
		const tick = async () => {
			while (!cancelled) {
				await new Promise((r) => setTimeout(r, 1000));
				if (cancelled) return;
				try {
					const cur = await get<IndexStatus>('/index');
					if (cancelled) return;
					// A terminal at a NEWER generation supersedes ours (a
					// root-change rescan republishes the mirror under its
					// own generation, after which ours is never visible
					// again): accept it, or "Refresh now" stays spinning
					// past its scan. An OLDER generation's terminal must
					// NOT be assigned to indexStatus: that write re-runs
					// this effect (indexStatus is a tracked dependency),
					// tears down the poller, and the replacement effect
					// sees a terminal status and exits WITHOUT starting a
					// new poller — leaving indexRefreshing true and
					// Refresh disabled for a scan that is still running.
					// Skip the assignment and keep polling for our
					// generation's (or a newer one's) terminal.
					if (cur.state.generation >= gen) {
						indexStatus = cur;
						if (!['queued', 'running'].includes(cur.state.status)) {
							indexRefreshing = false;
							return;
						}
					}
				} catch {
					// transient read failure: keep polling
				}
			}
		};
		void tick();
		return () => {
			cancelled = true;
		};
	});

	// Read output-index coverage only after the preference is saved. Queue
	// needs a fresh scan state before it can trust a missing candidate.
	// The read is tagged with the request generation (C25): a response that
	// resolves AFTER a newer Refresh or save read started is older than the
	// in-flight request, and applying it would overwrite the queued/running
	// state with a pre-refresh terminal — stranding outputIndexRefreshing
	// true and leaving Refresh disabled. A read that FAILS while it owns the
	// generation recovers the refresh state (D17): the generation guard must
	// not discard a refresh's successful POST response and leave the flag
	// stuck true with no poller.
	$effect(() => {
		if (!settings?.output_indexing_enabled || outputIndexSaved !== true) return;
		let cancelled = false;
		const gen = ++outputIndexRequestGen;
		// Capture the applied generation at THIS read's dispatch. A gen-0
		// failure is CURRENT when no newer scan generation was applied since
		// this request went out; the last refresh POST's baseline is older
		// than the read's and would mark a present failure stale once the
		// poller applied that refresh's terminal (finding #E/#G).
		const dispatchGeneration = outputIndexAppliedGeneration;
		// Capture the applied-status revision at THIS read's dispatch: an
		// update applied before the response lands makes it ambiguous.
		const dispatchRevision = outputIndexAppliedRevision;
		void get<OutputIndexStatus>('/output-index')
			.then((status) => {
				if (cancelled || gen !== outputIndexRequestGen) return;
				// Compare SERVER generations, not just request order (finding #10):
				// a read that reached the server BEFORE a POST queued its refresh
				// describes the PREVIOUS scan and must not clobber the POST's newer
				// queued state. The guard applies while the refresh owner is active
				// AND for reads dispatched during a refresh even after the POST
				// settles (finding: stale generations after refresh settles).
				// Finding #3: the guard must be active for generation 0 too — the
				// dispatch generation's `> 0` test is false for the FIRST refresh,
				// so track dispatch with outputIndexRefreshDispatched instead.
				// Finding #31 (guard polarity): the generation guard discards a
				// response whose server generation is older than the applied one
				// while a refresh owns the state OR the read was dispatched during
				// a refresh. A `failed` status with generation 0 (a root error
				// bypasses the stored generation) is EXEMPT from that guard only
				// when it is CURRENT: no newer scan generation was applied SINCE
				// THIS read was dispatched (its own baseline, not the last refresh
				// POST's — the poller applies that refresh's newer terminal, which
				// would otherwise mark a present failure stale). A read can reach
				// the server before a refresh queues its scan and deliver AFTER
				// the poller applied a newer complete generation; that failure
				// predates the newer scan and is stale — discarded. A CURRENT
				// gen-0 failure (no newer scan applied since dispatch) is NOT
				// stale and applies, so #29's present-state failure is preserved.
				// The return fires only when the response is stale AND it is not
				// an exempt current failure.
				const gen0Failure = status.status === 'failed' && status.generation === 0;
				// A root failure carries no scan generation: when any status
				// was applied while this read was in flight, request order
				// cannot say whether the failure was sampled before it.
				// Confirm before rejecting it as stale by generation.
				if (gen0Failure && dispatchRevision !== outputIndexAppliedRevision) {
					if (!cancelled) void requestOutputIndexStatus(false);
					return;
				}
				const gen0FailureStale =
					gen0Failure && outputIndexAppliedGeneration > dispatchGeneration;
				// A CURRENT gen-0 failure is EXEMPT from the generation guard:
				// it describes the present filesystem state, not a scan
				// generation. Named positively so the guard below cannot be
				// re-inverted by a later edit.
				const gen0FailureIsExempt = gen0Failure && !gen0FailureStale;
				if (
					(outputIndexRefreshOwned || outputIndexRefreshDispatched) &&
					status.generation < outputIndexAppliedGeneration &&
					!gen0FailureIsExempt
				) {
					return;
				}
				// The page applied a status update while this read was in
				// flight (a same-generation completion, or a failure): the
				// response may predate it. Do not trust or silently drop it —
				// confirm with one bounded fresh read. A read dispatched after
				// the update captured this revision and applies normally.
				if (dispatchRevision !== outputIndexAppliedRevision) {
					if (!cancelled) void requestOutputIndexStatus(false);
					return;
				}
				// Finding #23: when recording an observed terminal generation,
				// ensure the state that suppresses the POST is consistent with
				// what the UI actually shows. If the read is terminal and the
				// busy flag is set, the UI is NOT showing a terminal status —
				// apply the status (or clear the busy flag) so the page ends up
				// either showing the applied terminal status with polling stopped,
				// or showing the queued status with a poller running. Never "busy
				// with no poller and no visible progress".
				// Applying this response is a status update: any read already
				// in flight must reconfirm against the new state.
				outputIndexAppliedRevision++;
				if (!outputIndexRefreshing) outputIndexStatus = status;
				outputIndexAppliedGeneration = status.generation;
				if (!['queued', 'running'].includes(status.status)) {
					outputIndexObservedTerminalGeneration = status.generation;
					// Finding #23: a terminal status observed while the busy flag
					// is set must clear it — otherwise the POST reconciliation
					// suppresses the delayed POST response and the page is left
					// busy with no poller and no visible progress.
					if (outputIndexRefreshing) {
						outputIndexStatus = status;
						outputIndexRefreshing = false;
					}
				}
			})
			.catch(() => {
				// A failed read must not strand a refresh it superseded
				// (D17): when this read owned the generation and a refresh
				// POST is still in flight, recover the refresh state so the
				// owner's response applies when it lands.
				if (!cancelled && gen === outputIndexRequestGen && outputIndexRefreshOwned) {
					outputIndexRefreshing = true;
				}
			});
		return () => {
			cancelled = true;
		};
	});

	$effect(() => {
		const status = outputIndexStatus;
		if (!status || !['queued', 'running'].includes(status.status)) return;
		let cancelled = false;
		const generation = status.generation;
		const tick = async () => {
			while (!cancelled) {
				await new Promise((resolve) => setTimeout(resolve, 1000));
				if (cancelled) return;
				// Finding #35: capture the refresh dispatch epoch BEFORE the
				// poll's request goes out. If the epoch changes before the
				// response lands, a refresh was dispatched after this poll's
				// request — the poll's response predates the refresh.
				const dispatchEpoch = outputIndexRefreshDispatchEpoch;
				// Finding #E/#G: capture the applied generation at THIS poll's
				// dispatch, so the gen-0 failure comparison uses the poll's OWN
				// baseline. A refresh POST publishes `queued` at generation N,
				// making outputIndexAppliedGeneration N while
				// outputIndexRefreshDispatchGeneration is still the previous
				// generation; a poll sent AFTER that update would otherwise
				// reject a fresh failed/0 response as stale (N > previous
				// dispatch), leaving Refresh disabled while the root stays
				// unavailable. The poll's own dispatch baseline fixes this.
				const pollDispatchGeneration = outputIndexAppliedGeneration;
				// Capture the applied-status revision at THIS poll request's
				// dispatch: a status applied while it is in flight makes the
				// response ambiguous, so the next tick revalidates.
				const pollRevision = outputIndexAppliedRevision;
				try {
					const current = await get<OutputIndexStatus>('/output-index');
					if (cancelled) return;
					// Finding #31 (guard polarity) + #35 (pre-refresh dispatch):
					//
					// The start-generation comparison (`current.generation >=
					// generation`) accepts the poller's own scan and any newer
					// one. A `failed` status with generation 0 (a root error
					// bypasses the stored generation) never matches that
					// comparison once the scan generation is above 0, so it
					// needs its own branch — but ONLY when the failure is
					// CURRENT: no newer scan generation was applied since the
					// failure's own dispatch baseline (outputIndexRefresh-
					// DispatchGeneration, captured at the last refresh dispatch).
					// A save-triggered GET that reached the server before a
					// refresh queued its scan can deliver a stale failed/gen-0
					// AFTER the poller applied a newer complete generation; a
					// CURRENT gen-0 failure (the failure's own dispatch
					// baseline is still the applied generation) applies.
					const gen0Failure = current.status === 'failed' && current.generation === 0;
					const gen0FailureStale =
						gen0Failure && outputIndexAppliedGeneration > pollDispatchGeneration;
					const gen0Applies = gen0Failure && !gen0FailureStale;
					// Finding #35: a poll whose dispatch epoch changed before
					// its response landed predates a refresh dispatched after
					// the poll's request. A gen-0 failure delivered by such a
					// poll is a PRE-REFRESH failure: it describes the
					// filesystem BEFORE the refresh queued its scan, and
					// applying it would clear outputIndexRefreshing and exit
					// while the refresh's new scan may still be running (a
					// later queued POST response cannot restore the busy flag
					// once the poller cleared it). Reject it: keep polling so
					// the refresh's own result applies through a later poll.
					const pollPreRefresh = dispatchEpoch !== outputIndexRefreshDispatchEpoch;
					// A status update applied while this poll's request was in
					// flight makes the response ambiguous; keep polling so the
					// next tick revalidates it against the current state.
					if (pollRevision !== outputIndexAppliedRevision) continue;
					if (current.generation >= generation || (gen0Applies && !pollPreRefresh)) {
						outputIndexAppliedRevision++;
						outputIndexStatus = current;
						outputIndexAppliedGeneration = current.generation;
						if (!['queued', 'running'].includes(current.status)) {
							// Finding #12: record the terminal generation the
							// poller observed so the POST reconciliation preserves
							// it instead of replacing the completed status with a
							// delayed queued response.
							outputIndexObservedTerminalGeneration = current.generation;
							outputIndexRefreshing = false;
							return;
						}
					}
				} catch {
					// Keep polling through a transient status-read failure.
				}
			}
		};
		void tick();
		return () => {
			cancelled = true;
		};
	});

	async function refreshIndex() {
		if (!settings || settings.indexing_enabled !== true) return;
		indexRefreshError = null;
		try {
			const res = await post<{ state: IndexState }>('/index/refresh', {});
			if (res?.state) {
				indexRefreshing = true;
				indexStatus = { enabled: true, state: res.state };
			}
		} catch (e) {
			indexRefreshError = toCleanedError(e).message;
		}
	}

	// Fetch the output-index coverage state and apply it only while this
	// request is still the latest dispatched generation. The save-triggered
	// read uses this: an older response (resolving after a newer Refresh or
	// effect read) must not clobber the queued/running state the newer
	// request owns, which would strand outputIndexRefreshing true and leave
	// Refresh disabled (C25). A failed read while a refresh POST owns the
	// state recovers the refresh flag (D17) instead of stranding it.
	async function requestOutputIndexStatus(allowConfirm = true): Promise<OutputIndexStatus | null> {
		const gen = ++outputIndexRequestGen;
		// THIS read's dispatch baseline (see the effect read's comment). The
		// last refresh POST's baseline predates the poller applying that
		// refresh's terminal, so it would discard a current gen-0 failure.
		const dispatchGeneration = outputIndexAppliedGeneration;
		// Capture the applied-status revision at THIS read's dispatch (see
		// the effect read's comment).
		const dispatchRevision = outputIndexAppliedRevision;
		try {
			const status = await get<OutputIndexStatus>('/output-index');
			if (gen !== outputIndexRequestGen) return null;
			// Compare SERVER generations, not just request order (finding #10):
			// a GET that reached the server BEFORE a POST queued its refresh
			// describes the PREVIOUS scan (an OLDER generation) even though its
			// request was dispatched later. Such a stale response must not take
			// priority over the POST's newer queued state — reject it when the
			// refresh owns the state OR the read was dispatched during a refresh
			// (even after the POST settles), and the server generation is older
			// than the last applied one.
			// Finding #3: the guard must be active for generation 0 too — the
			// dispatch generation's `> 0` test is false for the FIRST refresh,
			// so track dispatch with outputIndexRefreshDispatched instead.
			// Finding #31 (guard polarity): a `failed` status with generation 0
			// (a root error bypasses the stored generation) is EXEMPT from the
			// generation guard only when it is CURRENT — no newer scan
			// generation was applied SINCE this request was dispatched (the
			// effect read's comment carries the full rationale; the same rule
			// applies to every status-read consumer). This save-triggered GET
			// can reach the server before a refresh queues its scan and
			// deliver AFTER the poller applied a newer complete generation:
			// that failure predates the newer scan (STALE) and is discarded. A
			// CURRENT gen-0 failure (no newer scan applied since dispatch) is
			// NOT stale and applies. The return fires only when the response is
			// stale AND it is not an exempt current failure.
			const gen0Failure = status.status === 'failed' && status.generation === 0;
			// A root failure carries no scan generation: when any status was
			// applied while this read was in flight, request order cannot say
			// whether the failure was sampled before it. Confirm before
			// rejecting it as stale by generation.
			if (gen0Failure && dispatchRevision !== outputIndexAppliedRevision) {
				return allowConfirm ? requestOutputIndexStatus(false) : null;
			}
			const gen0FailureStale =
				gen0Failure && outputIndexAppliedGeneration > dispatchGeneration;
			// A CURRENT gen-0 failure is EXEMPT from the generation guard (it
			// describes the present filesystem state, not a scan generation).
			const gen0FailureIsExempt = gen0Failure && !gen0FailureStale;
			if (
				(outputIndexRefreshOwned || outputIndexRefreshDispatched) &&
				status.generation < outputIndexAppliedGeneration &&
				!gen0FailureIsExempt
			) {
				return null;
			}
			// The page applied a status update while this read was in flight:
			// the response may predate it. Confirm with one bounded fresh GET
			// instead of trusting or silently dropping the ambiguous result.
			if (dispatchRevision !== outputIndexAppliedRevision) {
				return allowConfirm ? requestOutputIndexStatus(false) : null;
			}
			// A successful read applies the busy flag only for a terminal
			// status (G2): an active (queued/running) response must not
			// clear outputIndexRefreshing while a refresh owns it.
			outputIndexAppliedRevision++;
			outputIndexStatus = status;
			outputIndexAppliedGeneration = status.generation;
			if (!['queued', 'running'].includes(status.status)) {
				outputIndexRefreshing = false;
				// Finding #12: record the terminal generation this read
				// observed so the POST reconciliation preserves it.
				outputIndexObservedTerminalGeneration = status.generation;
			}
			// R-05: mark that a superseding read succeeded so the older
			// POST response does not overwrite this newer status. Record its
			// SERVER generation too (finding #10): the POST's response must
			// override a superseding read whose generation is OLDER than the
			// POST's — the read describes the previous scan, the POST the
			// queued scan the operator just created.
			if (outputIndexRefreshOwned) {
				outputIndexSupersedingReadApplied = true;
				outputIndexSupersedingGeneration = status.generation;
			}
			return status;
		} catch {
			// A failed read leaves the last known state; when a refresh POST
			// owns the refreshing state, recover it so the owner's response
			// applies when it lands (D17).
			if (gen === outputIndexRequestGen && outputIndexRefreshOwned) {
				outputIndexRefreshing = true;
			}
			return null;
		}
	}

	async function refreshOutputIndex() {
		if (!settings?.output_indexing_enabled || outputIndexSaved !== true) return;
		outputIndexRefreshError = null;
		outputIndexRefreshing = true;
		// Tag the refresh FIRST: the POST bumps the server generation, so
		// the guard must reject any status response dispatched before this
		// click from applying over it. The refresh owns the refreshing state
		// (D17) independently of the status-read generation: a status read
		// that supersedes this dispatch and then fails must not strand the
		// flag, and this owner's response always applies when it lands.
		const gen = ++outputIndexRequestGen;
		outputIndexRefreshOwned = true;
		outputIndexSupersedingReadApplied = false;
		// Record the server generation at dispatch time so the guard can
		// reject stale responses from reads dispatched during this refresh,
		// even after the POST settles (finding: stale generations after
		// refresh settles). Finding #3: also set the dispatched flag so the
		// guard is active for the FIRST refresh (dispatch generation 0).
		outputIndexRefreshDispatchGeneration = outputIndexAppliedGeneration;
		outputIndexRefreshDispatched = true;
		// Finding #35: bump the dispatch epoch so polls already in flight
		// (dispatched before this refresh) are rejected when they carry a
		// pre-refresh gen-0 failure.
		outputIndexRefreshDispatchEpoch++;
		// Capture the dispatch epoch so a newer refresh that starts while
		// this POST awaits its confirmation owns the state.
		const postEpoch = outputIndexRefreshDispatchEpoch;
		// Capture the applied-status revision at dispatch: a status update
		// applied while this POST is in flight makes its snapshot ambiguous.
		const postRevision = outputIndexAppliedRevision;
		try {
			const status = await post<OutputIndexStatus>('/output-index/refresh', {});
			// A newer refresh may have been dispatched while this POST was in
			// flight (an intervening terminal read re-enabled Refresh). It
			// owns the busy flag and request generation now: this POST must
			// not clear them, launch a confirmation under it, or publish its
			// snapshot.
			if (postEpoch !== outputIndexRefreshDispatchEpoch) {
				return;
			}
			outputIndexRefreshOwned = false;
			// G3/R-05: reconcile generations — an older POST response must
			// not overwrite a newer status the page already APPLIED. A
			// status read dispatched after this POST (a newer generation)
			// that SUCCEEDED owns the state; this response only applies
			// while no superseding read has been applied. A FAILED
			// superseding status read (D17) recovers the refresh state but
			// applies no status of its own, so it must not discard this
			// response: a `queued` result is the state the POST created,
			// and discarding it leaves the page with a terminal last
			// status, no poller, and Refresh stuck disabled until reload.
			// The superseding-read flag distinguishes the two: a
			// successful newer read set it true, while a failed one left
			// it false — so applying only when the flag is false (or the
			// generation is still latest) never clobbers a newer applied
			// status.
			if (status) {
				// A status update applied while this POST was in flight means
				// its snapshot may predate a failure the page already shows.
				// Confirm with one bounded fresh read instead of letting the
				// older snapshot replace the visible state (Mira review).
				if (postRevision !== outputIndexAppliedRevision) {
					const confirmed = await requestOutputIndexStatus(false);
					// A newer refresh dispatched while the confirmation was in
					// flight owns the state; this POST must not publish its old
					// snapshot through the fallback.
					if (postEpoch !== outputIndexRefreshDispatchEpoch) {
						return;
					}
					if (confirmed) {
						if (['queued', 'running'].includes(confirmed.status)) {
							outputIndexRefreshing = true;
						}
						return;
					}
					// The confirmation failed. Never let this unconfirmed
					// snapshot replace a status applied after dispatch: keep a
					// visible gen-0 root failure, and keep a completion that an
					// unconfirmed failed/0 POST snapshot would regress.
					const postRootFailure = status.status === 'failed' && status.generation === 0;
					if (
						postRootFailure ||
						(outputIndexStatus?.status === 'failed' && outputIndexStatus.generation === 0)
					) {
						// Keep the retained status. This POST still owns the
						// epoch (checked above); a retained terminal has no
						// poller left to clear the busy flag, so clear it now.
						// A retained queued/running status keeps the poller's
						// busy state.
						if (outputIndexStatus && !['queued', 'running'].includes(outputIndexStatus.status)) {
							outputIndexRefreshing = false;
						}
						return;
					}
				}
				// A superseding read that succeeded while this POST owned the
				// state normally blocks this response (R-05). But a read that
				// reached the server BEFORE this POST queued the refresh
				// describes the PREVIOUS scan (an OLDER generation) — request
				// order gave it precedence, yet the queued scan is the state
				// the operator just created (finding #10). The POST's response
				// overrides a superseding read whose SERVER generation is older
				// than the POST's; a newer-or-equal superseding read keeps
				// precedence.
				const supersedingStale =
					outputIndexSupersedingReadApplied &&
					status.generation > outputIndexSupersedingGeneration;
				// Finding #12: a TERMINAL status the page already OBSERVED
				// through ANY consumer (the poller included) must be
				// preserved. A save-triggered GET applying running1 before the
				// POST queued generation 2, then a poller applying complete2,
				// would otherwise let this delayed queued2 replace the
				// completed status. The POST accepts its response only when it
				// is genuinely newer than the last observed terminal
				// generation (or no terminal state was observed).
				// Finding #29/#31/#36: a gen-0 failure is EXEMPT from this
				// comparison ONLY when it is CURRENT — no newer scan generation
				// was applied SINCE this POST was dispatched (outputIndexRefresh-
				// DispatchGeneration is the applied generation captured at
				// dispatch). A stale failed/gen-0 that predates a newer applied
				// scan must NOT apply: the `0 <= observed` comparison would
				// otherwise discard a CURRENT gen-0 failure and leave the page
				// with the old terminal status, outputIndexRefreshing true and
				// no poller. The POST response is additionally compared against
				// the APPLIED generation (finding #36): a poller that applied a
				// newer RUNNING generation while the observed TERMINAL
				// generation is still zero would otherwise let a delayed
				// failed/0 POST response pass the terminal comparison and
				// overwrite the running status.
				const gen0Failure = status.status === 'failed' && status.generation === 0;
				const gen0FailureStale =
					gen0Failure && outputIndexAppliedGeneration > outputIndexRefreshDispatchGeneration;
				// A CURRENT gen-0 failure is EXEMPT from both comparisons: it
				// describes the present filesystem state, not a scan generation.
				const gen0FailureIsExempt = gen0Failure && !gen0FailureStale;
				const observedTerminalNewer =
					!gen0FailureIsExempt &&
					status.generation <= outputIndexObservedTerminalGeneration &&
					outputIndexObservedTerminalGeneration > 0;
				const appliedNewer =
					!gen0FailureIsExempt &&
					status.generation < outputIndexAppliedGeneration &&
					outputIndexAppliedGeneration > 0;
				const applied =
					(gen === outputIndexRequestGen || !outputIndexSupersedingReadApplied || supersedingStale) &&
					!observedTerminalNewer &&
					!appliedNewer;
				if (applied) {
					outputIndexAppliedRevision++;
					outputIndexStatus = status;
					outputIndexAppliedGeneration = status.generation;
					if (!['queued', 'running'].includes(status.status)) {
						outputIndexRefreshing = false;
						outputIndexObservedTerminalGeneration = status.generation;
					} else {
						// An active snapshot is the scan this POST queued: keep
						// Refresh disabled until a consumer observes its
						// terminal, even when an intervening read cleared the
						// busy flag.
						outputIndexRefreshing = true;
					}
				}
				// A POST that finishes WITHOUT publishing its snapshot (the
				// generation check above rejected it) must not leave the busy
				// flag set when nothing active is displayed — a retained
				// terminal, or no status at all: the poller that owned it has
				// already stopped, so nothing else clears it (review finding).
				// An active retained status keeps the poller's busy state.
				if (!applied && (!outputIndexStatus || !['queued', 'running'].includes(outputIndexStatus.status))) {
					outputIndexRefreshing = false;
				}
			} else {
				outputIndexRefreshing = false;
			}
		} catch (error) {
			// A newer refresh owns the state; this POST's rejection must not
			// clear its busy flag or display this refresh's error.
			if (postEpoch !== outputIndexRefreshDispatchEpoch) {
				return;
			}
			outputIndexRefreshOwned = false;
			outputIndexRefreshError = toCleanedError(error).message;
			outputIndexRefreshing = false;
		}
	}

	function outputIndexStatusLabel(): string {
		const status = outputIndexStatus;
		if (!settings?.output_indexing_enabled) return '';
		if (!status) return 'Status is not available. Use Refresh now to check.';
		if (status.status === 'queued') return 'Index queued. Starting soon.';
		if (status.status === 'running') return 'Scanning output folders.';
		const detail =
			status.detail ||
			status.roots.find((root) => root.status === status.status && root.detail)?.detail ||
			status.roots.find((root) => root.status !== 'complete' && root.detail)?.detail ||
			'';
		if (status.status === 'failed') {
			return detail ? `Last scan failed. ${detail} Refresh to retry.` : 'Last scan failed. Refresh to retry.';
		}
		if (status.status === 'incomplete') {
			return detail
				? `Last scan is incomplete. ${detail} Refresh to try again.`
				: 'Last scan is incomplete. Refresh to try again.';
		}
		if (status.status === 'stale') {
			return detail
				? `${detail} Refresh to update the index.`
				: 'The last complete scan is more than 24 hours old. Refresh to update the index.';
		}
		if (status.status === 'disabled') return 'Output indexing is off.';
		const entries = status.roots.reduce((total, root) => total + root.entries, 0);
		const runTimes = status.roots
			.map((root) => root.last_run_at ?? '')
			.filter(Boolean)
			.sort();
		const latest = runTimes[runTimes.length - 1];
		const ago = latest ? relativeAgo(latest) : '';
		return ago
			? `${entries.toLocaleString()} audio files indexed. Last checked ${ago}.`
			: `${entries.toLocaleString()} audio files indexed.`;
	}

	function indexStatusLabel(): string {
		const st = indexStatus?.state;
		if (!settings?.indexing_enabled || !st) return '';
		if (st.status === 'queued' || st.status === 'running') {
			// Real progress while the scan runs: a count once the slow
			// per-file pass has its total, a phase line before that.
			const total = st.total ?? 0;
			const extracted = st.extracted ?? 0;
			if (total > 0) return `Reading audio files — ${extracted} of ${total}`;
			if (st.status === 'queued') return 'Index queued — starting…';
			return 'Scanning the input directory…';
		}
		// Terminal statuses are a problem, not freshness — say so and
		// point at Refresh as the recovery. Checked BEFORE the no-run
		// fallback: a first scan interrupted during shutdown is
		// terminal with an empty last_run_at, and must show the
		// interruption (with Refresh guidance), not "Not indexed yet".
		const ago = st.last_run_at ? relativeAgo(st.last_run_at) : '';
		const when = ago ? ` (${ago})` : '';
		if (st.status === 'truncated')
			return `Last index incomplete — ${st.detail || 'some files were not read'}${when}. Use Refresh to finish.`;
		if (st.status === 'interrupted')
			return `Last index was interrupted${when}. Use Refresh to finish.`;
		if (st.status === 'error')
			return `Last index failed — ${st.detail || 'unknown error'}. Use Refresh to retry.`;
		if (!st.last_run_at) return 'Not indexed yet';
		return `${st.entries} sources · last indexed ${ago}`;
	}

	function relativeAgo(iso: string): string {
		const t = Date.parse(iso);
		if (isNaN(t)) return iso;
		const s = Math.max(0, (Date.now() - t) / 1000);
		if (s < 60) return 'just now';
		if (s < 3600) return `${Math.floor(s / 60)}m ago`;
		if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
		return `${Math.floor(s / 86400)}d ago`;
	}

	// Client-side validation helpers
	function validateNonNegativeInt(value: number): string | null {
		// A cleared number input binds undefined, which would stringify away
		// and silently leave the saved count untouched.
		if (typeof value !== 'number' || !Number.isFinite(value)) return 'Enter a CPU count (0 to use all cores)';
		if (value < 0) return 'Must be zero or greater';
		return null;
	}

	function validateRequiredPath(value: string): string | null {
		if (!value || !value.trim()) return 'This path is required';
		return null;
	}

	// Client mirror of the server's NormalizeSelectableFields / chapter
	// validation: the checkboxes cannot produce an unknown field, but a
	// capabilities document that arrived after load (or a stale draft) must
	// not reach the server. An unknown field is a server-side contract
	// failure, so say so plainly instead of letting the save 400.
	function validateWriteSelection(): string | null {
		if (!settings) return null;
		const fields = Array.isArray(settings.metadata_fields) ? settings.metadata_fields : [];
		const supported = new Set(engineFields);
		for (const f of fields) {
			if (f === 'cover') continue;
			if (!supported.has(f)) return `Unsupported metadata field “${f}” — the engine does not support per-field writes for it.`;
		}
		if (settings.metadata_chapters && !['write', 'preserve'].includes(settings.metadata_chapters)) {
			return `Unsupported chapter policy “${settings.metadata_chapters}”.`;
		}
		if (settings.metadata_extra_atoms != null && !['', 'preserve', 'clear'].includes(settings.metadata_extra_atoms)) {
			return `Unsupported extra-atoms policy “${settings.metadata_extra_atoms}”.`;
		}
		if (settings.cover_resolution && !['original', 'detail', 'large', 'medium', 'small'].includes(settings.cover_resolution)) {
			return `Unsupported cover resolution “${settings.cover_resolution}”.`;
		}
		return null;
	}

	// Per-field embedded-metadata write selection (#518). The engine's
	// capabilities document is the source of the supported field vocabulary
	// — Bragi owns no parallel registry. `metadataFields` is the draft
	// selection in `settings`; the derived lists below drive the checkbox
	// grid (display order is fixed; only fields the engine supports are
	// offered) and the cover chapter radio.
	const FIELD_LABELS: Record<string, string> = {
		title: 'Title',
		subtitle: 'Subtitle',
		authors: 'Authors',
		narrators: 'Narrators',
		series: 'Series',
		description: 'Description',
		genres: 'Genre',
		year: 'Year',
		publisher: 'Publisher',
		cover: 'Cover art'
	};
	const FIELD_ORDER = [
		'title', 'subtitle', 'authors', 'narrators', 'series',
		'description', 'genres', 'year', 'publisher', 'cover'
	];
	const engineFields = $derived(getEngineCapabilities()?.field_policies?.scalar_fields ?? []);
	const selectionFields = $derived(FIELD_ORDER.filter((f) => f === 'cover' || engineFields.includes(f)));
	// null (never saved) is the DEFAULT: every supported field is written.
	// It must render every checkbox checked; a present array (possibly
	// empty = write nothing) renders exactly its members. Cover is stored
	// in the same list (setFieldChecked round-trips it through it), so the
	// saved list — not a cover-filtered one — drives the checkbox states.
	const selectionDefault = $derived(settings?.metadata_fields == null);
	const selectedFields = $derived(Array.isArray(settings?.metadata_fields) ? settings!.metadata_fields : []);
	// Deployment pins (PROCESSING_METADATA_FIELDS /
	// PROCESSING_METADATA_CHAPTERS) outrank this form: the server ignores
	// saves of the pinned value, so render those controls read-only.
	const fieldsPinned = $derived(!!settings?.metadata_fields_pinned);
	const chaptersPinned = $derived(!!settings?.metadata_chapters_pinned);
	const upstreamOnlyOn = $derived(settings?.metadata_upstream_only !== false);
	const upstreamPinned = $derived(!!settings?.metadata_upstream_only_pinned);
	const extraPinned = $derived(!!settings?.metadata_extra_atoms_pinned);
	const fileModePinned = $derived(!!settings?.file_mode_pinned);
	const chapterPolicy = $derived(settings?.metadata_chapters || 'write');
	const coverResolutionPinned = $derived(!!settings?.cover_resolution_pinned);
	function fieldChecked(field: string): boolean {
		return selectionDefault || selectedFields.includes(field);
	}
	function setFieldChecked(field: string, checked: boolean) {
		if (!settings) return;
		// A null (default) selection renders every supported field
		// checked, so the FIRST edit must materialize the full
		// supported list before toggling: building from `?? []` would
		// persist a one-field selection and silently flip every other
		// field from write to preserve.
		const current = settings.metadata_fields ?? selectionFields;
		if (field === 'cover') {
			const cur = current.filter((f) => f !== 'cover');
			settings.metadata_fields = checked ? [...cur, 'cover'] : cur;
		} else {
			const cur = current.filter((f) => f !== field);
			settings.metadata_fields = checked ? [...cur, field] : cur;
		}
	}

	let fieldErrors = $state<Record<string, string | null>>({});

	// Derived aria-describedby IDs (Svelte 5 does not allow {#if} inside attributes)
	const inputDirDescId = $derived(fieldErrors.input_dir ? 'input_dir_desc_err' : 'input_dir_desc');
	const outputDirDescId = $derived(fieldErrors.output_dir ? 'output_dir_desc_err' : 'output_dir_desc');
	const numCpusDescId = $derived(fieldErrors.num_cpus ? 'num_cpus_desc_err' : 'num_cpus_desc');

	function runValidation(): boolean {
		if (!settings) return false;
		fieldErrors = {};
		let valid = true;

		const inputDirErr = validateRequiredPath(settings.input_dir);
		if (inputDirErr) { fieldErrors.input_dir = inputDirErr; valid = false; }

		const outputDirErr = validateRequiredPath(settings.output_dir);
		if (outputDirErr) { fieldErrors.output_dir = outputDirErr; valid = false; }

		const cpusErr = validateNonNegativeInt(settings.num_cpus);
		if (cpusErr) { fieldErrors.num_cpus = cpusErr; valid = false; }

			// A binary swap in this save changes the engine's token vocabulary:
		// the client's live registry is the CURRENT engine's, so a token
		// supported only by the NEW engine would be rejected in the browser
		// and never reach the server's candidate-engine check. Skip the
		// token-vocabulary errors only when the binary is changing; keep
		// every structural error (forbidden chars, reserved names, empty
		// format) and let the server validate the candidate's vocabulary.
		const swappingBinary = settings.m4b_merge_binary !== serverConfirmedBinary;
		const schemeErrors = validateScheme(parseParts(settings.output_scheme)).errors;
		const schemeErr = swappingBinary
			? schemeErrors.find((e) => !e.includes('unsupported token'))
			: schemeErrors[0];
		if (schemeErr) { fieldErrors.output_scheme = schemeErr; valid = false; }

		// An UNAVAILABLE capabilities document (the fetch failed, or the
		// engine is not verified) is not the same as a known-unsupported
		// field: with engineFields empty, validateWriteSelection would
		// block EVERY settings save — even a directory-only change — and
		// the resulting error is hidden (fieldErrors.metadata_selection
		// renders only when capabilities are available). Distinguish the
		// two and leave validation of the untouched values to the server.
		const selErr = engineFields.length === 0 ? null : validateWriteSelection();
		if (selErr) { fieldErrors.metadata_selection = selErr; valid = false; }

		return valid;
	}

	async function save(e: Event) {
		e.preventDefault();
		if (!settings) return;

		// A new attempt replaces the previous result. Clear the success
		// timer too: otherwise the first save's countdown ends the new
		// confirmation early.
		if (savedTimer !== undefined) {
			clearTimeout(savedTimer);
			savedTimer = undefined;
		}
		saved = false;
		saveError = null;
		validationBlocked = false;

		if (!runValidation()) {
			validationBlocked = true;
			return;
		}

		const wroteKey = !settings.audiobookdb_api_key_env_managed && settings.audiobookdb_api_key !== undefined;
		// Finding #13: capture the SUBMITTED key draft before the PUT so the
		// post-save clear can tell whether the operator pasted a NEW key while
		// this save was pending. The request body was already serialized at
		// PUT time; if the operator pasted a key into the (still-enabled) input
		// during the round trip, that unsent key must NOT be discarded by the
		// clear — only an unchanged submitted draft is cleared.
		const submittedApiKey = settings.audiobookdb_api_key;
		// A key-changing save may fail after the server stores it (a lost
		// response or a rollback failure), so clear the quota and permission
		// results before the PUT: they belong to a key the server may no
		// longer use. The lookup snapshot goes too — its daily balance and
		// "Key valid" label describe the old key, and a successful PUT
		// supplies the current snapshot. A 400 is a confirmed pre-write
		// rejection, but the response does not say which key the server
		// holds, so the verdict stays cleared until a check runs; the manual
		// re-check recovers the live status.
		if (wroteKey) {
			resetQuotaCheck();
			settings.audiobookdb_api_key_status = null;
		}
		saving = true;
		try {
			// The echoed effective value (G4) lives in settings.output_indexing_enabled
			// for display. Submit it ONLY when the operator toggled the checkbox:
			// an unrelated save (e.g. a region-only change) under the pin would
			// otherwise send output_indexing_enabled: true as an explicit change
			// the backend persists (finding 4848470624).
			const body: Settings = outputIndexToggled
				? settings
				: { ...settings, output_indexing_enabled: undefined };
			const updated = await put<Settings>('/settings', body);
			if (updated) {
				if (updated.audiobookdb_api_key_set !== settings.audiobookdb_api_key_set ||
					updated.audiobookdb_api_key_env_managed !== settings.audiobookdb_api_key_env_managed ||
					updated.audiobookdb_base_url !== settings.audiobookdb_base_url ||
					updated.audiobookdb_api_key_id_changed) {
					resetQuotaCheck();
				}
				settings.audiobookdb_base_url = updated.audiobookdb_base_url;
				settings.bragibooks_version = updated.bragibooks_version;
				settings.m4b_merge_version = updated.m4b_merge_version;
				settings.file_mode = updated.file_mode ?? settings.file_mode;
				settings.file_mode_pinned = updated.file_mode_pinned ?? settings.file_mode_pinned;
				// A page left open across a restart with
				// PROCESSING_COVER_RESOLUTION set would otherwise keep
				// showing the value it submitted in an enabled selector:
				// copy both cover fields from the server's saved truth,
				// like the file-mode pair above.
				settings.cover_resolution = updated.cover_resolution ?? settings.cover_resolution;
				settings.cover_resolution_pinned = updated.cover_resolution_pinned ?? settings.cover_resolution_pinned;
				settings.audiobookdb_api_key_set = updated.audiobookdb_api_key_set;
				settings.audiobookdb_api_key_env_managed = updated.audiobookdb_api_key_env_managed;
				settings.audiobookdb_api_key_status = updated.audiobookdb_api_key_status ?? null;
				// Compare the raw identity token BEFORE assigning the new
				// one: the one-shot _changed flag may have been consumed by
				// another tab's PUT (this tab's unrelated save reports it
				// false), but the identity move is still visible in the raw
				// token. A moved credential clears the quota verdict so the
				// old key's quota is never shown beside the new key's
				// lookup status.
				if (settings.audiobookdb_api_key_id !== undefined &&
					updated.audiobookdb_api_key_id !== undefined &&
					updated.audiobookdb_api_key_id !== settings.audiobookdb_api_key_id) {
					resetQuotaCheck();
				}
				settings.audiobookdb_api_key_id = updated.audiobookdb_api_key_id;
				// Clear the submitted draft: the next unrelated save must not
				// resend the password (which invalidates the quota panel as
				// if it were a key change) and must never overwrite a key
				// another tab replaced in the meantime with this tab's old
				// password. The server's key is the saved truth now.
				// Finding #13: clear ONLY when the current draft still matches
				// the submitted one. If the operator pasted a NEW key while this
				// save was pending (the input stays enabled during saving), that
				// unsent key must survive — it belongs to the operator's next
				// save, not this one.
				if (settings.audiobookdb_api_key === submittedApiKey) {
					settings.audiobookdb_api_key = undefined;
				}
				// An engine-binary swap in this save re-derives the
				// invalid-profile list server-side; copy it so the repair
				// list tracks the live engine (the PUT response carries it
				// now, matching GET's shape).
				if (Array.isArray(updated.invalid_output_profiles)) {
					settings.invalid_output_profiles = updated.invalid_output_profiles;
				}
			}
			// The server's response is the saved truth, not the draft.
			indexingSaved = (updated ?? settings).indexing_enabled === true;
			outputIndexSaved = (updated ?? settings).output_indexing_enabled === true;
			// G4: reconcile the checkbox with the confirmed effective value.
			// A DIRECTORIES_OUTPUT_INDEXING_ENABLED=true pin makes the server
			// return output_indexing_enabled: true even when the draft
			// submitted false; without this the checkbox still reads the false
			// draft and the status controls disappear. The echoed true is a
			// DISPLAY value only: save() strips it from the PUT body unless
			// the operator toggled the checkbox (see outputIndexToggled), so
			// an unrelated save cannot submit the pin's effective true as an
			// explicit change the backend would persist.
			settings.output_indexing_enabled = outputIndexSaved;
			outputIndexToggled = false;
			if (outputIndexSaved) {
				// Under the request-generation guard (C25): this read can
				// resolve after a newer Refresh started, and the guard
				// rejects the stale response instead of clobbering the
				// queued/running state the newer request owns.
				void requestOutputIndexStatus();
			}
			const binary = (updated ?? settings).m4b_merge_binary;
			// A swap is detectable only against the last SERVER-CONFIRMED
			// binary: the draft was already mutated by the input before
			// this save ran, so a draft-to-draft comparison is always
			// false. A new engine's token vocabulary is what the builder
			// validates against, so the registry re-fetches on a real
			// swap.
			if (binary !== serverConfirmedBinary) {
				// Fire and forget: a failed refresh keeps the last good
				// registry (server-validated save stands).
				void refreshEngineCapabilities();
			}
			serverConfirmedBinary = binary;
			saved = true;
			savedTimer = setTimeout(() => {
				saved = false;
				savedTimer = undefined;
			}, 3000);
		} catch (e) {
			saveError = toCleanedError(e);
			// A 400 is a confirmed pre-write rejection, but the response does
			// not say which key the server holds. Re-read the server's
			// credential indicators so the panel recovers the live snapshot
			// (the manual re-check cannot on legacy endpoints without quota
			// support). The draft settings stay; only the credential fields
			// are updated, and a failed read leaves them cleared.
			if (wroteKey && e instanceof ApiError && e.status === 400) {
				// Best-effort read with a deadline: a stalled refresh must not
				// keep "Saving…" up and both actions disabled after the write
				// already failed. A timeout or failure leaves the verdict cleared.
				const deadline = new AbortController();
				const timer = setTimeout(() => deadline.abort(), 5000);
				try {
					const fresh = await get<Settings>('/settings', { signal: deadline.signal });
					settings.audiobookdb_api_key_set = fresh.audiobookdb_api_key_set;
					settings.audiobookdb_api_key_env_managed = fresh.audiobookdb_api_key_env_managed;
					settings.audiobookdb_api_key_status = fresh.audiobookdb_api_key_status ?? null;
					settings.audiobookdb_base_url = fresh.audiobookdb_base_url;
					if (fresh.audiobookdb_api_key_id_changed) {
						resetQuotaCheck();
					}
				} catch {
					// The read failed or timed out: the verdict stays cleared.
				} finally {
					clearTimeout(timer);
				}
			}
		} finally {
			saving = false;
		}
	}

	// External API (remote key auth). The key is server-generated and
	// shown once in the modal; this page never stores it.
	type ApiAction = 'enable' | 'disable' | 'reissue';
	type ApiEndpointResponse = { enabled: boolean; api_key: string };

	let apiBusy = $state<ApiAction | null>(null);
	let apiError = $state<CleanedAdbError | null>(null);
	let lastApiAction = $state<ApiAction | null>(null);
	let pendingApiAction = $state<'reissue' | 'disable' | null>(null);
	let apiKeyModalKey = $state<string | null>(null);
	let apiKeyModalOpen = $state(false);
	let keyCopied = $state(false);
	let closeWarning = $state(false);
	let copyState = $state<'idle' | 'copied' | 'failed'>('idle');
	let copyTimer: ReturnType<typeof setTimeout> | undefined;
	let keyCodeEl = $state<HTMLElement | undefined>();
	let wasApiKeyModalOpen = false;
	// Same-origin API base; filled after mount because the origin is only
	// known in the browser.
	let apiBase = $state('/api');

	$effect(() => {
		apiBase = `${location.origin}/api`;
	});

	function applyApiEndpointState(enabled: boolean) {
		if (!settings) return;
		settings.api_endpoint_enabled = enabled;
	}

	async function runApiAction(action: ApiAction) {
		if (!settings) return;
		apiBusy = action;
		apiError = null;
		lastApiAction = action;
		try {
			if (action === 'disable') {
				const res = await post<{ enabled: boolean }>('/settings/api-endpoint/disable', {});
				applyApiEndpointState(res.enabled);
				requestAnimationFrame(() => {
					(document.getElementById('api-enable') ?? document.getElementById('settings-external-api'))?.focus();
				});
			} else {
				const path =
					action === 'enable'
						? '/settings/api-endpoint/enable'
						: '/settings/api-endpoint/regenerate';
				const res = await post<ApiEndpointResponse>(path, {});
				applyApiEndpointState(res.enabled);
				showApiKey(res.api_key);
			}
			pendingApiAction = null;
		} catch (e) {
			apiError = toCleanedError(e);
		} finally {
			apiBusy = null;
		}
	}

	function enableExternalAPI() {
		void runApiAction('enable');
	}

	function regenerateExternalAPI() {
		void runApiAction('reissue');
	}

	function disableExternalAPI() {
		void runApiAction('disable');
	}

	function retryApiAction() {
		if (lastApiAction) void runApiAction(lastApiAction);
	}

	function cancelPendingApiAction() {
		const previous = pendingApiAction;
		pendingApiAction = null;
		requestAnimationFrame(() => {
			document
				.getElementById(previous === 'disable' ? 'api-disable' : 'api-reissue')
				?.focus();
		});
	}

	// The clicked action button unmounts when the inline confirmation
	// replaces it; move focus to the confirmation's primary action so
	// keyboard users are not dropped back to the document.
	$effect(() => {
		if (!pendingApiAction) return;
		const id = pendingApiAction === 'reissue' ? 'api-confirm-reissue' : 'api-confirm-disable';
		requestAnimationFrame(() => document.getElementById(id)?.focus());
	});

	function showApiKey(key: string) {
		apiKeyModalKey = key;
		keyCopied = false;
		closeWarning = false;
		copyState = 'idle';
		apiKeyModalOpen = true;
	}

	function selectKey() {
		const el = keyCodeEl;
		if (!el) return;
		const range = document.createRange();
		range.selectNodeContents(el);
		const selection = window.getSelection();
		selection?.removeAllRanges();
		selection?.addRange(range);
		el.focus({ preventScroll: true });
	}

	async function copyApiKey() {
		const key = apiKeyModalKey;
		if (!key) return;
		clearTimeout(copyTimer);
		try {
			if (navigator.clipboard?.writeText) {
				await navigator.clipboard.writeText(key);
			} else {
				// Plain-HTTP LAN origins have no Clipboard API. Fall back to
				// a temporary textarea so the key is still captured.
				// showModal() makes everything OUTSIDE the dialog inert, so
				// the textarea must be created inside the open <dialog>
				// (Modal.svelte renders the dialog element) or it cannot be
				// focused and the execCommand selection silently fails;
				// fall back to document.body only when no dialog is open.
				const host =
					(document.querySelector('dialog[open]') as HTMLElement | null) ??
					document.body;
				const ta = document.createElement('textarea');
				ta.value = key;
				ta.setAttribute('readonly', '');
				ta.style.position = 'absolute';
				ta.style.opacity = '0';
				host.appendChild(ta);
				try {
					ta.select();
					ta.setSelectionRange(0, key.length);
					const ok = document.execCommand('copy');
					if (!ok) throw new Error('copy was rejected');
				} finally {
					ta.remove();
				}
			}
			keyCopied = true;
			copyState = 'copied';
		} catch {
			copyState = 'failed';
			selectKey();
		}
		copyTimer = setTimeout(() => {
			copyState = 'idle';
		}, 4000);
	}

	// Closing is the only way to lose the key, so it is gated until the
	// key has been copied (or the operator explicitly overrides).
	function confirmKeyClose(): boolean {
		if (keyCopied) return true;
		closeWarning = true;
		return false;
	}

	function closeKeyModal() {
		if (!keyCopied) {
			closeWarning = true;
			return;
		}
		apiKeyModalOpen = false;
	}

	function forceCloseKeyModal() {
		keyCopied = false;
		closeWarning = false;
		apiKeyModalOpen = false;
	}

	// Reveal-once: clear the on-screen key whenever the modal is not shown,
	// and return focus to the control that issued it.
	$effect(() => {
		if (apiKeyModalOpen) {
			wasApiKeyModalOpen = true;
			return;
		}
		apiKeyModalKey = null;
		copyState = 'idle';
		if (!wasApiKeyModalOpen) return;
		wasApiKeyModalOpen = false;
		requestAnimationFrame(() => {
			(document.getElementById('api-reissue') ??
				document.getElementById('api-enable') ??
				document.getElementById('settings-external-api'))?.focus();
		});
	});

	// Native dialog focuses its first focusable element (Close). Put focus
	// on the safe action instead once the dialog is on screen.
	$effect(() => {
		if (!apiKeyModalOpen) return;
		requestAnimationFrame(() => document.getElementById('api-key-copy')?.focus());
	});

	const apiEnabled = $derived(settings?.api_endpoint_enabled === true);
	const apiEnvManaged = $derived(settings?.api_endpoint_env_managed === true);

	// ---------- Saved output profiles ----------
	// Managed independently from the settings form: loading or saving a
	// profile never touches the global /settings record.
	type ProfileDraft = { id: number | null; name: string; output_dir: string; output_scheme: string };

	let profileLoading = $state(true);
	let profileError = $state<string | null>(null);
	let profiles = $state<OutputProfile[]>([]);

	let profileModalOpen = $state(false);
	let profileDraft = $state<ProfileDraft>({ id: null, name: '', output_dir: '', output_scheme: '' });
	let profileFieldErrors = $state<Record<string, string | null>>({});
	let profileServerError = $state<string | null>(null);
	let profileSaving = $state(false);
	let profileDeleteMsg = $state<string | null>(null);
	// Inline two-step delete confirmation (same grammar as the
	// external-API disable action), not a native dialog.
	let profilePendingDelete = $state<OutputProfile | null>(null);
	let profileDeleting = $state(false);
	// Directory picker for the profile form: starts at the profile's own
	// directory, or the global output directory when the field is blank.
	let profilePickerOpen = $state(false);

	function onProfilePick(path: string) {
		profileDraft.output_dir = path;
		profilePickerOpen = false;
	}

	async function loadProfiles() {
		profileLoading = true;
		profileError = null;
		try {
			const res = await get<{ profiles: OutputProfile[] }>('/output-profiles');
			profiles = res.profiles;
			// A profile edit/delete can change which stored schemes the
			// live engine accepts, so the repair list re-fetches on the
			// same reload path (it is server-derived, not client-tracked).
			await refreshInvalidProfiles();
		} catch (e) {
			profileError = e instanceof ApiError ? e.message : 'Could not load output profiles.';
		} finally {
			profileLoading = false;
		}
	}

	// Re-fetch the invalid-profile list from GET /settings so the repair
	// list tracks the server's current verdict after a profile mutation
	// (the initial load and the PUT save handler set it directly; this is
	// the post-edit/delete path). A failed refresh keeps the last good
	// list (the profile list itself already surfaced the error).
	async function refreshInvalidProfiles() {
		try {
			const res = await get<Settings>('/settings');
			if (settings && Array.isArray(res.invalid_output_profiles)) {
				settings.invalid_output_profiles = res.invalid_output_profiles;
			}
		} catch {
			// keep the last good list
		}
	}

	$effect(() => {
		loadProfiles();
	});

	function openCreateProfile() {
		profileDraft = { id: null, name: '', output_dir: '', output_scheme: '' };
		profileFieldErrors = {};
		profileServerError = null;
		profileModalOpen = true;
		profileNameFocus();
	}

	function openEditProfile(profile: OutputProfile) {
		profileDraft = {
			id: profile.id,
			name: profile.name,
			output_dir: profile.output_dir,
			output_scheme: profile.output_scheme
		};
		profileFieldErrors = {};
		profileServerError = null;
		profileModalOpen = true;
		profileNameFocus();
	}

	// Native <dialog> focuses its first focusable element (the Close
	// button); land on the name field instead so the form, not the
	// dismissal, is the first keyboard stop.
	function profileNameFocus() {
		requestAnimationFrame(() => document.getElementById('profile-name')?.focus());
	}

	function validateProfile(): boolean {
		profileFieldErrors = {};
		let valid = true;

		if (!profileDraft.name.trim()) {
			profileFieldErrors.name = 'Name is required';
			valid = false;
		}

		const dir = profileDraft.output_dir.trim();
		const scheme = profileDraft.output_scheme.trim();

		if (!dir && !scheme) {
			profileFieldErrors.both = 'Set an output directory, an output path format, or both.';
			valid = false;
		}

		if (dir && !dir.startsWith('/')) {
			profileFieldErrors.output_dir = 'Must be an absolute path (start with /).';
			valid = false;
		}

		if (scheme) {
			if (scheme.startsWith('/')) {
				profileFieldErrors.output_scheme = 'Must be relative to the output directory (no leading /).';
				valid = false;
			} else if (scheme.split('/').some((seg) => trimSegment(seg) === '..')) {
				profileFieldErrors.output_scheme = 'Must not contain a “..” path segment.';
				valid = false;
			} else {
				// Token vocabulary is the engine's capability document (no
				// local registry): validateScheme's placeholder rule already
				// checks the engine's set.
				const schemeErr = validateScheme(parseParts(scheme)).errors[0];
				if (schemeErr) {
					profileFieldErrors.output_scheme = schemeErr;
					valid = false;
				}
			}
		}

		return valid;
	}

	async function saveProfile(e: Event) {
		e.preventDefault();
		if (!validateProfile()) return;

		profileSaving = true;
		profileServerError = null;
		const body = {
			name: profileDraft.name.trim(),
			output_dir: profileDraft.output_dir.trim(),
			output_scheme: profileDraft.output_scheme.trim()
		};
		try {
			if (profileDraft.id === null) {
				await post<OutputProfile>('/output-profiles', body);
			} else {
				await put<OutputProfile>(`/output-profiles/${profileDraft.id}`, body);
			}
			profileModalOpen = false;
			await loadProfiles();
		} catch (e) {
			profileServerError =
				e instanceof ApiError ? e.message : e instanceof Error ? e.message : 'Failed to save profile.';
		} finally {
			profileSaving = false;
		}
	}

	function startDeleteProfile(profile: OutputProfile) {
		if (profileDeleting) return;
		profilePendingDelete = profile;
		profileDeleteMsg = null;
		// The confirmation's job is to make the operator read the
		// consequence; the focused default is Cancel so an unthinking
		// Enter cannot fire the destructive action.
		requestAnimationFrame(() => document.getElementById('profile-delete-cancel')?.focus());
	}

	function cancelProfileDelete() {
		profilePendingDelete = null;
	}

	async function confirmDeleteProfile() {
		const profile = profilePendingDelete;
		if (!profile || profileDeleting) return;
		profileDeleting = true;
		try {
			await del(`/output-profiles/${profile.id}`);
			profilePendingDelete = null;
		} catch (e) {
			profileDeleteMsg =
				e instanceof ApiError && e.status === 404
					? 'Profile no longer exists.'
					: e instanceof Error
						? e.message
						: 'Failed to delete profile.';
		} finally {
			profileDeleting = false;
		}
		await loadProfiles();
	}
</script>

<PageHeader
	title="Settings"
	description="Configure directories, processing, and API options."
/>

{#if dl.error && !settings}
	<div class="mb-6">
		<Alert variant="error" onretry={load}>
			<span class="font-medium">Unable to load settings</span>
			<span class="block text-xs opacity-80 mt-1">{dl.error.message}</span>
			<ErrorDetail raw={dl.error.raw} />
		</Alert>
	</div>
{/if}

{#if dl.showSkeleton}
	<div class="mx-auto max-w-3xl space-y-4" aria-label="Loading settings">
		{#each Array(6) as _}
			<Skeleton height="1rem" width="7rem" />
			<Skeleton height="2.75rem" />
		{/each}
	</div>
{:else if settings}
	<form class="settings-form mx-auto max-w-3xl space-y-6" onsubmit={save} novalidate>
		<!-- Paths & directories -->
		<section class="settings-section" aria-labelledby="settings-paths">
			<h2 class="settings-section__title" id="settings-paths">Paths &amp; directories</h2>
			<div class="settings-grid">
				<div class="settings-field">
					<label for="input_dir" class="settings-label">Input directory <span class="text-[var(--state-red)]">*</span></label>
					<div class="settings-input-row">
						<input
							id="input_dir"
							type="text"
							bind:value={settings.input_dir}
							aria-invalid={!!fieldErrors.input_dir}
							aria-describedby={inputDirDescId}
						/>
						<Button variant="secondary" class="shrink-0" onclick={() => openPicker('input_dir')}>
							<FolderOpen class="h-4 w-4" aria-hidden="true" />
							Browse
						</Button>
					</div>
					<p id="input_dir_desc" class="settings-help">Where Bragi Books looks for source audiobook files and folders.</p>
					{#if fieldErrors.input_dir}
						<p id="input_dir_desc_err" class="settings-field-error" role="alert">{fieldErrors.input_dir}</p>
					{/if}
				</div>

				<div class="settings-field">
					<label for="output_dir" class="settings-label">Output directory <span class="text-[var(--state-red)]">*</span></label>
					<div class="settings-input-row">
						<input
							id="output_dir"
							type="text"
							bind:value={settings.output_dir}
							aria-invalid={!!fieldErrors.output_dir}
							aria-describedby={outputDirDescId}
						/>
						<Button variant="secondary" class="shrink-0" onclick={() => openPicker('output_dir')}>
							<FolderOpen class="h-4 w-4" aria-hidden="true" />
							Browse
						</Button>
					</div>
					<p id="output_dir_desc" class="settings-help">Where Bragi Books will place finished audiobook files.</p>
					{#if fieldErrors.output_dir}
						<p id="output_dir_desc_err" class="settings-field-error" role="alert">{fieldErrors.output_dir}</p>
					{/if}
				</div>

				<div class="settings-field">
					<label for="completed_dir" class="settings-label">Completed directory</label>
					<div class="settings-input-row">
						<input id="completed_dir" type="text" bind:value={settings.completed_dir} />
						<Button variant="secondary" class="shrink-0" onclick={() => openPicker('completed_dir')}>
							<FolderOpen class="h-4 w-4" aria-hidden="true" />
							Browse
						</Button>
					</div>
					<p class="settings-help">Leave blank to keep original input files in place.</p>
				</div>

				<div class="settings-field" role="group" aria-labelledby="output_scheme_label">
					<!-- svelte-ignore a11y_label_has_associated_control: labels the composite builder group via aria-labelledby -->
					<label id="output_scheme_label" class="settings-label">Output path format <span class="text-[var(--state-red)]">*</span></label>
					<PathFormatBuilder bind:value={settings.output_scheme} outputDir={settings.output_dir} />
					<p class="settings-help">Tap a part to select it, then use Move left, Move right, or Remove. With a keyboard, Arrows move between parts, Delete removes, and Alt+Arrows reorders.</p>
					{#if fieldErrors.output_scheme}
						<p class="settings-field-error" role="alert">{fieldErrors.output_scheme}</p>
					{/if}
				</div>
			</div>
		</section>

		<!-- Source index -->
		<section class="settings-section" aria-labelledby="settings-index">
			<h2 class="settings-section__title" id="settings-index">Source index</h2>
			<div class="settings-grid">
				<!-- Single-field section: span every track so the row (label
				     + status + Refresh) gets the full width. `col-span-full`
				     (grid-column: 1 / -1) is required over a fixed span:
				     the mobile grid has one explicit track, and `span 2`
				     would create an implicit second track. -->
				<div class="settings-field col-span-full">
					<label class="settings-checkbox-row" for="indexing_enabled">
						<input
							id="indexing_enabled"
							type="checkbox"
							checked={settings.indexing_enabled === true}
							aria-describedby="indexing_enabled_desc"
							onchange={(e) => settings && (settings.indexing_enabled = e.currentTarget.checked)}
						/>
						<span>Enable indexing</span>
					</label>
					<p id="indexing_enabled_desc" class="settings-help">
						Builds a source index of your input folder so Import loads faster and matching
						starts sooner. Saved with the rest of the form.
					</p>
					{#if settings.indexing_enabled === true}
						{#if indexingSaved === false}
							<p class="settings-help">
								Enable takes effect after you save settings.
							</p>
						{:else}
							<div class="settings-index-status">
								<span class="text-xs text-[var(--text-muted)]" role="status" aria-live="polite">{indexStatusLabel()}</span>
								<Button
									variant="secondary"
									class="shrink-0"
									disabled={indexRefreshing}
									loading={indexRefreshing}
									onclick={refreshIndex}
								>
									Refresh now
								</Button>
							</div>
							{#if indexRefreshError}
								<p class="settings-field-error" role="alert">{indexRefreshError}</p>
							{/if}
						{/if}
					{/if}
				</div>
			</div>
		</section>

		<!-- Output media index -->
		<section class="settings-section" aria-labelledby="settings-output-index">
			<h2 class="settings-section__title" id="settings-output-index">Output media index</h2>
			<div class="settings-grid">
				<div class="settings-field col-span-2">
					<label class="settings-checkbox-row" for="output_indexing_enabled">
						<input
							id="output_indexing_enabled"
							type="checkbox"
							checked={settings.output_indexing_enabled === true}
							aria-describedby="output_indexing_enabled_desc"
							onchange={(event) => {
								if (!settings) return;
								settings.output_indexing_enabled = event.currentTarget.checked;
								outputIndexToggled = true;
							}}
						/>
						<span>Index finished audio</span>
					</label>
					<p id="output_indexing_enabled_desc" class="settings-help">
						Scans the output directory and saved profile folders so Queue can find possible existing
						audiobooks before processing. It reads supported audio files only and never replaces or removes them.
					</p>
					{#if settings.output_indexing_enabled === true}
						{#if outputIndexSaved === false}
							<p class="settings-help">Enable takes effect after you save settings.</p>
						{:else}
							<div class="settings-index-status">
								<span class="text-xs text-[var(--text-muted)]" role="status" aria-live="polite">{outputIndexStatusLabel()}</span>
								<Button
									variant="secondary"
									class="shrink-0"
									disabled={outputIndexRefreshing}
									loading={outputIndexRefreshing}
									onclick={refreshOutputIndex}
								>
									Refresh now
								</Button>
							</div>
							{#if outputIndexRefreshError}
								<p class="settings-field-error" role="alert">{outputIndexRefreshError}</p>
							{/if}
						{/if}
					{/if}
				</div>
			</div>
		</section>

			<!-- Saved output profiles -->
			<section class="settings-section" aria-labelledby="settings-output-profiles">
				<div class="settings-section__header">
					<h2 class="settings-section__title settings-section__title--inline" id="settings-output-profiles">
						Saved output profiles
					</h2>
					<Button variant="secondary" class="shrink-0" onclick={openCreateProfile}>
						<Plus class="h-4 w-4" aria-hidden="true" />
						Add profile
					</Button>
				</div>
				<div class="settings-grid">
					<div class="settings-field">
						<p class="settings-help">
							Reusable named presets for the output directory and path format that batch processing can
							select at queue time.
						</p>
						{#if profileDeleteMsg}
							<div class="mb-3">
								<Alert variant="error" role="status">{profileDeleteMsg}</Alert>
							</div>
						{/if}
						{#if profileError}
							<div class="mb-3">
								<Alert variant="error" onretry={loadProfiles}>
									<span class="font-medium">Could not load output profiles.</span>
									<span class="block text-xs opacity-80 mt-1">{profileError}</span>
								</Alert>
							</div>
						{:else if profileLoading}
							<div class="profile-list" aria-label="Loading output profiles">
								{#each Array(3) as _}
									<Skeleton height="1rem" />
								{/each}
							</div>
						{:else if profiles.length === 0}
							<p class="profile-empty">No saved profiles yet.</p>
						{:else}
							<ul class="profile-list" aria-label="Saved output profiles">
								{#each profiles as profile (profile.id)}
									<li class="profile-row">
										<div class="profile-row__info">
											<span class="profile-row__name">{profile.name}</span>
											<span class="profile-row__values">
												<code>{profile.output_dir || 'Uses the global output directory'}</code>
												<code>{profile.output_scheme || 'Uses the global path format'}</code>
											</span>
										</div>
										{#if profilePendingDelete?.id === profile.id}
											<div class="settings-confirm" role="alert">
												<p class="settings-confirm__text">
													Delete the output profile &ldquo;{profile.name}&rdquo;? Queued jobs that used it
													keep their stored output settings.
												</p>
												<div class="settings-confirm__actions">
													<Button
														id="profile-delete-confirm"
														variant="danger"
														loading={profileDeleting}
														disabled={profileDeleting}
														onclick={confirmDeleteProfile}
													>
														Yes, delete
													</Button>
													<Button
														id="profile-delete-cancel"
														variant="ghost"
														disabled={profileDeleting}
														onclick={cancelProfileDelete}
													>
														Cancel
													</Button>
												</div>
											</div>
										{:else}
											<div class="profile-row__actions">
												<Button
													variant="ghost"
													class="min-h-9 min-w-9 !px-2"
													aria-label={`Edit profile ${profile.name}`}
													onclick={() => openEditProfile(profile)}
												>
													<Pencil class="h-4 w-4" aria-hidden="true" />
												</Button>
												<Button
													variant="ghost"
													class="min-h-9 min-w-9 !px-2"
													aria-label={`Delete profile ${profile.name}`}
													onclick={() => startDeleteProfile(profile)}
												>
													<Trash2 class="h-4 w-4" aria-hidden="true" />
												</Button>
											</div>
										{/if}
									</li>
								{/each}
							</ul>
						{/if}
						{#if (settings.invalid_output_profiles?.length ?? 0) > 0}
							<p class="settings-help mt-4">
								These saved profiles use a path format the current m4b-merge engine rejects. Edit each
								profile to a format the engine accepts, or delete it.
							</p>
							<ul class="profile-list profile-list--invalid" aria-label="Profiles the current engine rejects">
								{#each settings.invalid_output_profiles as invalid (invalid.id)}
									<li class="profile-row">
										<div class="profile-row__info">
											<span class="profile-row__name">{invalid.name}</span>
											<span class="profile-row__values">
												<code>{invalid.format}</code>
												<span class="profile-row__error">{invalid.error}</span>
											</span>
										</div>
									</li>
								{/each}
							</ul>
						{/if}
					</div>
				</div>
			</section>

			<!-- Processing -->
			<section class="settings-section" aria-labelledby="settings-processing">
			<h2 class="settings-section__title" id="settings-processing">Processing</h2>
			<div class="settings-grid">
				<div class="settings-field">
					<label for="m4b_merge_binary" class="settings-label">m4b-merge binary</label>
					<input id="m4b_merge_binary" type="text" bind:value={settings.m4b_merge_binary} />
				</div>

				<div class="settings-field">
					<label for="num_cpus" class="settings-label">CPUs to use</label>
					<input
						id="num_cpus"
						type="number"
						min="0"
						step="1"
						bind:value={settings.num_cpus}
						aria-invalid={!!fieldErrors.num_cpus}
						aria-describedby={numCpusDescId}
					/>
					<p id="num_cpus_desc" class="settings-help">Number of parallel processing threads. Use 0 to use all available cores.</p>
					{#if fieldErrors.num_cpus}
						<p id="num_cpus_desc_err" class="settings-field-error" role="alert">{fieldErrors.num_cpus}</p>
					{/if}
				</div>

				<div class="settings-field col-span-full">
					<label for="file_mode" class="settings-label">Output file mode</label>
					<select id="file_mode" bind:value={settings.file_mode} disabled={fileModePinned}>
						<option value="copy">Copy — fresh file, source kept (default)</option>
						<option value="move">Move — source consumed, no duplicate data</option>
						<option value="hardlink">Hard link — output and source share one inode</option>
						<option value="symlink">Soft link — output points at the source</option>
					</select>
					<p class="settings-help">
						Applies to single-file (`.m4a`/`.m4b`) runs only; multi-file merges
						and transcoded inputs always copy. Move, hard link, and soft link
						keep the source's own bytes — fetched metadata (cover art, chapters,
						corrected tags) is <em>not</em> applied to the output. If the source
						file no longer exists (for example, a completed directory moved it),
						the run falls back to copy.
					</p>
					{#if fileModePinned}
						<p class="settings-help">
							The output file mode is set by the deployment (PROCESSING_FILE_MODE) and cannot be changed here.
						</p>
					{/if}
				</div>
			</div>
		</section>

		<!-- Metadata writes -->
		<section class="settings-section" aria-labelledby="settings-metadata-writes">
			<h2 class="settings-section__title" id="settings-metadata-writes">Metadata writes</h2>
			<div class="settings-grid">
				<div class="settings-field col-span-full">
					<p class="settings-help">
						Choose which embedded metadata fields processing is allowed to write
						into the finished m4b. Checked fields are updated from the matched
						and edited metadata; unchecked fields keep whatever is already
						embedded in the source audio. Output naming always uses the selected
						metadata, selected fields or not.
					</p>
					<label class="settings-checkbox-row" for="metadata_upstream_only">
						<input id="metadata_upstream_only" type="checkbox" checked={upstreamOnlyOn} disabled={upstreamPinned} onchange={(e) => settings && (settings.metadata_upstream_only = e.currentTarget.checked)} />
						<span>Use upstream metadata only</span>
					</label>
					<p class="settings-help">Write the matched AudiobookDB metadata into the finished file and remove any embedded tag the upstream record does not carry. Turn it off to keep whatever is already embedded.</p>
					{#if upstreamPinned}
						<p class="settings-help">This setting is set by the deployment (PROCESSING_METADATA_UPSTREAM_ONLY) and cannot be changed here.</p>
					{/if}
					<label class="settings-checkbox-row" for="metadata_extra_atoms">
						<input id="metadata_extra_atoms" type="checkbox" checked={settings.metadata_extra_atoms === 'clear'} disabled={extraPinned} onchange={(e) => settings && (settings.metadata_extra_atoms = e.currentTarget.checked ? 'clear' : 'preserve')} />
						<span>Also clear extra tags</span>
					</label>
					<p class="settings-help">Remove the tags the engine does not own — encoder, lyrics, label, copyright, and the rest — so the file carries only the matched metadata.</p>
					{#if extraPinned}
						<p class="settings-help">This setting is set by the deployment (PROCESSING_METADATA_EXTRA_ATOMS) and cannot be changed here.</p>
					{/if}
					{#if engineFields.length === 0}
						<p class="settings-field-error" role="alert">
							The engine does not report per-field write support (m4b-merge ≥ 2.2.0
							required), so this selection is unavailable.
						</p>
					{:else}
						<div class="metadata-field-grid">
							{#each selectionFields as field (field)}
								<label class="settings-checkbox-row" for="meta_field_{field}">
									<input
										id="meta_field_{field}"
										type="checkbox"
										checked={fieldChecked(field)}
										disabled={fieldsPinned || upstreamOnlyOn}
										onchange={(e) => setFieldChecked(field, e.currentTarget.checked)}
									/>
									<span>{FIELD_LABELS[field] ?? field}</span>
								</label>
							{/each}
						</div>
						{#if upstreamOnlyOn}
							<p class="settings-help">Upstream metadata only is on, so the field selection below is not applied.</p>
						{/if}
						<fieldset class="metadata-chapter-policy">
							<legend class="settings-label">Chapters</legend>
							{#if fieldsPinned}
								<p class="settings-help">
									The field selection is set by the deployment
									(PROCESSING_METADATA_FIELDS) and cannot be changed here.
								</p>
							{/if}
							<label class="settings-checkbox-row" for="chapters_policy_write">
								<input
									id="chapters_policy_write"
									type="radio"
									name="chapters_policy"
									checked={chapterPolicy === 'write'}
									value="write"
									disabled={chaptersPinned}
									onchange={() => settings && (settings.metadata_chapters = 'write')}
								/>
								<span>Write chapters</span>
							</label>
							<label class="settings-checkbox-row" for="chapters_policy_preserve">
								<input
									id="chapters_policy_preserve"
									type="radio"
									name="chapters_policy"
									checked={chapterPolicy === 'preserve'}
									value="preserve"
									disabled={chaptersPinned}
									onchange={() => settings && (settings.metadata_chapters = 'preserve')}
								/>
								<span>Preserve existing chapters</span>
							</label>
							{#if chaptersPinned}
								<p class="settings-help">
									The chapter policy is set by the deployment
									(PROCESSING_METADATA_CHAPTERS) and cannot be changed here.
								</p>
							{/if}
							{#if upstreamOnlyOn && !chaptersPinned}
								<p class="settings-help">
									Upstream metadata only is on, so jobs write the matched
									edition's chapters (or remove them when the record carries
									none) regardless of this choice. The saved policy still
									applies to books that opt out of the setting and to jobs
									queued after you turn it off.
								</p>
							{/if}
							<p class="settings-help">
								Chapters take a separate engine path from tags: writing
								embeds the matched edition’s explicit chapter list (and
								generates a chapter sidecar file); preserving leaves the
								source’s chapters untouched and generates no sidecar.
								Preserving a book from multiple source files is not
								supported — the engine reports an explicit error.
							</p>
						</fieldset>
						<div class="settings-field col-span-full">
							<label for="cover_resolution" class="settings-label">Cover art</label>
							<select id="cover_resolution" bind:value={settings.cover_resolution} disabled={coverResolutionPinned}>
								<option value="original">Original — full resolution (default)</option>
								<option value="detail">Detail — 1200px</option>
								<option value="large">Large — 768px</option>
								<option value="medium">Medium — 384px</option>
								<option value="small">Small — 192px</option>
							</select>
							<p class="settings-help">
								The resolution of the cover embedded into the finished file,
								fetched from AudiobookDB when the book is matched. Original
								embeds the full-resolution artwork; the others use the
								catalog's matching derivative. The choice applies when a book
								is matched. Re-match an already-matched book to apply a new
								choice. Saving metadata does not re-fetch the cover, and
								already-queued jobs keep the cover they were captured with.
							</p>
							{#if coverResolutionPinned}
								<p class="settings-help">
									This setting is set by the deployment
									(PROCESSING_COVER_RESOLUTION) and cannot be changed here.
								</p>
							{/if}
						</div>
						{#if !selectionDefault && selectedFields.length === 0}
							<p class="settings-help">
								Nothing is selected: processing will not touch embedded tags,
								cover art, or chapters — it only produces the merged audio and
								its output file name.
							</p>
						{/if}
						{#if fieldErrors.metadata_selection}
							<p class="settings-field-error" role="alert">{fieldErrors.metadata_selection}</p>
						{/if}
					{/if}
				</div>
			</div>
		</section>

		<!-- AudiobookDB -->
		<section class="settings-section" aria-labelledby="settings-audiobookdb">
			<h2 class="settings-section__title" id="settings-audiobookdb">AudiobookDB</h2>
			<div class="settings-field">
				<div class="credential-heading">
					<label for="audiobookdb_api_key" class="settings-label">API key</label>
					{#if settings.audiobookdb_api_key_env_managed || settings.audiobookdb_api_key_set}
						<span class="badge status-done" id="audiobookdb-key-presence">
							{settings.audiobookdb_api_key_env_managed ? 'Environment key' : 'Key saved'}
						</span>
					{/if}
				</div>
				<input
					id="audiobookdb_api_key"
					type="password"
					bind:value={settings.audiobookdb_api_key}
					placeholder={settings.audiobookdb_api_key_env_managed ? undefined : settings.audiobookdb_api_key_set ? 'Enter a replacement key' : 'Optional'}
					disabled={settings.audiobookdb_api_key_env_managed === true}
					aria-describedby={settings.audiobookdb_api_key_env_managed ? 'audiobookdb-key-presence audiobookdb-key-help' : settings.audiobookdb_api_key_set ? 'audiobookdb-key-presence' : 'audiobookdb-key-help'}
				/>
				{#if settings.audiobookdb_api_key_env_managed}
					<p class="settings-help" id="audiobookdb-key-help">
						<code>AUDIOBOOKDB_API_KEY</code> or its legacy fallback, <code>API_KEY_API_KEY</code>, overrides any saved key.
					</p>
				{:else if !settings.audiobookdb_api_key_set}
					<p class="settings-help" id="audiobookdb-key-help">No key saved. Requests use anonymous rate limits.</p>
				{/if}
				{#if settings.audiobookdb_api_key_set}
					{@const status = settings.audiobookdb_api_key_status}
					<div class="credential-panel" role="status" aria-live="polite" data-testid="audiobookdb-key-health">
						{#if quotaRequest}
							<p class="credential-panel__state">
								<Spinner size="0.875rem" />
								<span>Checking the active key…</span>
							</p>
						{:else if quotaResult?.state === 'available'}
							{@const scopes = quotaResult.granted_scopes}
							<div class="credential-panel__lead">
								<span class="credential-outcome" data-outcome="accepted"><Check size={16} aria-hidden="true" /> Key valid</span>
								{#if quotaCheckedAt}<span class="credential-panel__stamp">Checked <time datetime={quotaCheckedAt.toISOString()}>{new Date(quotaCheckedAt.toISOString()).toLocaleString()}</time></span>{/if}
							</div>
							<p class="credential-panel__quota">
								<strong>{quotaResult.remaining.toLocaleString()}</strong> of {quotaResult.limit.toLocaleString()} cost units left
								· resets at <time datetime={quotaResult.reset_at}>{new Date(quotaResult.reset_at).toLocaleString(undefined, { timeZoneName: 'short' })}</time>
							</p>
							{#if scopes}
								<p class="credential-panel__scopes"><strong>Permissions:</strong> {scopes.length ? scopes.map((scope) => scopeLabels.get(scope) ?? scope).join(', ') : 'None'}</p>
								{#if scopes.some((scope) => scope !== catalogRead && scope !== catalogSearch)}
									<p class="credential-panel__note credential-warning">
										<strong>Extra permissions.</strong> Bragibooks only needs catalog read and search.
										<a href={audiobookDBAPIAccess} target="_blank" rel="noopener noreferrer">Create a more limited key in AudiobookDB</a>.
									</p>
								{/if}
								{#if !scopes.includes(catalogRead) || !scopes.includes(catalogSearch)}
									<p class="credential-panel__note credential-warning"><strong>Missing catalog permissions.</strong> Use the Catalog read and search preset.</p>
								{/if}
							{:else}
								<p class="credential-panel__note">AudiobookDB did not report this key's permissions.</p>
								{#if status?.outcome === 'missing_scope'}
									<p class="credential-panel__note credential-warning"><strong>Missing catalog permissions.</strong> Use the Catalog read and search preset.</p>
								{/if}
							{/if}
							{#if status && status.outcome !== 'accepted'}
								{@const prior = credentialOutcomes[status.outcome]}
								<p class="credential-panel__note">
									<strong>Last catalog lookup:</strong> {prior.label}
									<time datetime={status.timestamp}>{new Date(status.timestamp).toLocaleString()}</time>
									{#if prior.hint}— {prior.hint}{/if}
								</p>
							{/if}
						{:else if quotaResult?.state === 'rejected' || quotaResult?.state === 'no_key'}
							{@const current = quotaResult.state === 'rejected' ? 'Quota check rejected' : 'No active key'}
							<div class="credential-panel__lead">
								<span class="credential-outcome" data-outcome={quotaResult.state === 'rejected' ? 'rejected' : 'unknown'}>{current}</span>
							</div>
							<p class="credential-panel__note">{quotaMessages[quotaResult.state]}</p>
							{#if status}
								{@const prior = credentialOutcomes[status.outcome]}
								<p class="credential-panel__note">
									<strong>Last catalog lookup:</strong> {prior.historyLabel ?? prior.label}
									<time datetime={status.timestamp}>{new Date(status.timestamp).toLocaleString()}</time>
									{#if status.daily_units_remaining != null}
										· <strong>{status.daily_units_remaining.toLocaleString()}</strong> cost units left
									{/if}
								</p>
							{/if}
						{:else if status}
							{@const outcome = credentialOutcomes[status.outcome]}
							<div class="credential-panel__lead">
								<span class="credential-outcome" data-outcome={status.outcome}>
									{#if status.outcome === 'accepted'}<Check size={16} aria-hidden="true" />{/if}
									{outcome.label}
								</span>
								<span class="credential-panel__stamp">Last lookup <time datetime={status.timestamp}>{new Date(status.timestamp).toLocaleString()}</time></span>
							</div>
							{#if outcome.hint}
								<p class="credential-panel__note">{outcome.hint}</p>
							{/if}
							{#if status.daily_units_remaining != null}
								<p class="credential-panel__quota">
									<strong>{status.daily_units_remaining.toLocaleString()}</strong> cost units left at last lookup
									{#if !customAudiobookDBURL}· resets at midnight UTC{/if}
								</p>
							{/if}
							{#if quotaResult}
								<p class="credential-panel__note">{quotaMessages[quotaResult.state]}</p>
							{/if}
						{:else}
							<span class="credential-outcome" data-outcome="unknown">Not checked yet</span>
							{#if quotaResult}
								<p class="credential-panel__note">{quotaMessages[quotaResult.state]}</p>
							{/if}
						{/if}
					</div>
					<div class="credential-quota">
						<Button variant="secondary" loading={quotaRequest !== null} disabled={saving} onclick={checkAudiobookDBQuota}>
							{#if quotaRequest}Checking…{:else}Re-check key and quota{/if}
						</Button>
					</div>
				{/if}
				<details class="apikey-help">
					<summary class="apikey-help__summary">How to get an API key</summary>
					<ol class="apikey-help__steps">
						<li>
							Create a free account at
							<a href="https://audiobookdb.org/users/signup" target="_blank" rel="noopener noreferrer">audiobookdb.org</a>
							(Sign In → Register).
						</li>
						<li>Verify your email, then open <a href={audiobookDBAPIAccess} target="_blank" rel="noopener noreferrer">API Access</a> in AudiobookDB.</li>
						<li>Create a key for Bragibooks. If you see an access preset, choose <strong>Catalog read and search</strong> and leave other permissions off. If asked for a key role ceiling, choose <strong>User</strong>.</li>
						<li>Copy the key when AudiobookDB shows it. Paste it into the field above and save, or set <code>AUDIOBOOKDB_API_KEY</code> and restart.</li>
					</ol>
					<p class="apikey-help__note">
						AudiobookDB has separate short-term request limits and a daily cost-unit budget.
						Searches use more units than detail lookups.
						See <a href="https://audiobookdb.org/docs#rate-limit-headers" target="_blank" rel="noopener noreferrer">AudiobookDB's rate limit guide</a>.
					</p>
				</details>
			</div>
			{#if customAudiobookDBURL}
				<div class="settings-field">
					<dl class="version-pair">
						<dt class="settings-label">Custom API base URL</dt>
						<dd class="settings-value font-mono">{customAudiobookDBURL}</dd>
					</dl>
					<p class="settings-help">
						Set outside Settings through <code>API_KEY_BASE_URL</code> or <code>api_key.base_url</code>.
					</p>
				</div>
			{/if}
		</section>

		<!-- External API -->
		<section class="settings-section" aria-labelledby="settings-external-api">
			<h2 class="settings-section__title" id="settings-external-api" tabindex="-1">External API</h2>
			<div class="settings-field">
				<p class="settings-help settings-help--status" role="status">
					{#if apiEnvManaged}
						<strong>{apiEnabled ? 'On' : 'Off'}</strong> — fixed by the
						<code>SERVER_API_ENDPOINT_ENABLED</code> environment variable. Unset it to manage
						this setting here.
					{:else if apiEnabled}
						<strong>On</strong> — other machines can use the API with the key. The web interface
						keeps working on your local network.
					{:else}
						<strong>Off</strong> — remote access is disabled; the web interface still works on
						your local network.
					{/if}
				</p>
				{#if apiError}
					<div class="mb-3">
						<Alert variant="error" onretry={retryApiAction}>
							<span class="font-medium">Could not update the external API.</span>
							<span class="block text-xs opacity-80 mt-1">{apiError.message}</span>
						</Alert>
					</div>
				{/if}
				{#if pendingApiAction === 'reissue'}
					<div class="settings-confirm" role="alert">
						<p class="settings-confirm__text">
							Reissue the key? The current key stops working immediately; every external tool
							using it will need the new one.
						</p>
						<div class="settings-confirm__actions">
							<Button
								id="api-confirm-reissue"
								variant="danger"
								loading={apiBusy === 'reissue'}
								disabled={apiBusy !== null}
								onclick={regenerateExternalAPI}
							>
								Yes, reissue key
							</Button>
							<Button
								variant="ghost"
								disabled={apiBusy !== null}
								onclick={cancelPendingApiAction}
							>
								Cancel
							</Button>
						</div>
					</div>
				{:else if pendingApiAction === 'disable'}
					<div class="settings-confirm" role="alert">
						<p class="settings-confirm__text">
							Disable remote access and delete the stored key? External tools lose access
							until you enable the API and issue a new key.
						</p>
						<div class="settings-confirm__actions">
							<Button
								id="api-confirm-disable"
								variant="danger"
								loading={apiBusy === 'disable'}
								disabled={apiBusy !== null}
								onclick={disableExternalAPI}
							>
								Yes, disable
							</Button>
							<Button
								variant="ghost"
								disabled={apiBusy !== null}
								onclick={cancelPendingApiAction}
							>
								Cancel
							</Button>
						</div>
					</div>
				{:else}
					<div class="settings-input-row">
						{#if apiEnabled}
							<Button
								id="api-reissue"
								variant="secondary"
								loading={apiBusy === 'reissue'}
								disabled={apiBusy !== null}
								onclick={() => (pendingApiAction = 'reissue')}
							>
								Reissue key
							</Button>
							{#if !apiEnvManaged}
								<Button
									id="api-disable"
									variant="ghost"
									disabled={apiBusy !== null}
									onclick={() => (pendingApiAction = 'disable')}
								>
									Disable
								</Button>
							{/if}
						{:else if !apiEnvManaged}
							<Button
								id="api-enable"
								variant="secondary"
								loading={apiBusy === 'enable'}
								disabled={apiBusy !== null}
								onclick={enableExternalAPI}
							>
								<Plus class="h-4 w-4" aria-hidden="true" />
								Enable external API
							</Button>
						{/if}
					</div>
				{/if}
				<p class="settings-help">
					For scripts, automation, or tools on other machines: authenticate with
					<code>Authorization: Bearer &lt;key&gt;</code> against <code>{apiBase}</code>.
					The web interface never needs the key.
				</p>
				{#if !apiEnvManaged}
					<p class="settings-help">
						Changes here apply immediately; Save settings does not affect them.
					</p>
				{/if}
		</div>
		</section>
		<!-- Version -->
		<section class="settings-section" aria-labelledby="settings-version">
			<h2 class="settings-section__title" id="settings-version">Version</h2>
			<div class="settings-grid">
				<div class="settings-field">
					<dl class="version-pair">
						<dt class="settings-label">Bragi Books</dt>
						<dd class="settings-value font-mono">{settings.bragibooks_version || 'unknown'}</dd>
					</dl>
					<p class="settings-help">The version of the running Bragi Books build.</p>
				</div>
				<div class="settings-field">
					<dl class="version-pair">
						<dt class="settings-label">m4b-merge</dt>
						<dd class="settings-value font-mono">{settings.m4b_merge_version || 'unknown'}</dd>
					</dl>
					<p class="settings-help">
						{#if settings.m4b_merge_version === 'unknown'}
							The configured binary did not report a version — check the m4b-merge binary path in
							Processing.
						{:else}
							The version of the m4b-merge binary set in Processing; updates after you save.
						{/if}
					</p>
				</div>
			</div>
		</section>

		<!-- Save — the status region sits after the button and stays mounted in
		     every state, so the button never moves or changes width and the
		     result is visible where the user acted. On narrow screens the bar
		     stacks and the region moves above the button (see the media query)
		     so the verdict is in view when the button is. The failure detail
		     sits BELOW the bar, so it never pushes the button down. -->
		<div class="settings-save">
			<Button variant="primary" type="submit" disabled={saving} aria-busy={saving}>
				<Save class="h-4 w-4" aria-hidden="true" />
				Save settings
			</Button>
			<span class="settings-save__status" aria-live="polite">
				{#if saving}
					<Spinner size="1rem" />
					Saving…
				{:else if saved}
					<span class="settings-save__result settings-save__result--ok">Settings saved.</span>
				{:else if saveError}
					<span class="settings-save__result settings-save__result--bad">Settings not saved.</span>
					<a class="settings-save__error-link" href="#settings-save-error">View error details</a>
				{:else if validationBlocked}
					<span class="settings-save__result settings-save__result--bad">
						Settings not saved. Fix the highlighted fields above.
					</span>
				{/if}
			</span>
		</div>

		{#if saveError}
			<div id="settings-save-error" class="settings-save__error" tabindex="-1">
				<Alert variant="error">
					{saveError.message}
					<ErrorDetail raw={saveError.raw} />
				</Alert>
			</div>
		{/if}
	</form>

	<DirPicker
		bind:open={pickerOpen}
		startPath={settings[pickerField]}
		title={pickerTitles[pickerField]}
		onselect={onPick}
	/>

	<DirPicker
		bind:open={profilePickerOpen}
		startPath={profileDraft.output_dir || settings?.output_dir || ''}
		title="Choose profile output directory"
		onselect={onProfilePick}
	/>

	{#snippet apiKeyFooter()}
		<div class="flex justify-end">
			<Button variant="secondary" onclick={closeKeyModal}>Done</Button>
		</div>
	{/snippet}

	{#snippet profileModalFooter()}
		<div class="settings-confirm__actions">
			<Button variant="secondary" onclick={() => (profileModalOpen = false)}>Cancel</Button>
			<Button variant="primary" loading={profileSaving} type="submit" form="profile-form">
				{profileDraft.id === null ? 'Create profile' : 'Save changes'}
			</Button>
		</div>
	{/snippet}

	<Modal
		bind:open={apiKeyModalOpen}
		title="External API key"
		beforeClose={confirmKeyClose}
		footer={apiKeyFooter}
	>
		{#if apiKeyModalKey}
			<p class="text-sm text-[var(--text-secondary)] mb-3">
				Copy this key for your external tools. It is shown only once and cannot be
				retrieved later.
			</p>
			<div class="flex items-center gap-2">
				<code
					class="api-key-code"
					bind:this={keyCodeEl}
					tabindex="-1"
					oncopy={() => {
						keyCopied = true;
						copyState = 'copied';
					}}>{apiKeyModalKey}</code
				>
				<Button id="api-key-copy" variant="primary" class="shrink-0" onclick={copyApiKey}>
					{#if copyState === 'copied'}
						<Check class="h-4 w-4" aria-hidden="true" />
						Copied
					{:else}
						<Copy class="h-4 w-4" aria-hidden="true" />
						Copy key
					{/if}
				</Button>
			</div>
			<p class="api-key-feedback" role="status" aria-live="polite">
				{#if copyState === 'copied'}
					Key copied to the clipboard.
				{:else if copyState === 'failed'}
					Copy failed. The key is selected — press Control+C or Command+C.
				{/if}
			</p>
			{#if closeWarning}
				<div class="settings-confirm" role="alert">
					<p class="settings-confirm__text">
						This key has not been copied. Closing discards it; you would have to reissue a new
						key.
					</p>
					<div class="settings-confirm__actions">
						<Button variant="danger" onclick={forceCloseKeyModal}>Close anyway</Button>
						<Button variant="ghost" onclick={() => (closeWarning = false)}>Keep key</Button>
					</div>
				</div>
			{/if}
		{/if}
	</Modal>

	<Modal
		bind:open={profileModalOpen}
		title={profileDraft.id === null ? 'New output profile' : `Edit profile — ${profileDraft.name}`}
		footer={profileModalFooter}
	>
		<form id="profile-form" class="settings-form" onsubmit={saveProfile} novalidate>
			{#if profileServerError}
				<div class="mb-4">
					<Alert variant="error">{profileServerError}</Alert>
				</div>
			{/if}
			<div class="settings-field">
				<label for="profile-name" class="settings-label"
					>Name <span class="text-[var(--state-red)]">*</span></label
				>
				<input
					id="profile-name"
					type="text"
					bind:value={profileDraft.name}
					aria-invalid={!!profileFieldErrors.name}
					aria-describedby={profileFieldErrors.name ? 'profile-name_desc_err' : undefined}
				/>
				{#if profileFieldErrors.name}
					<p id="profile-name_desc_err" class="settings-field-error" role="alert">{profileFieldErrors.name}</p>
				{/if}
			</div>

			{#if profileFieldErrors.both}
				<div class="mb-4">
					<Alert variant="error">{profileFieldErrors.both}</Alert>
				</div>
			{/if}

			<div class="settings-field">
				<label for="profile-output-dir" class="settings-label">Output directory override (optional)</label>
				<div class="settings-input-row">
					<input
						id="profile-output-dir"
						type="text"
						bind:value={profileDraft.output_dir}
						aria-invalid={!!profileFieldErrors.output_dir}
						aria-describedby={
							(profileFieldErrors.output_dir
								? 'profile-output-dir_desc_err profile-output-dir_desc'
								: 'profile-output-dir_desc')
						}
					/>
					<Button variant="secondary" class="shrink-0" onclick={() => (profilePickerOpen = true)}>
						<FolderOpen class="h-4 w-4" aria-hidden="true" />
						Browse
					</Button>
				</div>
				<p id="profile-output-dir_desc" class="settings-help">
					Leave blank to use the global output directory.
				</p>
				{#if profileFieldErrors.output_dir}
					<p id="profile-output-dir_desc_err" class="settings-field-error" role="alert"
						>{profileFieldErrors.output_dir}</p
					>
				{/if}
			</div>

			<div class="settings-field" role="group" aria-labelledby="profile-output-scheme_label">
				<!-- svelte-ignore a11y_label_has_associated_control: labels the composite builder group via aria-labelledby -->
				<label
					id="profile-output-scheme_label"
					class="settings-label"
					>Output path format override (optional)</label
				>
				<PathFormatBuilder
					bind:value={profileDraft.output_scheme}
					outputDir={profileDraft.output_dir || settings?.output_dir || ''}
					allowEmpty
				/>
				<p class="settings-help">
					Relative format, e.g. {`{author}/{title}`}. Leave empty to use the global path format.
				</p>
				{#if profileFieldErrors.output_scheme}
					<p class="settings-field-error" role="alert">{profileFieldErrors.output_scheme}</p>
				{/if}
			</div>
		</form>
	</Modal>
{/if}

<svelte:head>
	<title>Settings — Bragi Books</title>
</svelte:head>

<style>
	/* API key help — steps to create an account and key */
	.apikey-help {
		margin-top: 0.5rem;
		padding: 0.625rem 0.75rem;
		background: var(--bg);
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
	}

	.apikey-help__summary {
		cursor: pointer;
		font-size: 0.8125rem;
		font-weight: 600;
		color: var(--text-secondary);
	}

	.apikey-help__summary:hover {
		color: var(--text);
	}

	.apikey-help__steps {
		margin: 0.625rem 0 0;
		padding-left: 1.25rem;
		display: grid;
		gap: 0.375rem;
		font-size: 0.8125rem;
		color: var(--text-secondary);
	}

	.apikey-help__steps a {
		color: var(--workspace-action);
		text-decoration: underline;
		text-underline-offset: 2px;
	}

	.apikey-help__steps a:hover {
		color: var(--text);
	}

	.apikey-help__note {
		margin: 0.625rem 0 0;
		font-size: 0.75rem;
		line-height: 1.5;
		color: var(--text-muted);
	}

	/* Section header with an action button on the right (replaces the
	   default full-bleed title strip: one shared background row) */
	.settings-section__header {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 0.75rem;
		flex-wrap: wrap;
		padding: 0.75rem 1.25rem;
		background: var(--surface);
		border-bottom: 1px solid var(--border-subtle);
	}

	.settings-section__header .settings-section__title {
		flex: 1 1 auto;
		margin: 0;
		padding: 0;
		background: none;
		border-bottom: none;
	}

	/* Saved output profiles */
	.profile-list {
		display: grid;
		gap: 0.625rem;
		margin: 0;
		padding: 0;
		list-style: none;
	}

	.profile-empty {
		margin: 0.5rem 0 0;
		font-size: 0.8125rem;
		color: var(--text-muted);
	}

	.profile-row {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 0.75rem;
		padding: 0.625rem 0.75rem;
		background: var(--bg);
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
	}

	.profile-row__info {
		min-width: 0;
		display: grid;
		gap: 0.125rem;
	}

	.profile-row__name {
		font-size: 0.875rem;
		font-weight: 600;
		color: var(--text);
		overflow-wrap: anywhere;
	}

	.profile-row__values {
		display: grid;
		gap: 0.125rem;
		font-size: 0.75rem;
		color: var(--text-secondary);
	}

	.profile-row__values code {
		overflow-wrap: anywhere;
	}

	.profile-row__error {
		color: var(--text-muted);
	}

	.profile-row__actions {
		display: flex;
		flex-shrink: 0;
		gap: 0.25rem;
	}

	/* Section — one labeled white panel per group */
	.settings-section {
		border: 1px solid var(--border);
		border-radius: var(--radius-md);
		overflow: hidden;
		background: var(--bg-panel);
	}

	.settings-section__title {
		margin: 0;
		padding: 0.75rem 1.25rem;
		font-size: 0.875rem;
		font-weight: 600;
		color: var(--text);
		background: var(--surface);
		border-bottom: 1px solid var(--border-subtle);
	}

	/* Field — hairline dividers drawn as a 1px grid gap */
	.settings-grid {
		display: grid;
		grid-template-columns: 1fr;
		gap: 1px;
		background: var(--border-subtle);
	}

	@media (min-width: 640px) {
		.settings-grid {
			grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
		}
	}

	.settings-field {
		padding: 1rem 1.25rem;
		background: var(--bg-panel);
		min-width: 0;
	}

	.settings-label {
		display: block;
		margin-bottom: 0.375rem;
		font-size: 0.8rem;
		font-weight: 600;
		color: var(--text-secondary);
	}

	.credential-heading {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 0.25rem 0.625rem;
		margin-bottom: 0.375rem;
	}

	.credential-heading .settings-label {
		margin-bottom: 0;
	}

	.credential-quota {
		margin-top: 0.75rem;
	}

	/* Key health — one framed surface that reads as the answer, not a list of
	   loose lines. It carries the whole verdict: state, quota, permissions, and
	   the re-check action sits beside it below. */
	.credential-panel {
		margin-top: 0.75rem;
		padding: 0.75rem 1rem;
		background: var(--bg-panel);
		border: 1px solid var(--border);
		border-radius: var(--radius-sm);
		display: grid;
		gap: 0.375rem;
	}

	.credential-panel__state {
		display: flex;
		align-items: center;
		gap: 0.5rem;
		margin: 0;
		font-size: 0.8125rem;
		color: var(--text-secondary);
	}

	.credential-panel__lead {
		display: flex;
		flex-wrap: wrap;
		align-items: baseline;
		gap: 0.25rem 0.75rem;
	}

	.credential-panel__stamp {
		font-size: 0.75rem;
		color: var(--text-muted);
	}

	.credential-panel__quota {
		margin: 0;
		font-size: 0.875rem;
		color: var(--text);
		line-height: 1.45;
	}

	.credential-panel__quota strong {
		font-variant-numeric: tabular-nums;
		font-weight: 700;
	}

	.credential-panel__scopes {
		margin: 0;
		font-size: 0.8125rem;
		color: var(--text-secondary);
		overflow-wrap: anywhere;
	}

	.credential-panel__note {
		margin: 0;
		font-size: 0.8125rem;
		color: var(--text-secondary);
		line-height: 1.45;
		text-wrap: pretty;
	}

	.credential-outcome {
		display: inline-flex;
		align-items: center;
		gap: 0.375rem;
		font-size: 0.9375rem;
		font-weight: 600;
		color: var(--state-red);
	}

	.credential-outcome[data-outcome='accepted'] {
		color: var(--state-green);
	}

	.credential-outcome[data-outcome='rate_limited'] {
		color: var(--state-amber);
	}

	.credential-outcome[data-outcome='unknown'] {
		color: var(--text-secondary);
	}

	.credential-warning strong {
		color: var(--state-amber);
	}

	.credential-warning a {
		color: var(--action);
		text-decoration: underline;
	}

	/* Checkbox row: the toggle reads as a setting, not a form field. */
	.settings-checkbox-row {
		display: flex;
		align-items: center;
		gap: 0.5rem;
		margin-bottom: 0.375rem;
		font-size: 0.875rem;
		font-weight: 500;
		color: var(--text);
		cursor: pointer;
	}

	/* Metadata write selection: two columns of checkbox rows on wider
	   surfaces, one column below 640px; the grid is gap-only so rows
	   keep the panel's flat hairline-free look. */
	.metadata-field-grid {
		display: grid;
		grid-template-columns: 1fr;
		gap: 0 1.25rem;
		margin-top: 0.375rem;
	}
	@media (min-width: 640px) {
		.metadata-field-grid {
			grid-template-columns: 1fr 1fr;
		}
	}

	.metadata-chapter-policy {
		margin-top: 0.75rem;
		padding: 0.75rem 1rem;
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
	}
	.metadata-chapter-policy legend {
		padding: 0 0.25rem;
	}

	.settings-index-status {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 0.75rem;
		margin-top: 0.5rem;
	}

	.settings-input-row {
		display: flex;
		flex-wrap: wrap;
		align-items: flex-start;
		gap: 0.5rem;
	}

	.settings-input-row input {
		flex: 1 1 auto;
		min-width: 0;
	}

	.settings-field-error {
		margin-top: 0.35rem;
		font-size: 0.75rem;
		color: var(--state-red);
		font-weight: 500;
	}

	.settings-help {
		margin-top: 0.35rem;
		max-width: 60ch;
		font-size: 0.75rem;
		color: var(--text-muted);
		line-height: 1.45;
		text-wrap: pretty;
	}

	.settings-help code {
		overflow-wrap: anywhere;
	}

	.settings-help--status {
		margin-top: 0;
		font-size: 0.875rem;
		color: var(--text-secondary);
	}

	.api-key-code {
		display: block;
		flex: 1 1 auto;
		min-width: 0;
		overflow-wrap: anywhere;
		padding: 0.625rem 0.75rem;
		background: var(--bg);
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
		font-size: 0.8125rem;
		cursor: text;
		user-select: all;
	}

	.api-key-feedback {
		min-height: 1.25rem;
		margin-top: 0.5rem;
		font-size: 0.75rem;
		line-height: 1.45;
		color: var(--text-secondary);
	}

	/* Destructive confirmation — same two-step grammar as Match removal */
	.settings-confirm {
		margin-top: 0.75rem;
		padding: 0.75rem;
		background: var(--state-red-bg);
		border: 1px solid var(--state-red-border);
		border-radius: var(--radius-sm);
	}

	.settings-confirm__text {
		font-size: 0.8125rem;
		line-height: 1.5;
		color: var(--text);
		text-wrap: pretty;
	}

	.settings-confirm__actions {
		display: flex;
		flex-wrap: wrap;
		gap: 0.5rem;
		margin-top: 0.625rem;
	}

	.settings-value {
		margin: 0;
		font-size: 0.875rem;
		line-height: 1.5;
		color: var(--text);
		overflow-wrap: anywhere;
	}

	/* Term/definition pair — the dl resets are needed because <dd>
	   ships with a left margin by default */
	.version-pair {
		margin: 0;
	}

	.version-pair dd {
		margin: 0;
	}

	#input_dir_desc {
		text-wrap: balance;
	}

	/* Save bar — end of the form, reachable without scrolling. The layout must
	   not depend on the saving state: the action sits first and the live status
	   region is always mounted beside it, so the button never relocates. */
	.settings-save {
		position: sticky;
		bottom: 0;
		z-index: 5;
		display: flex;
		align-items: center;
		justify-content: flex-start;
		gap: 0.75rem;
		flex-wrap: wrap;
		padding: 0.75rem 1.25rem;
		background: var(--bg-panel);
		border-top: 1px solid var(--border);
	}

	/* Always rendered (empty when idle) so the live region exists before the
	   text arrives and the bar keeps the same children in every state. */
	.settings-save__status {
		display: inline-flex;
		align-items: center;
		gap: 0.4rem;
		font-size: 0.8rem;
		color: var(--text-secondary);
		font-weight: 500;
	}

	/* The result reads in the bar itself: green for a save the server
	   confirmed, red for a failed or validation-blocked attempt. */
	.settings-save__result--ok {
		color: var(--state-green);
	}

	.settings-save__result--bad {
		color: var(--state-red);
	}

	.settings-save__error-link {
		color: var(--text);
		text-decoration: underline;
		text-underline-offset: 0.15em;
	}

	/* Failure detail below the bar: the bar's own layout stays fixed, so a
	   long server message never moves the Save button. */
	.settings-save__error {
		margin-top: 1rem;
	}

	/* Narrow screens */
	@media (max-width: 639px) {
		.settings-save {
			flex-direction: column;
			align-items: stretch;
		}

		/* The stacked bar puts the action at the bottom edge of the form,
		   where the viewport can cut off anything after it. Move the verdict
		   above the button: the area above a reachable button is in view.
		   Reserve the wrapped two-line height while idle so a long
		   validation message cannot move the button when it appears. */
		.settings-save__status {
			order: -1;
			min-height: 2.5rem;
		}

		.settings-save :global(.btn) {
			width: 100%;
		}
	}
</style>
