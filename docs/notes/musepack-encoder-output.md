# Musepack encoder output

ADR-0001 black-box analysis artifact for `codec/musepack`, `container/mpc` and the Musepack encode fixtures. It records what the two Musepack encoders write, `mppenc` 1.16 (SV7) and `mpcenc` r475 (SV8), and what `mpccut` writes. All of it was learned from their output only: the built binaries (`testdata/tools/mppenc-1.16/mppenc`, `testdata/tools/musepack-r475/mpcenc`), their own `--help` and `--longhelp` text, and the BSD tools (`mpcdecraw`, `mpccut`). The encoder sources (LGPL, Tier B) were not opened, extracted or searched for this note.

## Method

Inputs are 44.1 kHz stereo sines (440 Hz left, 660 Hz right) unless a rate is named, cut to an exact sample count by ffmpeg. The commands:

```
mk() { ffmpeg -v error -y -f lavfi -i sine=f=440:r=$1 -f lavfi -i sine=f=660:r=$1 \
  -filter_complex "[0][1]amerge=inputs=2,atrim=end_sample=$2" \
  -fflags +bitexact -flags:a +bitexact -c:a pcm_s16le $3; }       # known length, 44-byte header
# unknown length: the same, but `-c:a pcm_s16le -f wav pipe:1 > u.wav` (RIFF and data sizes 0xFFFFFFFF)
```

The four output modes, for either encoder (`E` is `mppenc --silent --overwrite` or `mpcenc --silent --overwrite`):

| Name | Command |
| --- | --- |
| file | `E in.wav x.mpc` |
| `>` | `E in.wav - > x.mpc` |
| pipe | `E in.wav - \| cat > x.mpc` |
| `1<>` | `: > x.mpc; E in.wav - 1<>x.mpc` |

Raw input is `ffmpeg ... -f s16le x.raw`, 44.1 kHz, 2 ch, 16 bit. Odd WAV sizes were made by patching the two size fields of the known-length file. Heavy runs were pinned to half the cores. `mpcdecraw in.mpc out.f32` prints `samples=` (what the header states) and `decoded_samples=` (what libmpcdec delivered).

Source length N is 3/2 s at each rate (32000: 48000, 37800: 56700, 44100: 66150, 48000: 72000) unless stated.

## SV7, mppenc 1.16

Header words (little-endian): offset 4 frame count, offset 20 the fifth word. In every output below bit 31 of that word (true gapless) is 1. The last-frame count is bits 20 to 30. Frames are 20-bit bit lengths in 32-bit little-endian words read from the high bit, starting at bit 8 of the word at offset 24. Walking those lengths for the header's frame count lands on the end-of-stream fields described in fact 4 in every output measured (more than 1,200 files).

### 1. Header with a known length

Input `mk 44100 66150 c.wav` (RIFF and data sizes correct). The four output modes write byte-identical files (18544 bytes, `cmp` equal). The header:

```
4d 50 2b 07  3a 00 00 00  00 00 a0 5c  00 00 00 00  00 00 00 00  00 00 68 9e
MP+ v7       frames=58                                            word5=0x9e680000
```

Word 5 is 0x9e680000: gapless 1, last-frame count 0x1e6 = 486 = 66150 - 57*1152. Reading the WAV from stdin (`cat c.wav | E - x.mpc`, also with `-` as output, piped) writes the same header.

`1<>` on a non-empty file does not truncate: a 40000-byte file of `Z` bytes stays 40000 bytes, the stream is written from offset 0 and the old `Z` bytes follow it.

### 2. Header with an unknown length

Input: the WAV with both sizes 0xFFFFFFFF, the same samples. Frame count / last-frame count read from the header:

| Rate | N | file | `>` | pipe | `1<>` |
| --- | --- | --- | --- | --- | --- |
| 32000 | 48000 | 42 / 768 | 42 / 1152 | 1000000000 / 1152 | 42 / 768 |
| 37800 | 56700 | 50 / 252 | 50 / 1152 | 1181250000 / 1152 | 50 / 252 |
| 44100 | 66150 | 58 / 486 | 58 / 1152 | 1378125000 / 1152 | 58 / 486 |
| 48000 | 72000 | 63 / 576 | 63 / 1152 | 1500000000 / 1152 | 63 / 576 |

- file and `1<>` end with the same header as a known-length input.
- `>`: the frame count is patched; the last-frame count stays at the placeholder 1152 (word 5 = 0xc8080000). `cmp` against the file output differs in exactly offsets 22 and 23.
- pipe: nothing is patched. The placeholder frame count is 31250 times the sample rate at all four rates (1000000000 / 32000 = 1181250000 / 37800 = 1378125000 / 44100 = 1500000000 / 48000 = 31250). The last-frame count is 1152. Everything after offset 24 is byte-identical to the file output; the 11-bit count at the end of the stream (fact 4) holds the true value (486 for 44.1 kHz).
- Input read from stdin (`cat u.wav | E - x.mpc`) behaves the same.

Other WAV size fields, 44.1 kHz, 66150 samples present, all four modes:

| Declared sizes | Result |
| --- | --- |
| RIFF 0, data 0 | as 0xFFFFFFFF: samples read to end of file, same four header shapes |
| RIFF 36, data 0 | same |
| data = 4N+1, 4N+2, 4N+3 (bytes present) | as 0xFFFFFFFF; 66150 sample frames encoded, the partial one dropped |
| data = 4N-2 (bytes present) | as 0xFFFFFFFF; 66149 sample frames encoded (file: 58 / 485) |
| data = 120000 (30000 frames), 66150 present | length taken as 30000: all four modes write 27 / 48, pipe included |
| data = 4N+4000, file shorter | length taken as declared: pipe writes 59 / 334 (declared 67150); file and `1<>` patch to 58 / 486; `>` writes 58 / 334 |
| a `LIST` chunk after `data`, sizes correct | ignored; all four modes 58 / 486 |

So a data size that is a whole number of sample frames is trusted for the header; zero, 0xFFFFFFFF and a size that is not a whole number of sample frames count as unknown.

### 3. Raw PCM

Input `x.raw` (66150 sample frames, 264600 bytes), or `x.cdr` (same bytes, same result):

| Mode | frames / last-frame |
| --- | --- |
| file | 58 / 486 |
| `>` | 58 / 1152 |
| pipe | 3307500 / 1152 |
| `1<>` | 58 / 486 |

The raw placeholder is 3307500 = 75 * 44100, not the WAV placeholder (1378125000). Two extra bytes at the end of the raw file are dropped (the same four results). `-` as input with raw bytes on stdin is refused (`'RIFF' not found in WAVE header`).

### 4. What follows the last frame

After the last frame the stream holds the 11-bit last-frame count (the same value as the header field, MSB first, in the same bit stream, directly after the last frame's bits), then, for some counts, one more frame, then zero bits to the end of a 32-bit word. Inputs of 57*1152 + c samples at 44.1 kHz (58 header frames), c from the list; the file length is a whole number of words in all of them:

| c | Header last | Count read after frame 58 | Further frame | Zero pad bits after | File size |
| --- | --- | --- | --- | --- | --- |
| 1 | 1 | 1 | none | 26 | 17808 |
| 300 | 300 | 300 | none | 16 | 17668 |
| 486 | 486 | 486 | none | 30 | 18544 |
| 671 | 671 | 671 | none | 20 | 17956 |
| 672 | 672 | 672 | yes, length field 928 | 23 | 18172 |
| 1000 | 1000 | 1000 | yes, length field 5794 | 27 | 18160 |
| 1151 | 1151 | 1151 | yes, length field 9973 | 8 | 18428 |
| 1152 | 1152 | 1152 | yes, length field 10190 | 15 | 18456 |

A sweep of c = 1 to 1152 with 3-frame inputs (2*1152 + c samples, 1152 files; the same sines as plain 44-byte-header WAVs): the header frame count is 3 in all of them, the header last-frame count equals c in all of them, the count at the end equals the header value in all of them, and a further frame follows exactly when c is 672 or more (481 files) and in none below (671 files). The further frame is a normal 20-bit length plus that many bits. After the count (or the further frame) every remaining bit up to the word end is 0 in all 1152 files.

The count and the further frame can end exactly on a word end. In all 31 such files of the sweep a whole extra word of zero bytes (`00 00 00 00`) follows, and nothing otherwise (words after: 1 in those 31, 0 in the other 1121). Examples (`mk 44100 N w.wav`, `E w.wav w.mpc`):

- c = 21, N = 2325: the count ends on the word end, file size 2808, last 16 bytes `55 86 5a 55 3f 57 55 55 15 f8 3f ff 00 00 00 00`.
- c = 709, N = 3013: the further frame (length field 822) ends on the word end, file size 3772, last 16 bytes `fc f3 cf 3f f3 cf 3f ff cf 3f ff fc 00 00 00 00`.
- Other c where the count ends on a word end: 41, 64, 112, 207, 232, 465, 469, 493, 549, 571, 626, 638, 640. Where the further frame does: 709, 751, 773, 790, 835, 866, 886, 914, 934, 948, 975, 991, 1026, 1051, 1095, 1123, 1131.

The stream after the header is the same in all four modes and for unknown-length inputs (`cmp` of file against pipe, c = 1000, unknown length: 6 bytes differ, all in the header).

### 5. Tags

`--artist X` adds an 80-byte APEv2 tag (header record, one item `Artist` = `X`, footer; 32 + 16 + 32 bytes). Input `mk 44100 66150 k.wav`:

| Mode | Where the tag lands | Header last-frame count |
| --- | --- | --- |
| file | at offset 18544, right after the stream; file 18624 bytes | 486 |
| pipe | the same (offset 18544) | 486 |
| `1<>` | the same | 486 |
| `>` | at offset 22; file stays 18544 bytes | 1284, gapless bit 0 |

With `>` the 80 tag bytes replace bytes 22 to 101 of the plain output: the last two header bytes and the first 78 bytes after the header. Offsets 22 and 23 are `41 50` (`AP`), so word 5 reads 0x50410000: gapless 0, last-frame count 0x504 = 1284. A longer tag does the same (110 bytes at offset 22 for `--artist LongerArtistName --title T`, 85 at 22 for `--tag Comment=hello`; file size unchanged). At 32000 Hz and with raw input it is also offset 22. `mpcdecraw` refuses these files ("not a Musepack stream libmpcdec accepts"). With the unknown-length input the tag lands in the same places in all four modes; file and `1<>` keep 58 / 486, pipe keeps 1378125000 / 1152, and `>` is damaged the same way.

### 6. What libmpcdec plays (SV7)

Known-length input, every mode, and every `c` of fact 4: `samples=` and `decoded_samples=` both equal the source length N.

Unknown-length input, `samples= / decoded_samples=`:

| Rate | N | file | `>` | pipe | `1<>` |
| --- | --- | --- | --- | --- | --- |
| 32000 | 48000 | 48000 / 48000 | 48384 / 48000 | 1152000000000 / 47903, error | 48000 / 48000 |
| 37800 | 56700 | 56700 / 56700 | 57600 / 56700 | 1360800000000 / 57119, error | 56700 / 56700 |
| 44100 | 66150 | 66150 / 66150 | 66816 / 66150 | 1587600000000 / 66335, error | 66150 / 66150 |
| 48000 | 72000 | 72000 / 72000 | 72576 / 72000 | 1728000000000 / 72095, error | 72000 / 72000 |

- `>`: `samples=` is 1152 times the patched frame count; `decoded_samples=` is N.
- pipe: `status=error`. `decoded_samples` is 1152 * F - 481 with F the frame count the same input gets in file mode (42, 50, 58, 63). It does not follow the stream-end count.
- Raw input: file 66150 / 66150, `>` 66816 / 66150, pipe 3810240000 / 66335 error, `1<>` 66150 / 66150.
- WAV sizes 0, 4N+1, 4N+2, 4N+3: as the 0xFFFFFFFF 44.1 kHz row. data = 4N-2: 66149 / 66149 in file and `1<>`, 66816 / 66149 in `>`, 66335 in pipe (error). data = 4N+4000 (file short): file and `1<>` 66150 / 66150, `>` 65998 / 66150, pipe 67150 / 66335 (error).
- Tagged `>` files: refused (fact 5).

## SV8, mpcenc r475

An SV8 file is `MPCK` then packets: a two-letter key, a size varlen that counts the key and the size field themselves, then the payload. Packet order for a known-length input: `SH`, `RG`, `EI`, `SO`, `AP`..., `ST`, `SE`. The `SO` payload is 5 bytes: the offset to the `ST` packet counted from the `SO` packet's own start, as a varlen, padded with zero bytes (e.g. `81 83 43 00 00` = 16835, and 39 + 16835 = 16874 = the `ST` offset). Default settings write one `AP` packet for these short inputs; `--num_frames 0` writes one frame per packet.

### 7. Unknown length

Input: the 0xFFFFFFFF WAV at each rate, and the raw file.

- file, `>` and `1<>` outputs are byte-identical to each other (`cmp`) and carry the true count in `SH`, a seek table and one `SE`. The `SH` is 16 bytes there (payload 13: CRC, version 8, count varlen, silence varlen, two bytes, then two zero bytes at the end of the payload). A known-length input gives a 14-byte `SH` and the same packets otherwise.
- pipe differs as follows.

Sample count in the first `SH` of the pipe output (a 5-byte varlen, always 5 bytes):

| Input | Count in the pipe `SH` | `SH` size |
| --- | --- | --- |
| WAV 32000 | 948764672 (bytes `83 c4 b4 80 00`) | 16 |
| WAV 37800 | 3590334464 | 16 |
| WAV 44100 | 2757067776 (bytes `8a a2 d6 88 00`) | 16 |
| WAV 48000 | 1423147008 | 16 |
| raw 44100 | 3810240000 | 16 |

The same value in every run and for different audio (44.1 kHz: the sines and white noise). Measured fit: the WAV count is (rate * 36000000) mod 2^32 at all four rates (36000000 = 31250 * 1152, so it is SV7's placeholder frame count times 1152 before the wrap). The raw count is 44100 * 86400 = 3810240000 (= 3307500 * 1152). WAV sizes 0 and 4N+2 give the same pipe count as 0xFFFFFFFF (44.1 kHz); a data size that is whole frames, declared larger than present, gives the declared sample count (67150) in a 14-byte `SH`. Piped in and out, such a WAV (34860 frames present, 44860 declared) gives a first `SH` of 44860, the same tail as below with a second `SH` behind `SE` stating 34860, and libmpcdec decodes 35231 and ends in an error.

The pipe output's packets after the audio:

```
AP ... (same bytes as the file output)
00                        one byte that belongs to no packet
53 54 06 01 10 00         ST (payload 01 10 00)
53 45 03                  SE
53 48 10 <13 bytes>       a second SH, byte-identical to the SH the file output has
```

- The first `SH` is the placeholder; its `SO` payload is `00 00 00 00 00` (no offset).
- The stray `00` sits between the last `AP` packet and the `ST` packet; present at all four rates and raw (the `AP` packet ends at 13603 / 15655 / 16874 / 16874 / 16874 and the `ST` starts one byte later; the pipe file is 17 bytes longer than the file output in every case: 13629, 15681, 16900, 16900, 16900).
- The second `SH` states the true count: 48000, 56700, 66150, 72000, 66150 (raw), with the same CRC and the two trailing zero bytes as the file output's `SH`.
- The `ST` payload differs from the file output's. Default packets: file `01 12 f0`, pipe `01 10 00` (both 6-byte packets). `--num_frames 0` (58 packets): both start with the entry count byte `1d`; file `1d 12 f8 d7 9c a7 c0 02 08 30 18 80 fc ...` (52-byte packet), pipe `1d 10 00 08 00 40 02 00 10 00 80 04 ...` (51-byte packet). `--num_frames 2` (4 packets): file `02 12 fc 93 60` (8-byte packet), pipe `02 10 00 00` (7-byte packet). The file output's `SO` payloads are `81 87 47 00 00` (17351) and `81 83 6c 00 00` (16876) there, and 39 plus the value is the `ST` offset (17390, 16915); the pipe `SO` stays zero.
- Nothing else differs: `RG`, `EI` and all `AP` bytes are identical in all four modes. A `cmp` of file against pipe at 44.1 kHz lists 24 differing bytes: 12 in the first `SH` (CRC and count), 3 in the `SO` payload, and 9 from offset 16874 on.

A tag (`--artist X`) is appended after the last packet (offset 16883 for file, `>`, `1<>`; offset 16900 for pipe, behind the second `SH`), with all four modes otherwise as above.

### 7b. Known length to a pipe

Input: the known-length WAV at 32000, 44100 and 48000 Hz, written with the pipe command.

- The `SH` states the true count and is byte-identical to the file output's (14 bytes). No second `SH` follows.
- As in fact 7's pipe output, the `SO` payload is `00 00 00 00 00`, one `00` byte that belongs to no packet sits between the last `AP` packet and the `ST` packet (at offset 16872 for 44.1 kHz), and the default packets' `ST` payload is `01 10 00` (file: `01 12 d0`). The pipe file is one byte longer than the file output at each rate (13611, 16882, 16882).
- A `cmp` of file against pipe at 44.1 kHz lists 12 differing bytes: 3 in the `SO` payload and 9 from offset 16872 on.
- libmpcdec: `samples=66150`, `decoded_samples=66150`, `status=ok`, and its output is identical to the file output's.

### 8. What libmpcdec plays (SV8)

`samples= / decoded_samples=`; file, `>`, `1<>` are identical:

| Input | file, `>`, `1<>` | pipe |
| --- | --- | --- |
| WAV 32000 | 48000 / 48000 | 948764672 / 49055, error |
| WAV 37800 | 56700 / 56700 | 3590334464 / 57119, error |
| WAV 44100 | 66150 / 66150 | 2757067776 / 66335, error |
| WAV 48000 | 72000 / 72000 | 1423147008 / 72095, error |
| raw 44100 | 66150 / 66150 | 3810240000 / 66335, error |

The pipe `decoded_samples` plus 481 is 49536, 57600, 66816, 72576 and 66816, which is 1152 times 43, 50, 58, 63 and 58; it is not the source length. libmpcdec reads the first `SH`; it did not take the count from the second one.

## mpccut

`mpccut [-s start_sample] [-e end_sample] in.mpc out.mpc`. It refuses an existing output file (`output file "x" already exists`) and `-e` below `-s` (`specified samples bounds out of stream bounds`). Input: `mpcenc --num_frames 0` of the 44.1 kHz, 66150-sample WAV (58 frames, one per `AP` packet, header count 66150). Decoded results below compared by `mpcdecraw` on the cut file.

### 9a. `-e N`

The `SH` count is N, the cut file holds ceil(N / 1152) `AP` packets (frames), and libmpcdec delivers min(N, 1152 * ceil(N / 1152) - 481) samples. Checked for 172 values of N (1 to 66149 in steps of 397 plus 1151, 1152, 1153, 2304, 66149): no exception.

| `-e` | `SH` count | `AP` packets | decoded_samples |
| --- | --- | --- | --- |
| 10000 | 10000 | 9 | 9887 |
| 11520 | 11520 | 10 | 11039 |
| 11521 | 11521 | 11 | 11521 |
| 20000 | 20000 | 18 | 20000 |
| 30000 | 30000 | 27 | 30000 |
| 66149 | 66149 | 58 | 66149 |

The cut file plays fewer samples than its header states when ceil(N/1152)*1152 - N is under 481 (N mod 1152 = 0 or at least 672). A direct encode of the same N writes ceil((N + 481) / 1152) frames (10000: 10 packets, plays 10000; 11520: 11; 11521: 11; 20000: 18). The samples that do play are bit-identical to the source decode's first samples (`maxdiff` 0.0 over 9887 and 11039 samples).

On the default packet size (64 frames per packet, one `AP` packet), `-e` keeps the one packet: `-e 10000`, `-e 11520`, `-e 30000` give counts 10000, 11520, 30000 and decoded_samples equal to the counts.

### 9b. `-s S`

Whole frames before S are dropped, the remainder of S goes into the stream header's beginning silence, and the `SH` count stays the original count less the dropped frames. libmpcdec delivers count minus beginning silence.

| `-s` | `SH` count | beg_silence | `AP` packets | decoded_samples |
| --- | --- | --- | --- | --- |
| 1 | 66150 | 1 | 58 | 66149 |
| 481 | 66150 | 481 | 58 | 65669 |
| 1000 | 66150 | 1000 | 58 | 65150 |
| 1152 | 64998 | 0 | 57 | 64998 |
| 1153 | 64998 | 1 | 57 | 64997 |
| 5000 | 61542 | 392 | 54 | 61150 |
| 11520 | 54630 | 0 | 48 | 54630 |

5000 = 4 * 1152 + 392. The delivered samples are bit-identical to the source decode from sample S (`maxdiff` 0.0 for `-s 1152` and `-s 5000`). With `-s 5000 -e 30000`: count 25392, beginning silence 392, 23 packets, 25000 samples delivered. On the default 64-frame packet `-s` drops nothing: `-s 1152`: count 66150, beg_silence 1152, 1 packet, 64998 delivered; `-s 5000`: count 66150, beg_silence 5000, 61150 delivered.
