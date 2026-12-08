#!/usr/bin/env bash
# How each file here was made: real producers' output, read by
# oracletest/realfiles_test.go. Made with ffmpeg 8.0.1 (Lavf62.3.100,
# Lavc62.11.100), flac 1.5.0, mutagen 1.47.0, mppenc 1.16 and Monkey's Audio
# 13.45 (testdata/tools); other versions write other bytes. Run in an empty
# directory: it rebuilds every file under its name here.
set -euo pipefail
q="-v error -y"
mut="uvx --from mutagen==1.47.0"
tools=$(cd "$(dirname "$0")/../../../testdata/tools" && pwd)
sig="-f lavfi -i sine=frequency=440:duration=1:sample_rate=44100"
half="-f lavfi -i sine=f=440:r=44100:d=0.5"
short="-f lavfi -i sine=f=440:r=44100:d=0.2"

# MP3 whose Info frame states less than 529 samples of padding: ffmpeg's
# muxer writes 0/0 for packets that carry no trims (shine, stream copies).
ffmpeg $q $sig -c:a libshine -b:a 64k -ac 1 mp3-info-shine.mp3
ffmpeg $q $sig -c:a libmp3lame -b:a 64k -f mp3 pipe:1 | ffmpeg $q -f mp3 -i pipe:0 -c:a copy mp3-info-copy-of-pipe.mp3
ffmpeg $q -f lavfi -i sine=frequency=440:duration=1:sample_rate=22050 -c:a libmp3lame -b:a 32k -f mp3 pipe:1 |
	ffmpeg $q -f mp3 -i pipe:0 -c:a copy mp3-info-copy-of-pipe-22050.mp3
ffmpeg $q $sig -c:a libmp3lame -b:a 64k copy-src.mp4 && ffmpeg $q -i copy-src.mp4 -c:a copy mp3-info-copy-from-mp4.mp3
ffmpeg $q $sig -c:a libmp3lame -b:a 64k lame.mp3 && ffmpeg $q -ss 0.3 -t 0.5 -i lame.mp3 -c copy mp3-info-cut-copy.mp3

# USLT written by mutagen, which ends the text with its encoding's terminator.
ffmpeg $q $sig -c:a libmp3lame -b:a 32k -ac 1 uslt-base.mp3
cat > uslt.py <<'EOF'
import shutil, sys
from mutagen.id3 import ID3, USLT, COMM
for name, enc, v in (("uslt-utf8-v24.mp3", 3, 4), ("uslt-utf16-v23.mp3", 1, 3), ("uslt-latin1-v24.mp3", 0, 4)):
    shutil.copy(sys.argv[1], name)
    t = ID3(name)
    t.add(USLT(encoding=enc, lang="eng", desc="", text="la la\nline two"))
    t.add(COMM(encoding=enc, lang="eng", desc="", text=["plain comment"]))
    t.save(name, v2_version=v)
EOF
$mut python -I uslt.py uslt-base.mp3
cp uslt-base.mp3 uslt-mid3v2.mp3 && $mut mid3v2 --USLT ":la la:eng" uslt-mid3v2.mp3

# Files cut short, as an interrupted download leaves them.
head -c 4222 lame.mp3 > cut-lame-at-frame.mp3 # the first 20 of 41 frames
head -c 4272 lame.mp3 > cut-lame-in-frame.mp3 # and 50 bytes of the next
ffmpeg $q $sig -c:a libmp3lame -q:a 5 vbr.mp3 && head -c 2724 vbr.mp3 > cut-vbr-at-frame.mp3
ffmpeg $q $sig -c:a aac -b:a 64k -movflags +faststart fs.m4a && head -c 6289 fs.m4a > cut-faststart.m4a
ffmpeg $q -f lavfi -i sine=f=440:r=44100:d=1.5 -ac 2 s44.wav
ffmpeg $q -f lavfi -i sine=f=440:r=32000:d=3 -ac 1 m32.wav
flac -s -f -o cut-src.flac s44.wav && head -c 19487 cut-src.flac > cut.flac
ffmpeg $q -i m32.wav -c:a wavpack cut-src.wv && head -c 31609 cut-src.wv > cut.wv
"$tools/mac-13.45/mac" m32.wav cut-src.ape -c2000 && head -c 25795 cut-src.ape > cut.ape
"$tools/mppenc-1.16/mppenc" --silent s44.wav cut-src.mpc && head -c 6440 cut-src.mpc > cut-sv7.mpc

# A stray ID3v2 tag prepended by mid3v2, as on any file it is pointed at.
ffmpeg $q $sig -c:a aac -b:a 64k stray-id3.m4a
ffmpeg $q $sig -c:a aac -b:a 64k -movflags frag_keyframe+empty_moov stray-id3-frag.m4a
ffmpeg $q $short -c:a pcm_s16le stray-id3.wav
ffmpeg $q $short -c:a pcm_s16le -rf64 always stray-id3-rf64.wav
ffmpeg $q $short -c:a pcm_s16be stray-id3.aiff
ffmpeg $q $short -c:a pcm_s16le -f aiff stray-id3.aifc
ffmpeg $q $short -c:a flac stray-id3.mka
ffmpeg $q $short -c:a libopus stray-id3.webm
wma="-f lavfi -i anoisesrc=seed=3:a=0.3:r=44100:d=2.5 -ac 2 -c:a wmav2 -b:a 32k"
ffmpeg $q $wma stray-id3.wma
ffmpeg $q $wma stray-id3-asftags.wma
$mut python -I - stray-id3-asftags.wma <<'EOF'
import sys, mutagen
f = mutagen.File(sys.argv[1])
f["Title"], f["Author"], f["WM/AlbumTitle"] = ["T asf"], ["A asf"], ["Alb"]
f.save()
EOF
for f in stray-id3.m4a stray-id3-frag.m4a stray-id3.wav stray-id3-rf64.wav stray-id3.aiff stray-id3.aifc \
	stray-id3.mka stray-id3.webm stray-id3.wma; do
	$mut mid3v2 -t Title -a Artist "$f"
done
$mut mid3v2 -t "T id3" -a "A id3" stray-id3-asftags.wma

# FLAC whose STREAMINFO an encoder writing to a pipe could not finish.
ffmpeg $q $half -ac 2 -c:a flac -f flac pipe:1 > flac-pipe-total0.flac
ffmpeg $q $half -ac 2 -f s16le pipe:1 |
	flac -s --force-raw-format --endian=little --sign=signed --channels=2 --bps=16 --sample-rate=44100 -c - > flac-raw-stdin-total0.flac
ffmpeg $q $half -ac 2 -f wav pipe:1 | flac -s -c - > flac-wavpipe-overstated.flac

# Matroska and WebM as ffmpeg writes them: CodecDelay, negative timestamps,
# DiscardPadding, and to a pipe no Duration.
ffmpeg $q $half -ac 2 -c:a libopus mka-length-opus.webm
ffmpeg $q $half -ac 2 -c:a opus -strict -2 mka-length-opus-native.mka
ffmpeg $q $half -ac 2 -c:a libvorbis mka-length-vorbis.webm
ffmpeg $q $half -ac 2 -c:a libmp3lame mka-length-mp3.mka
ffmpeg $q $half -ac 2 -c:a aac mka-length-aac.mka
ffmpeg $q $half -ac 2 -c:a libopus -f webm pipe:1 > mka-length-opus-pipe.webm

rm -f copy-src.mp4 lame.mp3 vbr.mp3 fs.m4a uslt.py uslt-base.mp3 s44.wav m32.wav cut-src.*
