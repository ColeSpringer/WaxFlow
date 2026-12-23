# Upstream requests

The standing list of things WaxFlow wants from the sibling Wax repos it
depends on.

## WaxLabel

### An ID3v1 tag `id3v2` wrote is taken for no tag

`id3v2 -t "Café Zoë – “Live”" song.mp3` (0.1.12, the version Debian and Ubuntu
package) keeps the low bits of each character in the ID3v1 title, so a dash, a
curly quote and the Cyrillic capitals А to П leave a control byte there, and it
stores a year as typed (`-y "c. 1950"` as `c. 1`). `LooksLikeID3v1` refuses both:

- the song warns `trailing-bytes`, "128 byte(s) after the MPEG stream belong to
  no tag", and the tag is not listed;
- three chapters tagged so and joined read 6 s of their 21, in MP3 and in ADTS:
  the first tag ends the stream, and the two chapters behind it, 246,144 bytes of
  the MP3, are trailing bytes.

Wanted: 128 bytes that open with `TAG` are an ID3v1 tag, whatever their text and
year hold, where the stream's frames end right in front of them at the end of the
file, and where a frame or another tag opens right behind them between joined
streams.

### An APEv2 tag between joined files is read as the whole file's

mp3gain leaves an APEv2 tag behind every file it levels, and kid3 and mutagen
write a title there when asked to. Joined, three such chapters read whole, and:

- `Families` lists the values of the first chapter's tag beside the last one's,
  with nothing to tell which is which, so a caller that takes a legacy value the
  ID3v2 tag lacks gets the title "Chapter 1; Chapter 3";
- the file warns `trailing-bytes`, "242202 byte(s) after an APE tag are audio the
  stream goes on with", and `duplicate-tag-block`, though nothing is lost.

Wanted: an APE tag the audio goes on behind is a tag between joined streams, as
an ID3 one there is: in no family and no legacy content, told by the warning
those have.
