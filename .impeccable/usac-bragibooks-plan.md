# Bragibooks USAC consumer plan

Status: reviewed with modifications; ready for implementation.

## Outcome

Add native USAC input recognition and Settings controls for output codec and optional target bitrate. The settings are `auto` (default), `match`, and `usac`. The output container remains M4B/MP4. Raw `.usac` and `.xhe` files are rejected with a clear unsupported-input error.

The pinned `m4b-merge` v2.5.0 engine uses job schema 2 and resolver 4. The USAC-capable engine must keep schema 2 and resolver 4 and advertise the new codec capabilities. If the engine identity changes, update the accepted identity and require re-preview and requeue of snapshots captured under the old identity.

## Agreed behavior

- `auto` retains the legacy copy/transcode decision and legacy bitrate resolver when no target is set. Jobs without the new fields retain that behavior.
- `match` preserves AAC or USAC when every input is compatible with a stream copy and no explicit target requires re-encoding. For transcoding, it uses the matched codec. Mixed-codec sets and non-MP4 inputs use AAC for the whole set.
- `usac` converts inputs to USAC. A compatible single input can be copied without re-encoding only when no explicit target requires re-encoding.
- `match` and `usac` preserve the resolved input audio bitrate when no target is set.
- An explicit target overrides the preserved or legacy resolved bitrate for transcoding in every mode. In `match` and `usac`, it forces re-encoding when a stream copy cannot meet the target. In `auto`, a copy candidate remains a copy and the target applies only on the existing transcode path.
- USAC uses `libfdk_xhe_aac` with explicit CBR. Ordinary AAC uses FFmpeg’s native `aac` encoder.
- 128 kbit/s is spoken-word guidance, not a maximum.

## Bragibooks changes

1. Add `processing.output_codec` (`auto`, `match`, `usac`; default `auto`) and optional `processing.output_bitrate_kbps`. Add the database migration, YAML/environment loading, Settings API fields, legacy-settings carry-through, validation, processor snapshots, and deployment pins `PROCESSING_OUTPUT_CODEC` and `PROCESSING_OUTPUT_BITRATE_KBPS` using the existing pin/reassert/save-preservation pattern.
2. Extend Settings with an Output codec select and optional Output bitrate number field, next to Output file mode. Explain that blank preserves input bitrate in `match` and `usac`, preserves legacy detection in `auto`, and that an explicit target applies when re-encoding. State that 128 kbit/s is guidance rather than a cap. Render pinned controls read-only and preserve pinned values on unrelated saves.
3. Extend stream probing to retain codec, profile, audio bitrate, channel layout, sample rate, and audio configuration for every audio stream. Increment `SourceMetadataSchema` and re-probe older stored snapshots before using them for codec or bitrate decisions. Expose a narrow read-only codec projection to Import, Match, Books, and existing-media review.
4. Align input discovery and queue validation with engine capabilities. Support USAC inside MP4/M4B containers. Reject raw `.usac`/`.xhe` and other unsupported streams before processing with a clear error.
5. Freeze the selected codec policy, resolved bitrate, rate-control rule, channel count, sample rate, per-stream evidence, and source identities in `jobArgs` and the authoritative queue snapshot. Serialize fields only when the engine advertises support in `--capabilities`. Require the engine to report schema 2 and resolver 4 plus the USAC output-codec capabilities, and refuse an unsupported engine before launch. If the engine identity changes, update Bragibooks and require re-preview and requeue of snapshots captured under the old identity. Legacy jobs without new evidence retain `auto`.
6. Extend `JobFile` and `JobFileJSON` with optional `output_codec` and `output_bitrate_kbps`. Send the resolved effective bitrate for every `match` or `usac` transcode and for an `auto` transcode with an explicit target. Omit it for blank-target `auto` and verified stream-copy jobs. An absent bitrate when `match` or `usac` requires a transcode is a job-contract error; do not silently trigger legacy Auto detection.
7. Update native-copy and file-mode eligibility so USAC is not treated as ordinary AAC based only on its `.m4a` or `.m4b` suffix. Preserve input-identity checks at engine launch.
8. Add focused tests for USAC probe classification, every codec mode, single and mixed inputs, missing bitrate evidence, duration-weighted bitrate resolution, validation and bounds, unsupported preserved bitrates, explicit targets, `auto` with an explicit target, legacy Auto behavior, settings persistence, deployment pins, queue-time freezing, raw USAC rejection, schema 2/resolver 4 identity and capability refusal, and USAC layout selection for mono-only, mixed mono/stereo, and multichannel inputs.

## Bitrate and layout contract

- For one input, use its measured audio-stream bitrate. For multiple inputs with complete evidence, use a duration-weighted average.
- If audio bitrate evidence is missing, derive it from audio packet sizes and duration where possible. If it remains unavailable, refuse the job and ask the operator to set Output bitrate.
- Validate explicit targets at Settings against the engine-reported codec bounds and the 2 kbit/s USAC grid. At queue time validate every resolved effective bitrate against the range reported for the selected codec, channel count, and sample rate.
- For USAC, round to the nearest 2 kbit/s, rounding odd values upward. Reject unsupported values instead of silently clamping them. If a preserved bitrate is unsupported, name the input bitrate and ask the operator to set Output bitrate.
- For USAC output, if every input natively uses 48 kHz, output 48 kHz. Otherwise output 44.1 kHz. Resample explicitly with `-ar`.
- For USAC output, use mono when every input is mono, stereo when any input is stereo, and stereo after explicit downmix when an input has more than two channels. Reject unsupported layouts. Ordinary AAC transcodes keep the existing channel-layout and sample-rate handling, and the engine validates their bitrate against the actual output layout and rate.

## Container changes

- Remove the distro FFmpeg installation from `docker/Dockerfile` and `docker/Dockerfile.dev`.
- Copy the pinned `ffmpeg` and `ffprobe` binaries from `/usr/local/bin` in the compatible `m4b-merge` image into `/usr/local/bin` in both Dockerfiles. Do not introduce a separate user-maintained FFmpeg Dockerfile.
- Pin the compatible `m4b-merge` image by multi-arch index digest in both Dockerfiles after publishing the capability document and media tools. The image must report schema 2, resolver 4, and the USAC codec capabilities.
- Package the application GPL license, the copied `m4b-merge` GPL license, FFmpeg/FDK notices, and source-access directions in the image. Adjust `.dockerignore` so required notices reach the build context. Keep the license and patent analysis open for review rather than treating it as settled.
- Update `README.md`, `docs/configuration.md`, and `docs/releasing.md` with the pinned engine/media requirements, nonfree redistribution notice, source offer, and patent notice.

## Verification

- Compare representative blank-target Auto transcodes from the previous FFmpeg build and FFmpeg 9.1. Record byte differences and inspect listening quality. Do not claim byte-identical output without this comparison. Confirm that stream-copied files remain unchanged.
- Verify `ffmpeg -encoders` and `ffprobe` report the expected USAC decoder and `libfdk_xhe_aac` encoder. Encode with `-c:a libfdk_xhe_aac -f mp4`, probe for `codec_name=aac` and `profile=xHE-AAC`, and decode the result.
- Test `auto`, `match`, and `usac` with AAC, USAC-in-MP4, MP3, and mixed inputs. Verify `auto` with an explicit target keeps copy candidates as copies and uses the target on transcodes. Verify explicit targets in `match` and `usac` force re-encoding when a copy cannot meet them. Test missing bitrate evidence, unsupported preserved bitrates, missing encoder support, cancellation, raw USAC rejection, schema 2/resolver 4 and capability refusal, and upgrade/requeue recovery.
- Compute audio-only bitrate from audio packet sizes and audio duration, excluding cover art and container overhead. Establish the measurement tolerance from short encoder tests and assert it for explicit targets.
- Run focused Go tests, frontend checks/tests, production builds, and real container smoke tests. Inspect Settings at desktop and phone sizes.

## Compatibility risks

- The current engine rejects unknown structured-job fields and treats every `.m4a`/`.m4b` input as a native copy candidate. New fields require capability gating and backward-compatible job handling.
- The `m4b-merge` workspace branch is at schema 1 and resolver 3 while the pinned v2.5.0 engine uses schema 2 and resolver 4. Integration must ship an engine based on v2.5.0 or later that keeps schema 2 and resolver 4 and adds the USAC capabilities. Do not pin a schema 1/resolver 3 build or lower Bragibooks’s accepted identity.
- FFmpeg 9.1 changes the native AAC encoder. Auto output may differ at the byte level even when policy and bitrate are unchanged.
- USAC playback depends on the destination player. AAC compatibility does not guarantee playback in older players, car devices, e-readers, or browser clients.
- Multi-file inputs with different sample rates or channel layouts require direct tests. Raw `.usac` and `.xhe` inputs remain outside native-input scope.
