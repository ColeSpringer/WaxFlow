# WMA Voice files whose last packet starts no superframe

Windows' encoder ends these with a packet whose superframe count is 0: its
spillover bits finish the superframe the packet before carried, and the rest
of it is padding. ffmpeg and Windows both decode them to the source length,
48000 and 66150 samples.

| File | Rate | Bit rate | Source frames | Bytes |
|---|---|---|---|---|
| `sine-16000-16k.wma` | 16000 | 16000 | 48000 | 10533 |
| `sine-22050-20k.wma` | 22050 | 20000 | 66150 | 14014 |

Made with ffmpeg 8.0.1 and Windows' own encoder, from Windows or over WSL
interop:

```sh
for c in 16000:16000 22050:20000; do
  IFS=: read rate bits <<< "$c"
  ffmpeg -v error -f lavfi -i sine=frequency=220:sample_rate=$rate:duration=3 \
    -af volume=0.5 -c:a pcm_s16le src.wav
  powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/wmfenc/wmfenc.ps1 \
    -In src.wav -Out sine-$rate-$((bits / 1000))k.wma -Rate $rate -Channels 1 \
    -BitRate $bits -Subtype '{0000000A-0000-0010-8000-00AA00389B71}'
  rm src.wav
done
```

A regeneration is not byte-identical: the encoder writes a fresh File ID
GUID each run.
