# Native USAC and bitrate support plan

Status: reviewed; ready for implementation. Independent review returned ship with no blocking findings.

## Confirmed outcome

Add native USAC input handling and Settings controls for output codec and optional target bitrate. Support `auto` (default), `match`, and `usac` codec modes. Change both Bragibooks and `m4b-merge`, and provide a USAC-capable FFmpeg build. Existing jobs retain their queued policy, and blank-target `auto` retains the legacy codec, copy, and bitrate policy.

User decisions:

- Support USAC inside MP4/M4B containers. Raw `.usac` and `.xhe` inputs are not in the initial native-input scope and produce a clear unsupported-input error.
- `match` uses AAC for mixed-codec sets, MP3, and other non-MP4 inputs. Raw USAC files are rejected before queueing because they are outside the supported input scope.
- Match input and USAC modes preserve the input audio bitrate when no target is set.
- An optional target bitrate overrides preserved bitrate for transcoding.
- Auto keeps its legacy codec/copy and blank-target bitrate behavior. When the container uses FFmpeg 9.1, Auto transcodes use that release’s native AAC encoder; byte-identical output is not guaranteed and representative outputs must be compared.
- Use a pinned nonfree FFmpeg image with license and source notices.
- 128 kbps is spoken-word guidance, not a hard maximum.

## Evidence from the current code

- Import and folder discovery accept broader audio extensions in `internal/audio/cover.go` and `internal/api/books.go`, while processing accepts only `.mp3`, `.m4a`, and `.m4b` in `internal/api/processing.go`.
- Source probes retain codec and bitrate evidence in `internal/audio/source_metadata.go`, but currently keep only the first audio stream's quality fields. FFprobe reports USAC as AAC with the `xHE-AAC` profile, so codec name alone cannot distinguish USAC from ordinary AAC.
- `file_mode` in `internal/config/config.go` controls source-file handling (`copy`, `move`, `hardlink`, `symlink`), not output codec or bitrate. The Settings form has no output-codec or target-bitrate control.
- Bragibooks' structured `JobFile` in `internal/audio/job.go` has no codec or bitrate field. The engine's schema 2 job uses `deny_unknown_fields`.
- The container installs Debian FFmpeg and pins `m4b-merge` v2.5.0 in `docker/Dockerfile`. The inspected container has FFmpeg 7.1.6 without a USAC encoder.
- Upstream v2.5.0 chooses Copy for every `.m4a`/`.m4b` set and Transcode otherwise. Its transcode path detects and averages source bitrates, rounds them to `[64, 96, 128, 192, 256, 320]` kbps, and falls back to 128 kbps. Its structured processor path does not set `target_bitrate`.
- FFmpeg 9.1 adds `libfdk_xhe_aac`. A temporary build encoded MP4 successfully; FFprobe reported `codec_name=aac`, `profile=xHE-AAC`, and the file decoded without errors. Short CBR/VBR tests produced distinct outputs. These are encoder checks, not listening tests.

Primary references:

- [FFmpeg 9.1 changelog](https://github.com/FFmpeg/FFmpeg/blob/release/9.1/Changelog)
- [FFmpeg encoder documentation](https://github.com/FFmpeg/FFmpeg/blob/release/9.1/doc/encoders.texi)
- [FFmpeg libfdk-xhe-aac source](https://github.com/FFmpeg/FFmpeg/blob/release/9.1/libavcodec/libfdk-xhe-aacenc.c)
- [Fraunhofer xHE-AAC whitepaper](https://www.digitalmedia.fraunhofer.de/content/dam/dcinema/en/documents/FraunhoferIIS_xHE-AAC_Whitepaper.pdf)
- [Fraunhofer xHE-AAC technical paper](https://www.iis.fraunhofer.de/content/dam/iis/de/doc/ame/wp/Technical%20Paper_xHE-AAC_Bridging_the_gap_between_speech_and_audio_coding.pdf)
- [Apple WWDC20 session 10158](https://developer.apple.com/videos/play/wwdc2020/10158/)
- [LibriVox M4B guidance](https://wiki.librivox.org/index.php/How_To_Make_M4B_Files)
- [Libation audio-format documentation](https://getlibation.com/docs/features/audio-file-formats)
- [Upstream m4b-merge source](https://github.com/djdembeck/m4b-merge/tree/develop)

## Bitrate policy

Add optional `processing.output_bitrate_kbps`. For `match` and `usac`, blank or zero preserves the resolved input audio bitrate. For `auto`, blank preserves the legacy bitrate resolver, including standard-value rounding and its 128 kbit/s fallback. A positive value is a fixed total audio-stream bitrate in kbit/s and applies to transcoding in every mode. It is not a per-channel rate.

| Mode | Blank target | Explicit target |
| --- | --- | --- |
| `auto` | Exact legacy codec, copy, and bitrate behavior | Fixed target on the existing transcode path only; copy candidates remain copies |
| `match` | Preserve matched codec and input audio bitrate when transcoding | Fixed target; force re-encoding when a copy cannot meet it |
| `usac` | Convert to USAC at preserved input audio bitrate, except a compatible single-file copy | Convert to USAC at the fixed target and force re-encoding when needed |

For new-mode transcodes, resolve bitrate at queue time:

1. Use the audio stream's bitrate, not container bitrate that includes cover art or overhead.
2. Use the measured value for one input. For multiple inputs with complete evidence, use a duration-weighted average.
3. If audio bitrate evidence is unavailable, derive it from audio packet sizes and duration where possible. If it still cannot be determined, refuse the job with a clear message asking the operator to set Output bitrate. Do not silently substitute a different quality target.
4. For USAC, use CBR with an explicit `-b:a`. Validate explicit targets at Settings and every resolved effective bitrate at queue time against the range established for the selected codec, channel count, and sample rate by the engine capability probe and encoder tests. Round the resolved value to the nearest 2 kbit/s, rounding odd values upward. Reject values outside the supported range instead of silently clamping them. If a preserved input bitrate is unsupported, reject the job with a message that names the input bitrate and asks the operator to set Output bitrate. Do not rely on the encoder's implicit bitrate default.
5. For new AAC transcode paths, pass an explicit `-b:a`; do not apply the legacy Auto standard-value rounding. Keep Auto's existing codec and blank-target bitrate behavior. When using FFmpeg 9.1, retain native AAC (`-c:a aac`) and compare representative outputs during container verification.
6. Freeze the codec policy, resolved bitrate, rate-control rule, channel count, sample rate, per-stream evidence, and source identities in `jobArgs` and the authoritative queue snapshot. A settings change after queueing cannot alter the job. Legacy jobs without the new evidence retain Auto behavior.
7. Send `output_bitrate_kbps` to the engine as the resolved effective bitrate for every `match` or `usac` transcode, whether the operator left the setting blank or supplied a target. An absent field in those modes is a job-contract error; it must not silently trigger legacy Auto detection. Add a test for `output_codec` without `output_bitrate_kbps`.

The Settings helper text can say that 128 kbit/s is a practical spoken-word target with diminishing returns above it. Values above 128 kbit/s remain allowed because preserved sources and operator choice can legitimately use them.

## Codec contract

- `auto`: preserve the legacy extension-based copy/transcode decision and bitrate resolver when the target is blank. Do not apply the new probe-based copy rules to Auto.
- `match`: preserve AAC or USAC when the input is natively copyable into M4B. Use stream copy only when every input has the same codec and compatible MP4/M4B parameters. For homogeneous AAC/USAC MP4 sets that require re-encoding, use the matched codec at the resolved bitrate. For mixed-codec sets or other non-MP4 input, transcode the complete set to AAC. Raw `.usac` and `.xhe` inputs fail validation in every codec mode before processing. Never silently mix codecs in one output.
- `usac`: transcode to USAC, including already-USAC inputs when a merge or metadata rewrite requires it. A single input may use a stream copy only when the output codec is already USAC and no re-encoding is required.
- Support USAC inside MP4/M4B containers. Detect and reject raw `.usac` and `.xhe` inputs with a clear unsupported-input error; do not add a custom raw-USAC demuxer to this implementation.
- Use native FFmpeg AAC (`-c:a aac`) for ordinary AAC output. FDK AAC is not required for ordinary AAC; use `libfdk_xhe_aac` for USAC output.
- USAC output uses `libfdk_xhe_aac` with explicit CBR and `-b:a`. If every input natively uses 48 kHz, output 48 kHz. Otherwise output 44.1 kHz. FFmpeg explicitly resamples inputs to the selected rate with `-ar`; it does not infer the output rate from the input. Use mono when every input is mono, stereo when any input is stereo, and stereo after explicit downmix when an input has more than two channels. Apply downmix explicitly with `-ac`; unsupported layouts produce a diagnosed error.
- Keep the output container as M4B/MP4. USAC does not require a `.usac` output extension. Use `-f mp4` for descriptor-bound outputs because MP4 does not automatically recognize the `.m4b` suffix.
- Display `USAC` for a probed `xHE-AAC`/AOT 42 stream and retain the underlying container separately. Existing `format_type` remains the container format.

## Bragibooks changes

1. Add `processing.output_codec` (`auto`, `match`, `usac`; default `auto`) and optional `processing.output_bitrate_kbps`. Add database migration, YAML/environment loading, settings API fields, legacy-settings carry-through, validation, processor snapshots, and the deployment pins `PROCESSING_OUTPUT_CODEC` and `PROCESSING_OUTPUT_BITRATE_KBPS` using the existing pin/reassert/save-preservation pattern.
2. Extend Settings with an Output codec select and an optional Output bitrate number field. Explain that blank means keep input bitrate in `match` and `usac`, preserves legacy bitrate detection in `auto`, and that an explicit target applies when re-encoding. Explain that 128 kbps is guidance rather than a cap. Render both controls read-only when pinned and preserve pinned values on unrelated saves. Keep both separate from Output file mode.
3. Extend stream probing to retain codec, profile, audio bitrate, channel layout, sample rate, and audio configuration for every audio stream. Increment `SourceMetadataSchema` and re-probe older stored snapshots before using them for codec or bitrate decisions. Expose a narrow read-only codec projection to Import, Match, Books, and existing-media review.
4. Align discovery and queue validation with the new engine capabilities. Support USAC in MP4/M4B containers and reject raw USAC or other unsupported streams before processing with a clear error.
5. Freeze output codec, resolved bitrate, rate-control rule, layout, sample rate, per-stream evidence, and input identities into `jobArgs` and the authoritative queue snapshot. Serialize new fields only when the engine advertises support. Refuse an unsupported engine before launch. Legacy jobs without new evidence keep Auto.
6. Update native-copy and file-mode eligibility so USAC is not treated as ordinary AAC based only on its suffix. Preserve input-identity checks at engine launch.
7. Add focused tests for USAC probe classification, all codec modes, single and mixed inputs, missing bitrate evidence, duration-weighted bitrate resolution, bitrate validation and bounds, unsupported preserved bitrates, explicit targets, legacy Auto behavior, settings persistence, queue-time freezing, raw USAC rejection, unsupported-engine refusal, and USAC layout selection for mono-only, mixed mono/stereo, and multichannel inputs.

## `m4b-merge` changes

1. Add optional `output_codec` and `output_bitrate_kbps` fields plus capability declarations. Keep them optional within the existing schema 2 / resolver 4 contract so queued jobs remain valid. If an identity change is unavoidable, require a tested migration that preserves queued-job behavior.
2. Replace extension-only native-copy decisions with probed audio-stream codec/profile decisions for new modes. Keep the legacy Auto path unchanged when the new fields are absent.
3. Build FFmpeg arguments from the requested codec and frozen bitrate. Keep the existing AAC path for blank-target Auto; use `libfdk_xhe_aac` for USAC and `-c copy` only for a verified compatible stream copy.
4. For USAC, pass explicit CBR and `-b:a`, plus explicit `-ar`, `-ac`, and `-f mp4` as needed. For new AAC transcodes, pass explicit `-b:a`. When `output_codec` is absent or `auto` and `output_bitrate_kbps` is absent, use legacy `detect_bitrate`. When `output_codec` is `match` or `usac` and `output_bitrate_kbps` is absent, reject the job before encoding; Bragibooks sends the resolved effective bitrate for those transcodes.
5. Preserve chapters, covers, metadata writes, atomic publication, cancellation, and recovered artifacts. Test the pinned `mp4ameta` tagger with real USAC MP4 files. Probe codec/profile, channel layout, sample rate, audio packet bitrate, duration, and full decode before publication. Compute audio-only bitrate from audio packet sizes and audio duration, excluding cover art and container overhead. Fail structural mismatches and enforce a documented tolerance for explicit targets; record or warn for automatic preservation. Record resolved and measured bitrate in the job log.
6. Add an upstream issue or branch and record the minimum engine version/capability required by Bragibooks. Pin that engine and its digest in both `docker/Dockerfile` and `docker/Dockerfile.dev`.

## Container and verification

- Build a pinned nonfree FFmpeg 9.1+ image with `--enable-nonfree --enable-libfdk-xhe-aac` and the required FDK libraries. Include the applicable FFmpeg/FDK license texts and source-availability notices in the image and release documentation. Do not rely on Debian's current FFmpeg package for USAC encoding.
- Verify encoder and decoder availability. Encode with `-c:a libfdk_xhe_aac -f mp4`, probe for `codec_name=aac` and `profile=xHE-AAC`, decode, and run through `m4b-merge` with chapters and metadata. Establish the bitrate measurement tolerance from short encoder tests and assert that measured audio-only bitrate stays within that tolerance.
- Compare representative blank-target Auto transcodes from the previous FFmpeg build and FFmpeg 9.1. Record byte differences and inspect listening quality; do not claim byte-identical output without this comparison. Confirm that stream-copied files remain unchanged.
- Test blank-target Auto against current v2.5.0 behavior, explicit-target Auto transcodes, `match` with AAC/USAC/mixed inputs, `usac` from MP3/AAC/USAC-in-MP4 inputs, missing bitrate evidence, missing encoder support, cancellation, raw USAC rejection, and upgrade/requeue recovery.
- Run focused Go tests, frontend checks/tests, production builds, and real container smoke tests after implementation. Inspect Settings at desktop and phone sizes.

## Compatibility risks

- The pinned engine rejects unknown structured-job fields and treats all `.m4a`/`.m4b` inputs as native copy candidates. New fields need capability gating and backward-compatible job handling.
- The pinned engine requests `-c:a aac`, so FFmpeg selects its native AAC encoder unless another encoder is explicitly configured. FFmpeg 9.1's release notes announce improvements to that native encoder, but do not establish that every Auto transcode will differ. No before/after encoder comparison has been run. Compare representative Auto transcodes during container verification and record any audible or byte-level differences; stream-copied files do not re-encode.
- USAC playback depends on the destination player. FFmpeg and AAC compatibility do not guarantee playback in older audiobook players, car devices, e-readers, or browser clients.
- Multi-file inputs with different sample rates or channel layouts need direct smoke tests. Raw `.usac` and `.xhe` inputs remain outside the initial native-input scope and must fail with a clear error.
