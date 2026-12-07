# MAINTENANCE

Operational procedures that gate releases. The policy behind them is
ADR-0001 (clean-room) and docs/quality-gates.md. Understood defects left
unfixed on purpose, with the reason, go in docs/deferred-work.md; what
WaxFlow needs from the sibling Wax repos goes in docs/upstream-requests.md.

## Clean-room procedure

Reference tiers are defined in [ADR-0001](docs/adr/0001-clean-room-policy.md).
Operationally:

1. **Tier A work** (specs, papers, BSD/MIT/Apache/PD sources): study and
   port freely. Record every ported source in `THIRD-PARTY-NOTICES.md` in
   the same PR.
2. **Tier B work** (LGPL/GPL: LAME, Shine and its Go ports, ffmpeg, faad):
   never open while implementing the corresponding component. Behavioral
   analysis happens in separate, dedicated passes whose only outputs are
   black-box artifacts (behavioral notes under `docs/notes/`, parameter
   tables as data-only Go files beside the codec they serve, test vectors
   under `testdata/`) which implementation sessions then consume. No
   line-by-line porting, ever.
3. Tier B *binaries* are permitted as test oracles (differential CI jobs).
4. Every PR affirms the checklist in `.github/pull_request_template.md`.

### Reference ledger

| Component | Tier A references used | Tier B behavioral artifacts |
|---|---|---|
| codec/flac (decoder) | RFC 9639 (spec); IETF flac-test-files suite (test vectors, SHA-256-pinned); libFLAC behavioral fact only: unequal STREAMINFO block bounds mark pre-1.0 variable-blocksize streams (libFLAC is BSD/Tier A regardless; no source consulted) | none |
| container/flacn | RFC 9639 (spec) | none |
| container/ogg | RFC 3533 (spec); Xiph Ogg-FLAC mapping 1.0 (spec); waxlabel v1.10.0's reading of a stream behind a broken copy of its first page (a page beginning the stream that fails its checksum, its own first page excepted where the next good page continues it) and its stream end (any whole EOS page of the serial), ported so both readers find the same link; its first-page grouping (internal/ogg/parse.go pageReader: grouping holds until the first page that is not a first page, a first page while grouping begins a stream beside the read one, a later one a chained link), ported for the pages read behind damage among the first pages | none |
| codec/mp3 (decoder) | ISO 11172-3 / 13818-3 (spec); PDMP3 via hajimehoshi/go-mp3 (Apache-2.0, pipeline structure + tables); minimp3 (CC0, LSF scalefactor/intensity/band-edge handling); waxlabel v1.10.0's free-format opening rule and length search (opensFree, sideInfo, opensWith, freeHeads.length and its frame CRC-16), ported in `free.go` so both readers find a free-format stream's frame length alike | none |
| codec/mp3 (encoder) | ISO 11172-3 / 13818-3 (spec: quantization, Huffman, scalefactor/compress/preflag layout, the informative two-loop encoder structure); the forward Huffman tables and the polyphase analysis window are derived in code from the decoder's already-attributed decode trees and synthesis window (no new source); dsp/psy (own, spec-derived) drives the noise shaping; textbook filterbank/MDCT theory | Shine and LAME reached only as `ffmpeg -c:a libshine` / `-c:a libmp3lame` binary quality oracles (never opened; the ODG-proxy gate names Shine, LAME is informational) |
| container/mpa | ISO 11172-3 (spec); Xing/Info/VBRI and LAME-tag layout (documented interchange formats), both read through container/internal/mpegframes below | none |
| container/internal/mpegframes | ISO 11172-3 (spec: the frame header a walk hops by, and the side-info length the bit reservoir is measured past); Xing/Info/VBRI and LAME-tag layout (documented interchange formats). Moved out of container/mpa when a WAV data chunk and an AIFF-C SSND payload turned out to hold the same frames, so the walk, its resyncs, its seek backoff and its persistable index are written once | none |
| container/riff (MP3 payloads) | MPEGLAYER3WAVEFORMAT as documented by Microsoft: the twelve bytes behind the WAVEFORMATEX (wID, fdwFlags, nBlockSize, nFramesPerBlock, nCodecDelay) | ffmpeg's WAV muxer as the fixture generator and its demuxer as the differential oracle. It is also where one behavioral fact the document does not state was measured, and the code records it: ffmpeg writes a constant 1393 in nCodecDelay for every MP3 it wraps, whatever the stream's own LAME tag says, and its own WAV reader ignores the field, so the trims come from a metadata frame or from nowhere |
| container/aiff (MP3 payloads) | the QuickTime File Format specification's '.mp3' sound fourcc and its "ms" plus WAVE-format-tag escape hatch, which an AIFF-C names a compression type with; the same two spellings container/mp4 reads | none, and there can be none: ffmpeg's aiff muxer refuses MP3 outright and its demuxer refuses the result, so the fixture is built in-test and waxlabel is the second reader (oracletest) |
| dsp/psy | ISO 11172-3 Annex D model 2 and ISO 13818-7 Annex B (spec, informative psychoacoustic model); Terhardt ATH approximation and the bark scale (published formulas) | none |
| codec/aac (encoder) | ISO 14496-3 (spec, incl. the informative encoder annex's two-loop structure); Bosi/Goldberg (textbook); forward Huffman tables, band boundaries, and windows derived in code from the decoder's already-attributed tables (no new source) | ffmpeg's native AAC encoder reached only as a binary quality oracle (never opened; the ODG-proxy gate) |
| codec/aac (SBR/PS decode) | ISO 14496-3 4.6.18 and 8.6.4 (spec); normative parameter tables recorded per ADR-0001's parameter provision (see THIRD-PARTY-NOTICES) | ffmpeg's AAC decoder as the differential oracle and as a source of behavioral facts (validity bounds, header state-machine rules, the QMF restart modulation confirmed tap-for-tap against an instrumented build); table restatements as parameter cross-checks: faad2 and FFmpeg for the SBR tables, FFmpeg alone for the PS tables; no decoder logic taken |
| codec/aac (SBR encode) | ISO 14496-3 4.6.18 (spec, band tables and payload syntax shared with the decode entry above); the encoder-side 64-band QMF analysis, extraction heuristics, and grid logic written from the spec's decoder semantics (what the adjuster does with each field decides what to put in it); forward Huffman tables derived in code from the decoder's trees (no new source) | libfdk_aac reached only as a binary quality oracle where the nightly's ffmpeg carries it (never opened, bespoke license); ffmpeg's decoder as the cross-decoder conformance oracle on our own streams |
| codec/wavpack (encoder) | none: original. Mirrors our own ported decoder (the forward decorrelation passes are the algebraic inverses of the decode passes, the entropy writer the inverse of the reader), plus the two things the bitstream fixes: libwavpack's `store_weight` quantizer and the block checksum's fold. Levels, block length, adaptation rate, cascade candidates, and the candidate scoring (which codes each candidate rather than estimating it) are ours | round trip through our decoder at every level/depth/channel count, ffmpeg's decoder on the same files, `wvunpack -v` plus a reference decode as the strict gate (the only reader that checks every header field we write), and libwavpack as the size reference |
| codec/wavpack (decoder) | libwavpack 5.9.0 (BSD-3-Clause): the entropy decoder, decorrelation passes and their weight macros, metadata sub-block handlers, the exp2 mantissa table, and the block sync predicate ported faithfully because a lossless decoder has to be bit-exact (see THIRD-PARTY-NOTICES); the official WavPack test suite (test vectors, SHA-256-pinned) | ffmpeg's WavPack decoder and the reference `wavpack`/`wvunpack` binaries as differential oracles and fixture generators |
| container/wv | the WavPack block layout as documented in the reference headers (Tier A); waxlabel v1.10.0's damaged-block rules (a header read past its marker and size, of the stream's version, shared flags and shape, its index carrying on), ported so both readers place such a block alike; which span a packet carries is decided by a decode, which the library has none of | none |
| codec/ape (decoder) | the Monkey's Audio SDK 13.45 (BSD-3-Clause): the range decoder and both symbol models, the neural filter's dot product and sign-sign weight update, the adaptive predictor, the two header layouts, and the frame CRC ported faithfully because a lossless decoder has to be bit-exact (see THIRD-PARTY-NOTICES); the SDK source SHA-256-pinned so `make ape-tools` can build the reference `mac` tool | ffmpeg's APE decoder and the reference `mac` tool as differential oracles; `mac` is also the only fixture generator, since ffmpeg has no APE encoder |
| codec/ape (encoder) | the same SDK 13.45 (BSD-3-Clause): the range encoder with its deferred carry and flush, the predictor's and neural filter's compress paths, the mid/side matrix and CRC finalization, the two special-frame codes, and the file header / seek table / file-MD5 layout, ported because Monkey's Audio offers an encoder no choices to make (a level names one cascade; there is nothing to search over) and the ported form is byte-identical to the reference. Frame accumulation, the packet's own frame header, the muxer's word packer and its seek-table reservation policy are ours | round trip through our decoder at every written level/depth/channel count, ffmpeg's decoder on the same files, `mac -v` plus a `mac -d` decode as the strict gate (the only reader that checks the file MD5 over the header and seek table), and a byte-for-byte comparison of our coded frames against the reference encoder's |
| container/apen | the APE file layout as documented in the reference headers (Tier A); waxlabel v1.10.0's Monkey's Audio HeadMarker.Whole (`whole.go`), and its streamSearch.pastCopies rule for a copy of the head ahead of the stream (same marker, no whole stream, within its ResyncWindow), shared with container/mpc in container/internal/headcopy, where a copy the format does not confirm a stream behind must repeat 64 bytes of the head, or all of a shorter gap (this tree's own) | none |
| container/asf | the Advanced Systems Format specification (published: the GUID object tree, the File and Stream Properties layouts, the data packet's error-correction and payload-parsing headers with their length-type encoding, the compressed-payload form, the Simple Index Object, and the Marker Object); WAVEFORMATEX as documented (Tier A) | ffmpeg's ASF demuxer reached only as the `ffprobe -show_packets` and `-show_chapters` differential oracle (never opened; the marker walk's stepping policy is pinned against it by mutation, not read off its source); its muxer as the writer of the chapter fixture |
| codec/wma (analysis artifacts) | the published Bark-scale critical-band edges (`criticalFreqs`); ISO/IEC 14496-3's scalefactor Huffman book, which WMA reuses for VLC-coded exponents and which `codec/aac` already carries. Neither describes the bitstream: no WMA specification was ever published, which is why this row's Tier B column carries the format description that every other row takes from a spec | the dedicated analysis pass of 2026-08-20, whose only outputs are `docs/notes/wma-bitstream.md` (superframe and block layout, extradata flags, frame and block sizes, both exponent strategies, run/level coding, the noise model and its history-dependent index, the filterbank, the v1/v2 deltas, and an implementability checklist), `docs/notes/wma-oracle-corpus.md` (the 18-cell ffmpeg corpus with its coverage matrix, the paths an ffmpeg corpus cannot reach, and the measured delay, oracle noise floor and seek cost), and the data-only tables in `codec/wma/tables_*.go`, extracted mechanically from FFmpeg n9.0 under a SHA-256 pin by `codec/wma/tablesgen_test.go` (see THIRD-PARTY-NOTICES). No decoder logic was taken. The stage that implements the decoder consumes the notes and the tables and does not open FFmpeg; this row exists so that separation is auditable in history, since the notes land before the implementation starts |
| codec/wma (decoder) | `docs/notes/wma-bitstream.md` and `docs/notes/wma-oracle-corpus.md`, the ADR-0001 analysis artifacts the row above records, plus the data-only tables beside them. NOTHING ELSE: this stage did not open FFmpeg, and the separation is auditable in history because the notes were merged before it started. There is no specification to cite, so the notes ARE the description of record; where the implementation found them silent (v1 with variable block lengths, and stereo v1 with a bit reservoir) it refuses the combination by name rather than inventing behaviour, and the gap is written down instead of guessed at | two encoders and one decoder. The `ffmpeg` binary generates most fixtures and decodes all of them as the differential oracle; WINDOWS' OWN encoder, driven through Media Foundation by `scripts/wmfenc`, generates the rest. The second one is not a convenience: ffmpeg's WMA encoder is measurably narrow (a flat exponent curve, no noise fill, both channels always coded, no flags2 bit past the first, no bit rate under 24 kbit/s), and Microsoft's reaches the bit reservoir, variable block lengths, LSP exponents, noise fill and the tabulated band tables that it cannot. Scoring Microsoft's output with ffmpeg's decoder keeps the encoder and the oracle independent. Both are test-time only. What neither reaches, and the one defect the second one found, are named in docs/quality-gates.md |
| codec/wmalossless (analysis artifacts) | none. There is no Tier A reference for this format at all: no specification was ever published, and unlike `codec/wma` above there is not even a published table to cite, because the format uses no constant tables of any kind (see the note's section 12) | the dedicated analysis pass of 2026-09-10, run as its own session so the separation ADR-0001 requires is real and not a promise, whose only outputs are `docs/notes/wma-lossless-bitstream.md` (the WAVEFORMATEX and its decode flags, frame and packet geometry and the deferred cross-packet model, the tile header and subframe layout, the seekable-tile marker, the adaptive Golomb residual coder, the MCLMS and CDLMS filters, the two-channel lifting and the AC filter, output reconstruction, eight shapes to refuse by name, and an implementability checklist) and `docs/notes/wma-lossless-oracle-corpus.md` (the eight-format envelope Windows' encoder offers, the corpus and its synthesis recipe, and the measured delay, length, packet geometry and seek behaviour). **No table was extracted and no generator exists**, because the reference declares no static array of any kind. No decoder logic was taken. The stage that implements the decoder consumes the notes and nothing else; the reference source was deleted from the machine before that stage began, and the notes land in their own commit first, so the separation is auditable in history |
| codec/wmalossless (decoder) | `docs/notes/wma-lossless-bitstream.md` and `docs/notes/wma-lossless-oracle-corpus.md`, the ADR-0001 analysis artifacts the row above records. NOTHING ELSE: this stage did not open FFmpeg, and the separation is stronger than a promise, because the reference checkout the analysis pass had fetched was deleted from the machine before this stage began and the notes were written in their own session. There is no specification to cite and no table to extract, so the notes ARE the description of record. Where they mark something undetermined, this stage refuses it by name rather than inventing behaviour: arithmetic coding (which the reference refuses outright, so no description of it exists anywhere), the LPC filter (which the reference reads and never applies, so it is not an oracle for it either), transmitted CDLMS coefficients (two readings of the scaling that agree at one value of one field and nowhere else), a spliced packet, and a non-aligned tiling (which the reference reads off its own layout). Two things the notes describe completely but nothing can test are implemented rather than refused, and are named as deficits in docs/quality-gates.md instead of being left silent: the MCLMS predictor, whose flag no encoder sets, and the frame's start skip, whose meaning is an inference | two implementations and one encoder. WINDOWS' OWN ENCODER, driven through the Windows Media Format SDK by `scripts/wmfenc/wmfll.ps1`, is the only thing in existence that can write this format: FFmpeg decodes it and cannot encode it, and Media Foundation cannot write it either, so without that script the codec has no fixtures at all. The gate does not use a decoder as its oracle: a lossless decode returns the encoder's input, so the source PCM is the oracle and it is synthesized in Go. The `ffmpeg` binary is the secondary check, decoding the same committed bytes to the same samples, which makes two independent implementations agree on a file neither of them wrote. Both are test-time only |
| codec/wmapro (analysis artifacts) | the published Bark-scale critical-band edges, which this codec lays its scale-factor bands out on (`bandEdgeFreqs`); nothing else. As with `codec/wma` above, no WMA Pro specification was ever published, so this row's Tier B column carries the format description that every other row takes from a spec | the dedicated analysis pass of 2026-09-10, run as two sibling sessions so the separation ADR-0001 requires is real and not a promise, whose only outputs are `docs/notes/wma-pro-bitstream.md` (the WAVEFORMATEX and its two feature words, the frame-length rule the v1/v2 note left unfinished, the derived band edges, resample map and subwoofer cutoff, packet geometry and the cross-packet carry, the tiling walk, channel groups and all three decorrelation selections, scale factors in both forms, the vector and run-level coefficient layers with their escapes, quantisation, the inverse transform stated three ways with its sign and scale, windowing across a subframe-size change, the decoder delay and the trim fields, nine shapes to refuse by name, and an implementability checklist), `docs/notes/wma-pro-oracle-corpus.md` (the 189-format envelope Windows' encoder offers, the committed and generated corpus with its synthesis recipe and coverage matrix, and the measured delay, length, packet geometry, oracle floor and seek behaviour), and the data-only tables in `codec/wmapro/tables_*.go`, extracted mechanically from FFmpeg n9.0 under a SHA-256 pin by `codec/wmapro/tablesgen_test.go` (see THIRD-PARTY-NOTICES). No decoder logic was taken. The analysis pass wrote a throwaway decoder of its own to prove the notes were complete enough to implement from, and deleted it with the reference checkout; nothing of it reaches the tree. The stage that implements the decoder consumes the notes and the tables and does not open FFmpeg; this row exists so that separation is auditable in history, since the notes land before the implementation starts |
| codec/wmapro (decoder) | `docs/notes/wma-pro-bitstream.md` and `docs/notes/wma-pro-oracle-corpus.md`, the ADR-0001 analysis artifacts the row above records, plus the data-only tables beside them. NOTHING ELSE: this stage did not open FFmpeg, and the separation is stronger than a promise, because both analysis sessions deleted their reference checkouts and every scratch decoder from the machine before this stage began, and the notes land in their own commit first. There is no specification to cite, so the notes ARE the description of record. Where they mark something undetermined this stage refuses it by name rather than inventing behaviour: the low-bit-rate tool a non-zero word at extra offset 16 selects (measured against Windows' own decoder, the reference decodes such streams 61% and 94% wrong), its in-band payload, the channel transform section's leading bit, an unknown two-channel transform, a built-in decorrelation matrix for a group of more than six channels, and frames with no length prefix. Where they describe something completely that nothing can test it is implemented and carried as a named deficit in docs/quality-gates.md: the built-in decorrelation matrices, the explicit vector coefficient limit, and the post-processing transform field. One place the notes' prose contradicted their own pseudo-code (which subframe of a frame reads the scale-factor presence bit) was settled by the corpus, and the addendum at the end of the bitstream note records it. The channel count comes from nChannels with the mask as layout only, narrower than the notes describe, for the reason `codec/wmalossless` learned | two implementations and one encoder. WINDOWS' OWN ENCODER, driven through Media Foundation by `scripts/wmfenc/wmfenc.ps1 -Subtype Wma9`, is the only thing in existence that can write this format: FFmpeg decodes it and cannot encode it. The `ffmpeg` binary is the differential oracle, decoding committed bytes it did not produce, with its scalar path pinned (`-cpuflags 0`); Windows' own decoder (`wmfenc.ps1 -Decode`) is the second oracle the analysis pass used to size the gate and to establish the refusal. All three are test-time only |
| codec/wmavoice (analysis artifacts) | none. There is no Tier A reference for this format either: no WMA Voice specification was ever published, and the only published thing any of its tables samples is the two closed forms the postfilter's magnitude and power tables are drawn from, which the note states. | the dedicated analysis pass of 2026-09-11, run as its own session so the separation ADR-0001 requires is real and not a promise, whose only outputs are `docs/notes/wma-voice-bitstream.md` (the WAVEFORMATEX and its 46 extra bytes with all seven real blobs decoded, the variable bit mode tree, the pitch bounds and every field width derived from the sample rate, packet, superframe and frame geometry with the cross-packet carry and the rule that governs the last superframe's length, the seventeen frame types, LSP coding in both forms with the LSP-to-LPC expansion, both pitch codings, the gain predictor, both pulse schemes with their opposite sign polarities, the excitation and synthesis filter, the postfilter with all four of its transforms stated as closed forms and probed against the reference's library, the comfort-noise generator and what it does to a seek, output level and delay, nine shapes to refuse by name, and an implementability checklist) and `docs/notes/wma-voice-oracle-corpus.md` (the seven-format envelope Windows' encoder offers and which the corpus therefore covers whole, the coverage matrix as exact path counts, the measured length, packet geometry, oracle floor and seek convergence, and section 6, which is the reference defect below), plus the data-only tables in `codec/wmavoice/tables_*.go`, extracted mechanically from FFmpeg n9.0 under SHA-256 pins by `codec/wmavoice/tablesgen_test.go` (see THIRD-PARTY-NOTICES). No decoder logic was taken. The analysis pass wrote a throwaway decoder of its own to prove the notes were complete enough to implement from, reached 6.5e-06 peak agreement with the reference's scalar path on all seven cells, and deleted it with the reference checkout; nothing of it reaches the tree. That decoder is also what established the pass's main finding: **the reference holds a cross-packet superframe carry in a 256-byte buffer and silently decodes stale bytes when the carry exceeds 2048 bits**, which is what makes FFmpeg's output peak at 4.66 inside digital silence on four of the seven cells. The notes name the affected superframes so the gate can skip them by name rather than by widening a tolerance. The stage that implements the decoder consumes the notes and the tables and does not open FFmpeg; this row exists so that separation is auditable in history, since the notes land before the implementation starts | two implementations and one encoder. WINDOWS' OWN ENCODER, driven through Media Foundation by `scripts/wmfenc/wmfenc.ps1 -Subtype {0000000A-...}`, is the only thing in existence that can write this format: FFmpeg decodes it and cannot encode it. The `ffmpeg` binary is the differential oracle, decoding committed bytes it did not produce, with its scalar path pinned (`-cpuflags 0`); Windows' own decoder (`wmfenc.ps1 -Decode`) is the third implementation the analysis pass used to establish that the reference, and not this tree, is the one that is wrong in silence. Both are test-time only |
| codec/wmavoice (decoder) | `docs/notes/wma-voice-bitstream.md` and `docs/notes/wma-voice-oracle-corpus.md`, the ADR-0001 analysis artifacts the row above records, plus the data-only tables beside them. NOTHING ELSE: this stage did not open FFmpeg, and the separation is stronger than a promise, because the analysis session deleted its reference checkout and its throwaway decoder from the machine before this stage began, and the notes land in their own commit first. There is no specification to cite, so the notes ARE the description of record. Two things they mark as undetermined are decided here with the reason written in the code: the denoise filter's phase reference `h64`, which is the reference's transform library writing past the outputs its DST-I declares and which this decoder reproduces deliberately (the note measures the choice at 6.5e-06 against 6.4e-03, and a gate three orders of magnitude looser than the oracle's own floor hides real bugs), and what index 64 of the LPC power spectrum reads, which is bin 32's real part and is reproduced for the same reason. Everything the notes describe and no file can reach is implemented from the description and carried as a named deficit in docs/quality-gates.md rather than refused: the independent per-frame LSP path, frame types 8, 9, 10 and 14, the window coder's other four arms, the statistics field, the superframe count escape, the saturating pitch arm, LSP stabilisation and the DC removal filter. The one narrowing of the notes is the rate range: they admit 322 to 22097 Hz from the pitch bound and the history window, and this build additionally refuses a rate whose derived delta-pitch half-range is zero, which is every rate below about 8 kHz and which the notes state as a requirement without following it to its floor | two implementations and one encoder. WINDOWS' OWN ENCODER, driven through Media Foundation by `scripts/wmfenc/wmfenc.ps1 -Subtype "{0000000A-0000-0010-8000-00AA00389B71}"`, is the only thing that can write this format: FFmpeg decodes it and cannot encode it, and `MediaEncodingSubtypes` names no constant for it, so without the GUID form of that switch the codec has no encoder in reach at all. The `ffmpeg` binary is the differential oracle, decoding committed bytes it did not produce, with its scalar path pinned (`-cpuflags 0`); Windows' own decoder (`wmfenc.ps1 -Decode`) is the third implementation, which the analysis pass used to establish that the reference has a defect in specific superframes and which cannot itself be a gate, because it differs from both other decoders by 5 to 15 percent relative RMS everywhere for a reason nothing in reach can explain. All three are test-time only |
| codec/g711 | ITU-T Recommendation G.711 (1988): the A-law and mu-law segment structure, the bit inversions each law transmits, and the mu-law bias. Both expansion tables are computed at init from that structure rather than transcribed, and the tests check all 512 codes against a second closed form written from the same prose | ffmpeg's `pcm_alaw`/`pcm_mulaw` decoders as the differential oracle and its encoders as the fixture generators, in all three containers |
| codec/adpcm | the IMA Digital Audio Special Interest Group's *Recommended Practices for Enhancing Digital Audio Compatibility in Multimedia Systems* rev 3.00 (1992) for the IMA predictor and its two ported tables; Microsoft's *Multimedia Programming Interface and Data Specifications 1.0* and the *Multimedia Data Standards Update* for the WAVE block layouts of format tags 0x0011 and 0x0002 and the MS predictor's two ported tables; the QuickTime File Format specification for the `ima4` packet layout (see THIRD-PARTY-NOTICES for the four tables). Two behavioral facts the documents do not state are measured against the reference rather than inferred, and both are recorded in the code: the WAV layout's nibble-to-difference arithmetic is the multiply form where the IMA text writes the shift-add one, and QuickTime `ima4` carries its predictor across blocks instead of reloading it from every header | ffmpeg's `adpcm_ima_wav`, `adpcm_ima_qt` and `adpcm_ms` decoders as the differential oracle and its encoders as the fixture generators. It is also the counter-example the MS row needs: it ignores the file's predictor coefficient table where the specification says to use it, so a stream with a non-standard table decodes differently there and the divergence is documented rather than matched |
| container/internal/waveformat | the WAVEFORMATEX structure and the compressed tags' extra bytes as documented in the two Microsoft specifications above (Tier A); shared by container/riff and container/mp4, which describe the same audio with the same struct | none |
| container/adts (muxer) | ISO 14496-3 1.A (spec); the write-side inverse of the demuxer's header parser | none |
| container/mp4 (esds writer) | ISO 14496-1 section 7.2.6 descriptors (spec); the write-side inverse of the demuxer's parser | none |
| container/mp4 (PCM sample entries) | the QuickTime File Format specification (sound sample description versions 1 and 2, the LPCM formatSpecificFlags word, the wave/enda wrapper, and the uncompressed fourccs); ISO/IEC 23003-5 (the pcmC box); ISO/IEC 14496-12 (srat, and the sample-to-chunk mapping the chunk index reads) | ffmpeg behavioral facts, each measured rather than assumed: an 'enda' box forces little-endian and never big-endian, so it overrides a fourcc that names an order in one direction only ('twos' with enda 1 reads as pcm_s16le, 'sowt' with enda 0 stays little-endian); the width-stating fourccs carry a conventional 16 in samplesize whatever they hold, while 'raw ' and 'NONE' name an encoding and leave the width to that field (pcm_u8 at 8 bits, pcm_s16be at 16, for both); and the mp4 muxer writes a ZERO 16.16 rate field with no srat box above 65535 Hz, which is what makes the media-timescale fallback load-bearing rather than defensive |
| container/mp4 (channel layouts) | Apple's CoreAudioTypes header as published in its SDKs (the AudioChannelLayoutTag, AudioChannelLabel and AudioChannelBitmap enumerations and the AudioChannelLayout and AudioChannelDescription structs; read from the macOS 11.3 SDK's CoreAudioBaseTypes.h, the copy at MacOSX11.3.sdk/System/Library/Frameworks/CoreAudioTypes.framework/Versions/A/Headers in the phracker/MacOSX-SDKs mirror on GitHub), transcribed into `container/mp4/chan.go` for every tag of at most eight channels; the QuickTime File Format specification, which names the `chan` extension as that struct; ISO/IEC 14496-12 12.2.4 (the `chnl` ChannelLayout box); ISO/IEC 23091-3:2018, the coding-independent code points for audio (the ChannelConfiguration and OutputChannelPosition tables; 14496-12 cites its withdrawn predecessor ISO/IEC 23001-8, which carried the same tables), checked against the standard's own text as its Amendment 1 (2022) replaces both tables whole: the amendment's sample at standards.iteh.ai (pages 5 to 10) reprints Table 2 (the loudspeaker index, whose names for rows 0 to 31 match `chnl.go` exactly) and Table 3 (the configurations, whose rows 1 to 7, 9 to 12 and 14 match `chnl.go` row by row and in channel order); the `omittedChannelsMap` bit order (least significant bit first, in the configuration's channel order, a set bit meaning absent) is the ChannelLayout semantics in the ISO/IEC 14496-12:2012/DAmd 4 sample at the same site, which is the amendment that introduced the box. The rows a writer produces are confirmed against files too: positions 0 to 3, 4 and 5, and 8 and 9 are exactly what ffmpeg 8.0.1 writes for L R C LFE, its side pair and its back pair, and configurations 1 to 6 are held to `codec/aac`'s Table 1.19 masks by a test | ffmpeg's `chan` and `chnl` writers as the fixture generators and `ffprobe` as the layout oracle, with one measured divergence recorded in docs/quality-gates.md (a lone `Ls Rs` pair is ffmpeg's side pair and this tree's back pair) and the oracle's own history by release measured on builds of 6.1.1, 7.0.2 and 7.1.1 |
| container/mp4 (tags, chapters, data references) | waxlabel's MP4 codec (v1.9.0, and v1.10.0's data-reference rule: a track whose every sample entry names a data reference to another file holds no audio of this one and is passed over), the maintainer's own library and the second reader of every MP4 source: the text-atom, freeform and keys-store name tables with the alias fold, the item reading rules (first store and first slot per key, the year-before-date exception), the chapter track selection, edit-list timing and chpl merge, the title decoding with its Mac OS Roman and Windows-1252 tables, and the item builder the muxer mirrors, ported so both readers give one answer for a file, oracletest sweeping every row of `waxlabel.NameTable(FamilyMP4)` through both readers and holding every name container/mp4's tables read to a library row, alias or key; the ID3v1 genre list the `gnre` atom indexes is reference data; ISO/IEC 14496-12 and the QuickTime File Format specification for the boxes themselves | ffprobe as a binary, for the chapter track's timing on our own output (oracletest) |
| container/asf (tags), container/internal/apev2 (item names) | waxlabel's ASF and APE name tables (`waxlabel.NameTable` since v1.10.0), its shared alias table and its number/total split, mirrored so both readers key one field alike, and v1.10.0's reading of the header objects past the Header Object's stated count and of the Header Extension to the end of the object; oracletest sweeps every NameTable row through both readers and holds every name the native tables read to a library row, alias or key | none |
| format (leading tags), internal/id3 (the frame walk), container/internal/trailer (Lyrics3, a tag behind junk), container/internal/mpegframes (joined streams, free-format lengths), container/internal/jointtag (ID3 tags between frames) | waxlabel v1.10.0's resolution of a leading ID3v2 tag whose declared size is wrong, within the open's 64 KiB windows: the frame walk with v2.4 sizes read sync-safe, a size byte of 0x80 or more read plain as TagLib does and a second all-plain reading, its printable frame IDs and known-ID tables (the walk reads a tag's padding only as far as it needs: zeros up to a declared end where a tag or stream opens reach it, where the library reads them all); the size believed where the frames and padding reach it; the stream searched for inside the size, a run ahead of it stale when it is two whole units cut short, a run the stream repeats once, units of another configuration or units copied from further in; a marked stream's head copies passed, a stream whole up to where the next of its kind opens never passed over (`format/whole.go` ports HeadMarker.Whole for FLAC, container/apen and container/mpc theirs, and wholeStream with OpensStream and EndsStream for WavPack; its `again` case is this tree's own), and a stream of frames joined to itself never taken for a copy of its head (joinedToItself; a copy whose last unit is cut where it parts from the stream stays a copy, this tree's own, where the library asks only confirmed starts); v1.9.0's Lyrics3 and behind-junk APE search; v1.10.0's joined-MP3 measure (each stream as it plays alone, its metadata frame no audio), its joint rule for ID3 tags between frames (PassJoint, readJointTag, LooksLikeID3v1; a reserved version byte (0xFF) is a tag between joined streams all the same, passed at its declared size as HEAD's walk passed it, where the library calls it no tag, this tree's own; ADTS takes a tag whose size nothing in it bears out only where a scan inside the tag finds no frame, keeping frames HEAD's scan recovered, this tree's own; `jointtag` reads a pass from a share of 128 KiB plus a quarter of the bytes in front of the tags, charged read by read, where the library takes 64 KiB on top of the buffer it holds), its free-format length handed from frame to frame (freeHeads.sized, with a one-frame-on check in place of a search at every hop) and its probe for an Info tag LAME wrote where it would lie without the CRC; a stated total bounding the stream (the library's internal/mp3 parse); a join on a bare frame held to the stream's own frame count is this tree's own | ffmpeg and ffprobe as binaries, for decoded lengths |
| container/mka (damage, FLAC CodecPrivate) | waxlabel v1.9.0's 64 KiB resync between Segment children and its set of level-1 IDs, so both readers end a damaged file at one place, and v1.10.0's FLAC CodecPrivate rule (a bare 34-byte STREAMINFO, or the marker form with its four bytes unchecked) | ffmpeg as a binary, for sample counts |
| codec/musepack (decoder) | libmpcdec from musepack_src_r475 (BSD-3-Clause), the format's own decoder: the SV7 and SV8 Huffman books and their canonical decoding, both frame syntaxes and the scalefactor state machines, the requantisation tables, the noise generator, the polyphase synthesis and its window, and the header field conversions, ported faithfully because a decode has to match the reference's own output (see THIRD-PARTY-NOTICES); the enumeration, log and Golomb codes computed from their definitions rather than transcribed; the SV8 packet specification as mirrored at mutagen-specs.readthedocs.io; the tarball and mppenc 1.16 SHA-256-pinned so `make mpc-tools` builds the reference tools | mpcenc (in the same tarball) and mppenc 1.16 are LGPL and reached as encoder binaries only, never opened; ffmpeg's mpc7/mpc8 decoders as the secondary differential oracle, whose noise-substitution level is recorded as a measured divergence in docs/quality-gates.md |
| container/mpc | libmpcdec's demuxer (BSD-3-Clause): the SV7 word order, the tail count and decay-frame rule, the SV8 packet framing, the seek table's code and sign rule, and the chapter search; the SV8 specification for the packet keys and the chapter tag's shape (an APEv2 tag without its preamble), confirmed on files the reference chapter editor wrote and recorded in docs/notes/musepack-chapters.md; waxlabel v1.10.0's walk of an SV7 stream whose header counts no frames, to where no frame follows (its 1152-a-frame length is not ported: the length stays the reference decoder's); its Musepack HeadMarker.Whole (`whole.go`) and the head-copy rule container/apen records (container/internal/headcopy) | mpcchap (GPL, in the same tarball), built by `make mpc-tools` against our libcuefile stub in scripts/mpcchap and run as a binary to write the chapter fixture; ffmpeg's two Musepack demuxers reached only through `ffprobe -show_packets` (never opened) |

## AAC patent-status review

**Recorded 2026-07-10, when the AAC-LC encoder was enabled in release
builds.** This is a good-faith engineering review, not legal
advice.

- WaxFlow implements only the AAC-LC toolset: window switching, TNS,
  M/S stereo, Huffman coding, the two-loop quantizer. Every one of
  these tools is present in MPEG-2 AAC (ISO/IEC 13818-7, published
  1997; essential filings 1997 and earlier), whose base patents, on
  20-year terms, expired by the late 2010s. Commonly cited expiry
  surveys place the last base AAC-LC-relevant patents' expiry in the
  early 2020s across major jurisdictions; all predate this review by
  several years.
- Public precedent: Red Hat's legal review cleared an LC-only encoder
  and decoder ("fdk-aac-free") for Fedora in 2017, and distributions
  have shipped LC codecs since. ffmpeg has shipped a native AAC-LC
  encoder in default builds for years.
- **SBR/PS review, recorded 2026-08-15** (the redo this section's
  self-trigger demanded before HE-AAC decode ships; same class of
  good-faith analysis that cleared LC):
  - Classic SBR's essential patents are expired. The core Coding
    Technologies/Dolby family (priority 1997-06-10): US7283955 expired
    2021-01-05. The 2002-era refinement family (EP1408484, adaptive
    noise floor) is expired. The last known straggler, US8935156
    ("Enhancing performance of SBR"), expired 2026-03-09, five months
    before this entry.
  - PS's essential patents are expired. The canonical Philips family
    (Breebaart/Schuijers, priority 2002-07): US7542896 lapsed
    fee-related, term end 2025-05-26 at the latest. The v2 spec froze
    in 2004; nothing essential to it outlives 2026 by more than
    administrative term adjustment.
  - The live mines are **enhanced SBR**: Dolby holds active patents to
    2039 (US11810590, US11810591, US11810592, US11862185, US11289106;
    priority 2018) covering harmonic transposition, pre-flattening, and
    eSBR signaling. Post-spec filings cannot be essential to the
    2003/2004 codec. Keep-out rule: implement classic spectral-patching
    SBR per ISO/IEC 14496-3 only, never eSBR, and skip its extension
    payloads. The keep-out is executable, not aspirational:
    `codec/aac/sbr_esbr_test.go` proves an eSBR extension id is skipped
    by length with output identical to the classic-only decode.
  - Context: Via LA still licenses the pool list, as it did for AAC-LC
    years after LC essentials expired (Red Hat cleared LC in 2017;
    ffmpeg ships it by default; no enforcement since).
- The HE-AAC v1 and v2 decoders (SBR, PS, downsampled SBR, ADTS
  implicit signalling; 2026-08) ship under that review, and so does the
  HE-AAC v1 *encoder* (2026-08): it emits classic spectral-patching SBR
  only, no eSBR tool exists to signal, and the expired families above
  cover the encode direction of the same technology. xHE/USAC or a PS
  (v2) encoder would trigger a redo.

## Musepack patent-status note

**Recorded 2026-09-01, when the Musepack decoder was registered.** A
good-faith engineering note, not legal advice. Musepack is MPEG-1 Layer II
machinery (the 32-band polyphase filterbank, the 36-sample subband frame)
with its own quantisation and entropy coding. The Layer II patents expired
worldwide by 2017, the format's authors have always stated it to be
patent-free, and no licensing pool ever existed for it. Decode only; the
encoder side is a non-goal and would change nothing here anyway.

## Listening-test protocol

The nightly encoder-quality harness (`make encoder-quality`, the
`encoder-quality` job in `nightly.yml`) is the objective gate: it encodes
the corpus with our encoder and the reference baseline (Shine for MP3,
ffmpeg's native aac for AAC-LC, libfdk_aac for HE-AAC where the nightly's
ffmpeg carries it, libvorbis for Vorbis, libopus via the reference tools
for Opus), scores both with the ODG-proxy (`internal/testutil/odg.go`, a
bark-band noise-to-mask ratio) or opus_compare, and fails when our corpus
mean falls below the baseline or any track drops more than the per-codec
allowance. The HTML reports are uploaded as CI artifacts.

Objective scores are a proxy, so a subjective ABX pass gates a release
when a codec's quality changes:

1. **Material.** Use the same corpus classes the gate names (broadband
   music, speech, transients, tonal). Prefer the pinned real-audio
   vectors once they land; the synthesized corpus is the interim stand-in.
2. **Preparation.** Encode each item with the release build and decode it
   back. Level-match decoded and reference to within 0.1 dB and align
   them sample-exact (the gapless trims already do this for our streams).
3. **Procedure.** Blind ABX (reference vs coded, order randomized) with at
   least 12 trials per item per listener, two listeners minimum. Record
   the identification rate; anything a listener cannot distinguish from
   the reference passes that item.
4. **Decision.** A release is clear when no item is reliably
   distinguished (identification rate not significantly above chance) at
   the target bit rate. A regression that the objective gate misses but a
   listener catches blocks the release and re-baselines the metric.

### A deliberately audible node needs a different protocol

The ABX protocol above rests on one assumption: the node under test is
trying to be transparent, so "the listener cannot distinguish it from the
reference" is a pass. Every codec and every resampler here is like that.

`dynamics=voice` is not. It **must** be distinguishable from the
reference; that is the entire feature, and a `voice` preset that passed
an ABX would be a broken one. Running the protocol above against it would
either fail it for working or, worse, pass it for doing nothing.

So a dynamics preset gets a **subjective sign-off** rather than an ABX,
and it is a release gate for exactly the same reason the ABX is: the
objective tests (`TestCompressorReducesRange` and friends) prove the
curve does arithmetic, not that the arithmetic sounds right.

1. **Material.** Spoken word, and specifically the case the preset exists
   for: a wide-range reading with quiet passages, not studio-levelled
   broadcast speech that has nothing left to compress.
2. **Preparation.** Serve the same source twice, `dynamics=off` and
   `dynamics=voice`, with the same `gain=` in both, since the preset acts
   on the post-gain signal and comparing across different levels compares
   the wrong thing.
3. **Procedure.** Sighted, not blind. Listen at low volume, which is the
   condition the preset exists for. The questions are: are the quiet
   passages now intelligible, does the loud material stay unpumped, and
   is the noise floor between phrases still unobtrusive (makeup gain
   raises it too).
4. **Decision.** One named listener signs off per preset per change to
   its curve. A `CompressorVersion` bump is the marker that this is owed
   again: the constant exists to invalidate caches, but it is also the
   flag that the curve moved and nobody has heard it yet.

A `LimiterVersion` bump does not carry the same marker by default, and the
`limiter-3` rebuild is the precedent. It replaced the one-pole attack with a
min-hold plus a smoothed envelope, so the resulting gain is smoother than the
old one, more conservative everywhere, and provably at or below the ceiling
where the old one was not. Every audible difference is in the direction of
less distortion, which makes it a defect fix rather than a voicing change. The
distinction that matters: a design that reaches the ceiling by *notching* the
gain at individual peaks would introduce a new artifact class and would owe the
listen, whatever its measurements said. Record the reasoning when bumping, so
the next bump is not decided by precedent alone.

## Fuzzing posture

Every parser (demuxers, packet decoders, probe, the HLS descriptor, the
signature verifier) carries a native `Fuzz*` target; findings become
committed regression corpus entries under `testdata/fuzz/`. The layout
is OSS-Fuzz-compatible (native Go fuzzing, no external fixtures needed
to build the targets), so onboarding to OSS-Fuzz needs only the
standard `compile_native_go_fuzzer` build script listing the targets.
Budgets: CI smoke 45 s/target and nightly 10 m/target, each split across
parallel jobs with `FUZZ_SHARD=k/N` (the 66 targets are about 11 hours of
nightly fuzzing, past the six hours one hosted job may run), and a release
soak via `make fuzz FUZZTIME=160m` (about 176 hours of aggregate fuzzing
across those targets; run it on a spare box, not CI).

## Release checklist (grows over time)

- [ ] `make check` green (fmt, vet, functional + race passes, the module
      suites `test-cli` / `test-oracle` / `test-example`, depcheck)
- [ ] `THIRD-PARTY-NOTICES.md` audited against the reference ledger
- [ ] Root `go.mod` require block still empty (the v1.0 structural
      guarantee; new dependencies belong in the cli or oracletest
      modules)
- [ ] **No module here requires a module that requires waxflow.** This is
      what keeps waxflow a leaf and the empty require block above
      structural rather than aspirational. `resolver/` was the only one
      that ever did (it required waxbin), and it was dropped 2026-07-17;
      its last commit is `8bc7751` ("Update itemPIDs function to include
      empty userPID in query"), so recovering that code is `git show
      8bc7751:resolver/resolver.go`, not archaeology. Adding such a
      module reopens the cycle risk this closed; the existing convention
      that a new `go.mod` entry needs justification is where that gets
      caught
- [ ] `make soak` on a quiet box: streaming soak clean (no goroutine or
      heap growth), TTFA p95 targets met; if the numbers moved, update
      them under Service targets in docs/quality-gates.md and the README's
      Performance summary
- [ ] Fuzz soak run for a release that touched any parser
      (`make fuzz FUZZTIME=160m`, see the fuzzing posture above)
- [ ] Client matrix re-run for a release that touched delivery:
      `make client-e2e` (automated browser cells) plus the manual
      checklists in docs/client-matrix.md (Apple, ExoPlayer, mpv);
      update the /caps profiles if any cell changed
- [ ] Tag `vX.Y.Z` pushed -> `release.yml` publishes binaries + SHA256SUMS +
      multi-arch image to ghcr.io
- [ ] Container smoke: `docker run` + HEALTHCHECK healthy
