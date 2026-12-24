# Upstream requests

The standing list of things WaxFlow wants from the sibling Wax repos it
depends on.

## WaxLabel

### An ID3v1 tag `id3v2` wrote is taken for no tag

`id3v2` (0.1.12, the version Debian and Ubuntu package) keeps only the low bits of
each character in the ID3v1 title, so a dash, a curly quote or one of the Cyrillic
capitals А to П leaves a control byte there, and `LooksLikeID3v1` refuses the tag.

Three whole chapters of 60 s that it titled "Глава 1" to "Глава 3", joined, read 60 s
of their 180: the first chapter's tag ends the stream, and the two chapters behind it
are `trailing-bytes`. WaxBin takes its length from there and shows a third of the book.

Wanted: 128 bytes that open with `TAG` are an ID3v1 tag, whatever their text holds,
where the stream's frames end right in front of them and a frame or another tag opens
right behind them.
