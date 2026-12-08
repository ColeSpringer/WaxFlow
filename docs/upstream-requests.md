# Upstream requests

The standing list of things WaxFlow wants from the sibling Wax repos it
depends on.

## WaxLabel

### A stray ID3v2 tag ahead of a WAV, AIFF, Matroska, MP4 or ASF file makes it unreadable

`mid3v2`, and the bare mutagen ID3 API (`ID3()`, then `.save(path)`),
prepend an ID3v2 tag of a true size to any file. waxlabel then identifies no
stream behind it and reads none of the file's own tags. Files in
`oracletest/testdata/real`: `stray-id3.wav`, `stray-id3-rf64.wav`,
`stray-id3.aiff`, `stray-id3.aifc`, `stray-id3.mka`, `stray-id3.webm`,
`stray-id3.m4a`, `stray-id3-frag.m4a`, `stray-id3.wma`,
`stray-id3-asftags.wma`.

Wanted: these containers read behind a leading ID3v2 tag as FLAC and Ogg
already are, the stream's own tags canonical and the stray tag a legacy
family; for MP4, chunk offsets counted from the end of the tag.

### USLT lyrics keep their terminator

mutagen (Picard, beets, `mid3v2`) ends every USLT text with its encoding's
terminator, and `internal/id3/decode.go` `decodeLangText` keeps it:
`oracletest/testdata/real/uslt-*.mp3` read `la la\nline two\x00`.

Wanted: one trailing terminator dropped from the USLT text, as COMM already
reads.

### FLAC whose STREAMINFO a pipe left unfinished

FLAC written to a pipe (`ffmpeg -f flac pipe:1`, `flac -c` from stdin)
states a total of 0, and waxlabel states no length
(`flac-pipe-total0.flac`, `flac-raw-stdin-total0.flac`); from a piped WAV,
flac stores 1073741823 samples and waxlabel states them
(`flac-wavpipe-overstated.flac`, where 22050 play). Files in
`oracletest/testdata/real`.

Wanted: for a total of 0, the length the last frame gives; for frames that
end short of the stated total, what they hold.

### A fragmented MP4 has no length

waxlabel takes the media header's duration and counts no fragment, so every
fragmented movie ffmpeg writes has no length, a hybrid has its sample
table's alone, and an ismv's all-ones duration saturates. Files in
`container/mp4/testdata`: `frag-aac.m4a`, `frag-aac-delaymoov.mp4`,
`frag300-aac.m4a`, `frag-mp3.mp4`, `frag-opus.mp4`, `hybrid-aac.m4a`,
`frag-aac.ismv`.

Wanted: an all-ones header duration read as unknown; a fragmented movie's
length from the edit list's segment duration where it states one, else a
sidx's sum, else the sample table plus every fragment's stated durations,
less the edit list's media time.

### ffmpeg's Matroska files warn of conflicting ENCODER values

ffmpeg stamps ENCODER at segment scope and at track scope in every Matroska
and WebM file, and waxlabel warns `conflicting-families` on each, naming the
key in the message only.

Wanted: no conflict over transcoder stamps, and Keys set on every
`conflicting-families` warning.

### An MP3 Info frame stating less than 529 samples of padding reads 529 samples long

ffmpeg's MP3 muxer writes an Info frame of delay 0 and padding 0 for packets
that carry no trims: libshine encodes, `-c:a copy` into .mp3, `-ss`/`-t`
stream-copy cuts. waxlabel takes the frames less the delay and padding as
written; ffmpeg plays the frames less delay + 529 at the head and
max(padding − 529, 0) at the tail. Files in `oracletest/testdata/real`,
each read 529 samples long: `mp3-info-shine.mp3`, `mp3-info-copy-of-pipe.mp3`,
`mp3-info-copy-of-pipe-22050.mp3`, `mp3-info-copy-from-mp4.mp3`,
`mp3-info-cut-copy.mp3`.

Wanted: delay + 529 off the head and max(padding − 529, 0) off the tail for
every stream with a LAME, Lavc or Lavf extension, joined streams included.

### Matroska length is the Info Duration as written

waxlabel states the segment's Duration and reads no CodecDelay or
DiscardPadding; ffmpeg writes a CodecDelay for Opus, MP3 and AAC, starts the
blocks at a negative timestamp, ends them with DiscardPadding, and to a pipe
writes no Duration. Files in `oracletest/testdata/real`:
`mka-length-opus.webm` reads 508 ms for 500, `mka-length-opus-native.mka`
504 for 497.5, `mka-length-vorbis.webm` 503 for 500.7, `mka-length-mp3.mka`
525 for 500, `mka-length-aac.mka` 523 for 510.8, `mka-length-opus-pipe.webm`
none for 500.

Wanted: the presented length: the last block's timestamp plus its duration
less its DiscardPadding, with the CodecDelay taken off; a file with no
Duration measured from its tail.

### A file cut short states the length its header declares

A download cut short reads as long as its header says, where the whole units
present are what plays, and WavPack, Monkey's Audio and Musepack say nothing
of the cut. In `oracletest/testdata/real`: `cut-lame-at-frame.mp3`,
`cut-lame-in-frame.mp3` and `cut-vbr-at-frame.mp3` read 1 s for 20783
samples, `cut-faststart.m4a` 1 s for 26624, `cut.flac` 1.5 s for 32768,
`cut.wv` 3 s for 64000, `cut.ape` 3 s for 73728, `cut-sv7.mpc` 1.5 s for
44447; in `container/mpc/testdata/producers`: `sv8-trunc50.mpc` 2 s for
42143, `sv8-trunc93.mpc` 2 s for 84767.

Wanted: the length of the whole units present, with the head trim alone, and
`truncated-audio` in every format.

### A chained Ogg file's length is its first link's

waxlabel reads the first link of a chained Ogg file (its logical streams one
after another, as every Icecast rip and a `cat` of Ogg files is) and states
that link's length alone: `container/ogg/testdata/chained-vorbis.ogg` reads
8820 samples of 15435, `chained-opus.opus` 19200 of 33600,
`chained-flac.oga` 4000 of 6400.

Wanted: the links' lengths summed, each as it plays alone.
