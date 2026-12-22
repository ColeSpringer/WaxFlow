# Upstream requests

The standing list of things WaxFlow wants from the sibling Wax repos it
depends on.

## WaxLabel

### Reading the tags alone walks the audio

`Parse` measures every track, and a caller that wants only the tags, pictures,
chapters and lyrics waits for it. From an SSD, nothing cached:

- a 467 MB Matroska movie takes 11581 reads and 2.0 s, where 1.13.1 took 5961
  and 0.85 s; a 46 GB one takes 35 s by the 1.14.0 changelog;
- an hour of WMA from ffmpeg takes 19386 reads of 60 MB, where 1.13.1 took 6
  of 2 KB;
- an hour of ADTS, of MP3 with no Xing frame, as a radio rip is, or of Opus in
  Matroska is read whole, 55 MB.

Wanted: a `ParseOption` that leaves the audio unmeasured. The tags, families,
legacy content, pictures, chapters, lyrics and their warnings read as now, with
no cluster, packet or frame walked for a length alone, and `TotalSamples` and
`Duration` read 0.

### An encoder's settings are copied as if they were the work's

dBpoweramp writes the command line its encoder ran with into every FLAC it
makes, as `Encoder Settings=-compression-level-5 -verify`, and Picard names the
same field `ENCODERSETTINGS`. `waxlabel copy rip.flac song.mp3` leaves the FLAC's
`Encoder` behind and carries these onto the MP3, which then states a FLAC
encoder's settings as its own.

Wanted: `DescribesOwnAudio` true for `ENCODER SETTINGS` and `ENCODERSETTINGS`,
so a copy leaves them out as it does `ENCODER_OPTIONS`.
