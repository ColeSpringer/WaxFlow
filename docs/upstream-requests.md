# Upstream requests

The standing list of things WaxFlow wants from the sibling Wax repos it
depends on.

## WaxLabel

Files are in `oracletest/testdata/real`.

### A file cut short in a track box or a WMA codec past v2 misreads

Downloads cut short:

- `cut-gst-in-trak-cover.m4a`, an M4A from GStreamer's mp4mux (Rhythmbox,
  Sound Juicer, SoundConverter), whose tags and cover sit in the track's own
  udta behind its sound boxes, cut inside that cover, does not parse (`the
  file ends inside moov.trak.udta.meta.ilst.covr, before the sound track's
  boxes are whole`), though its sample table is whole and its 45137 samples
  play.
- `cut-wmapro.wma`, `cut-wmalossless.wma` and `cut-wmavoice.wma`, WMA Pro,
  Lossless and Voice from Windows' own encoders (Windows Media Player rips
  Pro and Lossless), cut where a packet starts, read the span their whole
  packets present: 32722, 10187 and 5760 samples where their whole frames
  play 24576, 8192 and 4800 (Windows; ffmpeg alike on Pro and Voice, and on
  Lossless a partial frame more that is not the source's audio). Cut
  elsewhere they read up to 8100 samples off.

Wanted: for MP4 the sample table read where only boxes the sound track does
not need are cut, its own udta included, and `truncated-audio`; for WMA Pro,
Lossless and Voice, as for v1 and v2, the samples of the frames the file
holds whole.

### A Matroska or WebM movie's audio reads the span of its timestamps

- `mkv-video-pcm.mkv` (ffmpeg, H.264 with PCM, as screen and capture
  recorders write it), `mkv-video-vorbis.mkv` (ffmpeg, H.264 with Vorbis)
  and `webm-video-ytdlp-vorbis.webm` (yt-dlp's merge of VP9 with Vorbis)
  read 22067, 45653 and 45653 samples where 22050, 45632 and 45632 play: the
  span of the blocks' millisecond timestamps, off by up to 21 samples.
- `mkv-append-opus.mkv` and `mkv-append-split-opus.mkv`, movies joined with
  mkvmerge's append (two 1 s movies; a 3 s movie split with `--split` and
  joined back), read 97704 and 151800 where 97560 and 144000 play: the span
  takes in the gaps the joins leave, and none of the DiscardPadding a joined
  part ends with.

Wanted: a movie's audio track as its frames hold it, as in a file with no
video: the samples of every block (PCM by its size, Vorbis by its packets'
block sizes), less CodecDelay and every DiscardPadding.

### A radio rip that opens mid-frame is refused

`rip-icecast-mp3.mp3`, `rip-icecast-aac.aac` and `rip-icecast-heaac.aac`,
curl recording an Icecast MP3, AAC and HE-AAC mount, start at whatever byte
the server sends first, as streamripper's single-file mode (`-a`) records
them too. They read `unsupported format: could not identify` where 77184,
72704 and 59392 samples play from their first whole frame.

Wanted: an MP3 or ADTS stream behind leading bytes read as one behind a
leading ID3v2 tag is: from the first frame another confirms, with
`leading-bytes`.
