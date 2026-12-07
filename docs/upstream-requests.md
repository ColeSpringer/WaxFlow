# Upstream requests

The standing list of things WaxFlow wants from the sibling Wax repos it
depends on.

## WaxLabel

### Nothing tells legacy content LegacyContent returns from what it does not

**What:** `HasOpaqueLegacyContent` is set for any legacy content the tags
do not show, including what `LegacyContent` returns (a stray ID3v2 tag's
pictures, chapters and lyrics, an APEv2 tag's covers). What `LegacyContent`
does not return (a binary APEv2 item that is no cover, a Lyrics3 block, an
ID3v2 frame no reader projects, a tag chained behind the legacy one, bytes
kept with it or that did not read) has no predicate of its own. Wanted: a
report of only the content no accessor returns, such as
`HasUncarriedLegacyContent`, or the kinds left out per legacy block.

**Why it matters here:** WaxFlow carries what `LegacyContent` returns, so a
source whose only legacy content is a stray cover still warns that
something may not survive, when everything did.

**Workaround WaxFlow runs on:** `cli/label` warns on
`HasOpaqueLegacyContent` with wording that names both what is carried and
what is not.

**The test that will notice the fix:** none fails; `cli/label`'s
`TestLegacyContentIsCarried` and `TestUncarriedLegacyContentWarns` pin the
carry and the warning.

### A headerless CBR MP3 with a file joined behind it is measured by its bytes

**What:** where an MP3's first frames carry no Xing, Info or VBRI header and
share one bitrate, the length is the bytes over that bitrate, so a file
joined behind them at the same bitrate is counted with its Info frame as
audio and its delay and padding untaken; behind frames of another bitrate
the frames are walked and the joined file's header is honoured. Wanted: the
joined file's header honoured either way.

**Why it matters here:** the two readers state different lengths for one
file; WaxFlow's is the samples a decode delivers.

**Workaround WaxFlow runs on:** none needed.

**The test that will notice the fix:** oracletest's
`TestWaxlabelAgreesRawStreamLength`, row "mp3, CBR file joined onto frames
with no header" (74.69 ms), which fails when the distance moves.

### An SV7 stream's length counts 1152 samples a frame, untrimmed

**What:** the duration is frames times 1152, for a counted header and for
one counted by a walk. libmpcdec r475 (`streaminfo_read_header_sv7`) takes
off 1152 minus the last frame's samples for a true-gapless stream and the
481-sample synthesis delay otherwise, and decodes exactly that. Wanted: the
same length.

**Why it matters here:** the engine's length is what a decode delivers, so
the readers lie apart by up to a frame on SV7 files (452 samples on
`container/mpc/testdata/gapless-sv7.mpc`, 180 on a 3 s mppenc 1.16 file).

**Workaround WaxFlow runs on:** none needed; a named deficit.

**The test that will notice the fix:** oracletest's
`TestUncountedMusepackSV7`.
