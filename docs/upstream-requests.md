# Upstream requests

The standing list of things WaxFlow wants from the sibling Wax repos it
depends on.

## WaxLabel

Files are in `oracletest/testdata/real`.

### A file cut short still reads past its audio or warns as if whole

Downloads cut short:

- `cut-wma-wmf.wma`, WMA as Windows Media Foundation writes it (Windows
  Media Player rips), reads 114615 samples where its whole packets play
  61440 (ffmpeg) and 59392 (Windows): the length comes from the packets'
  send times, which Media Foundation schedules at the peak bit rate.
- `cut-in-cover.m4a`, an M4A with its moov at the end (ffmpeg's and
  fdkaac's default) cut inside the cover a tagger put there, does not parse
  (`atom "udta" declares 2883 bytes but only 1101 remain`), though its
  sample table is whole and the uncut file's 44100 samples play.
- `cut-flac-pipe-at-frame.flac`, `flac -c` reading a file (its header
  unfinished, its total the file's true 44100) stopped between frames,
  reads its 24576 samples with no warning, where `flac -d` reports the
  shortfall: any total in an unfinished header is taken as no claim, where
  only a piped WAV's size is none (a data size of all ones or near it:
  0xFFFFFFFF from ffmpeg, 0x7FFFFFFE from lame, 0x7FFFF000 from sox).
- `cut-oga-before-audio.oga`, Ogg FLAC cut before its first whole audio
  page, reads STREAMINFO's 22050 samples where none play.
- `cut-mp3-in-last-header.mp3` and `cut-adts-in-last-header.aac`, streams
  with no frame count cut inside their last frame's header, warn
  `trailing-bytes`.

Wanted: the whole units present with the head trim alone, and
`truncated-audio`: for ASF the span of the whole packets' presentation
times, for MP4 the sample table read where only boxes behind it are cut,
for FLAC an unfinished header's total a claim unless it is 0 or a piped
WAV's size.

### A Matroska or WebM file with video reads its audio track from timestamp 0

- `mkv-video-ytdlp.webm`, made as yt-dlp merges a video and an audio
  download (`ffmpeg -i v.webm -i a.webm -c copy`), has its Opus blocks
  shifted 7 ms by avoid_negative_ts and reads 48336 samples where 48000
  play.
- `mkv-video-h264-aac.mkv` (ffmpeg, H.264 and AAC) reads 45026 samples
  where its frames hold 45056, its blocks' millisecond timestamps rounding
  the end.

Wanted: the audio track's length as its frames hold it, from its first
block, less CodecDelay and DiscardPadding, as in a file with no video.

### A stream copy into Matroska conflicts over ENCODER

`ffmpeg -c copy` of a LAME MP3 (`mka-copy-lame.mka`) or an opusenc Opus
(`webm-copy-opusenc.webm`) into Matroska keeps the source's encoder at
track scope beside the Lavf stamp at segment scope, and reads two ENCODER
values with `conflicting-families`.

Wanted: no conflict between the segment's muxer stamp and a copied track's
own encoder.

### An MP3 whose Xing frame counts frames it does not hold reads them

- `mp3-xingmux.mp3`, from GStreamer's `lamemp3enc ! xingmux` (the MP3
  profile of GNOME's rippers), counts its own Xing frame and reads 47232
  samples where 46080 play.
- `mp3-mp3splt.mp3`, a piece mp3splt 2.6.2 cut from a LAME file, counts a
  frame past its own and reads 43596 where 42671 play (mp3splt 2.4.2 counts
  two).

Wanted: where the frames fall a frame or two short of a count whose byte
count is the file's, the frames held: the stated delay off the head, and
nothing off the tail, since a decoder never reaches the count that would
trim it.

### An MP4 whose gapless trims are in iTunSMPB alone reads every access unit

`m4a-itunsmpb-fdkaac.m4a`, fdkaac's default (qaac's too), has no edit list
and states its delay and padding in iTunSMPB; it reads 47104 samples where
44113 play (GStreamer; ffmpeg takes off the delay alone).

Wanted: with no edit list, iTunSMPB's delay and padding taken off.

### An implicit HE-AAC track MP4Box imports reads at its core rate

`m4a-mp4box-hev1.m4a` and `m4a-mp4box-hev2.m4a`, ADTS HE-AAC and
HE-AACv2 imported with `MP4Box -add` (media timescale 22050 and 24000, no
SBR or PS signalled), read 22050 Hz stereo and 24000 Hz mono where 44100 Hz
and 48000 Hz stereo play.

Wanted: the rate and channels a decoder plays, as for ffmpeg's copy of the
same streams (`m4a-copy-hev1.m4a`, `m4a-copy-hev2.m4a`).

### Opus in MP4 takes off its pre-skip twice or not at all

- `mp4-opus-gst-frag.mp4`, GStreamer's `opusenc ! mp4mux
  fragment-duration=1000`, has no edit list and states its first sample
  312 samples short, the pre-skip already gone; it reads 60096 samples
  where the 60408 its encoder was given play.
- `m4s-opus-hls.m4s`, ffmpeg's single-file fMP4 HLS of Opus, has an edit
  list from media time 0, and reads 60720 of those 60408, the 312-sample
  pre-skip as audio.

Wanted: the pre-skip off once: the larger of the edit's media time and the
pre-skip, and with no edit list the pre-skip less what the stated durations
already leave out.

### Ogg files liquidsoap writes read wrong

- `opus-liquidsoap.opus` (`output.file(%opus)` with `reopen_on_metadata`,
  and a rip of any liquidsoap Opus mount): each link ends with a page that
  holds no packet and states a granule one past the page before it, and
  each link reads one sample long, 13441 where 13440 play.
- `oga-liquidsoap.oga` (`output.file(%ogg(%flac))`): a link's last page
  claims more bytes than it holds and fails its CRC, the next link's first
  page starting inside it; the file reads 40572 samples where its links
  play 55700.
- `opus-liquidsoap-file.opus` (`output.file(%opus)`): the file opens with a
  link of no audio, its headers and a last page at granule 1, warns
  `no-audio`, and reads 34562 samples where 34560 play.

Wanted: a link's length bounded by what its packets hold, so a last page
that completes no packet adds nothing; a page that fails its CRC searched
past from just behind its capture pattern, its granule not counted; a link
with no audio passed over for the file's properties and tags, and
`no-audio` only where no link holds audio.

### Ogg FLAC whose STREAMINFO a pipe left unfinished warns truncated-audio

`oga-wavpipe-overstated.oga`, `flac --ogg -c` reading a piped WAV, states
1073741823 samples and warns `truncated-audio` on a whole file, which
native FLAC no longer does.

Wanted: in Ogg FLAC as in native FLAC, no total from a header with an
all-zero MD5 and a minimum frame size of 0 whose total is a piped WAV's
size, a data size of all ones or near it.

### A chained Ogg file rounds its links of other rates once

`chained-ezstream-rates.ogg`, an Icecast rip of ezstream passing Vorbis files
at 44.1, 48 and 32 kHz through, reads 132807 samples where its links,
converted to the first link's rate, play 132808: the links' durations are
added and rounded once.

Wanted: each link of another rate counted as the samples a conversion to the
first link's rate delivers for it, ceil(samples x first rate / its rate),
and those added up.
