#!/usr/bin/env bash
# How each file here was made: real producers' output, read by
# oracletest/realfiles_test.go and realasks_test.go. Made with ffmpeg 8.0.1
# (Lavf62.3.100, Lavc62.11.100), flac 1.5.0, mutagen 1.47.0, mppenc 1.16 and
# Monkey's Audio 13.45 (testdata/tools), and, in the Docker images
# waxflow-sweep:26.04 and waxflow-gpac:24.04, lame 3.101, opus-tools 0.2
# (libopus 1.6.1), fdkaac 1.0.0, GStreamer 1.28.2, liquidsoap 2.4.0, mkvmerge
# 97.0, Icecast 2.5 with curl, MP4Box (GPAC 2.2.1) and, from an ubuntu:24.04
# container, mp3splt 2.6.2; the WMA files need Windows' own encoders
# (scripts/wmfenc). Other versions write other bytes, and a rip other timing.
# Run in an empty directory: it rebuilds every file under its name here.
set -euo pipefail
q="-v error -y"
mut="uvx --from mutagen==1.47.0"
tools=$(cd "$(dirname "$0")/../../../testdata/tools" && pwd)
repo=$(cd "$(dirname "$0")/../../.." && pwd)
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

# Docker producers, as the current user on the mounted directory.
sweep() { docker run --rm -u "$(id -u):$(id -g)" -v "$PWD":/w -w /w -e HOME=/tmp waxflow-sweep:26.04 "$@"; }
gpac() { docker run --rm -u "$(id -u):$(id -g)" -v "$PWD":/w -w /w waxflow-gpac:24.04 "$@"; }
vid="-f lavfi -i testsrc2=s=64x36:r=10:d=1"
s44="-f lavfi -i sine=f=440:r=44100:d=1"

# Video files: ffmpeg's -c copy merge as yt-dlp does it (the audio blocks
# shift by the Opus pre-skip), and H.264 with AAC.
ffmpeg $q $vid -c:v libvpx-vp9 -b:v 20k -deadline realtime -cpu-used 8 yt-v.webm
ffmpeg $q -f lavfi -i sine=f=440:r=48000:d=1 -c:a libopus -b:a 16k yt-a.webm
ffmpeg $q -i yt-v.webm -i yt-a.webm -map 0:v -map 1:a -c copy mkv-video-ytdlp.webm
ffmpeg $q $vid $s44 -c:v libx264 -preset ultrafast -b:v 20k -c:a aac -b:a 24k mkv-video-h264-aac.mkv

# Stream copies of an encoder's output carry two ENCODER values: the muxer's
# and the encoder's own.
ffmpeg $q -f lavfi -i sine=f=440:r=44100:d=0.5 -ac 2 cp-src.wav
ffmpeg $q -f lavfi -i sine=f=440:r=48000:d=0.5 -ac 2 cp-src48.wav
sweep lame --quiet -b 128 cp-src.wav cp.mp3 && ffmpeg $q -i cp.mp3 -c copy mka-copy-lame.mka
sweep opusenc --quiet --bitrate 24 cp-src48.wav cp.opus && ffmpeg $q -i cp.opus -c copy webm-copy-opusenc.webm

# MP3 whose Xing frame GStreamer's xingmux writes, and a piece mp3splt 2.6.2
# splits from a LAME file (the 26.04 build aborts: 24.04's is used).
ffmpeg $q $sig -ac 2 -c:a pcm_s16le gst-src.wav
sweep gst-launch-1.0 -q filesrc location=gst-src.wav ! wavparse ! audioconvert ! lamemp3enc target=bitrate bitrate=128 cbr=true ! xingmux ! filesink location=mp3-xingmux.mp3
ffmpeg $q -f lavfi -i sine=f=440:r=44100:d=3 -ac 2 -c:a pcm_s16le splt-src.wav
sweep lame --quiet -b 128 splt-src.wav splt-src.mp3
docker run --rm -v "$PWD":/w -w /w ubuntu:24.04 sh -c "apt-get update -qq >/dev/null 2>&1 && apt-get install -y -qq mp3splt >/dev/null 2>&1 &&
	mkdir splt && mp3splt -q -d splt -o @n splt-src.mp3 0.00 0.01 0.02 EOF && chown -R $(id -u):$(id -g) splt"
cp splt/2.mp3 mp3-mp3splt.mp3

# fdkaac writes iTunSMPB and no edit list; 44113 samples play.
ffmpeg $q -f lavfi -i sine=f=440:r=44100:d=1.0003 -ac 2 -c:a pcm_s16le fdk-src.wav
sweep fdkaac -S -p 2 -b 64 -o m4a-itunsmpb-fdkaac.m4a fdk-src.wav

# HE-AAC ADTS cut to its first 24 frames: MP4Box writes the core rate in the
# sample entry, ffmpeg's copy the playing one.
for v in 1 2; do
	python3 -I - "$repo/codec/aac/testdata/fdk_he_v$v.aac" he$v.aac <<'EOF'
import sys
d = open(sys.argv[1], 'rb').read()
p = 0
for _ in range(24):
    p += ((d[p+3] & 3) << 11) | (d[p+4] << 3) | (d[p+5] >> 5)
open(sys.argv[2], 'wb').write(d[:p])
EOF
	gpac MP4Box -quiet -add he$v.aac -new m4a-mp4box-hev$v.m4a
	ffmpeg $q -i he$v.aac -c copy m4a-copy-hev$v.m4a
done

# Opus in fragmented MP4: GStreamer's mp4mux (no edit list, a first sample of
# 648) and ffmpeg's HLS fMP4 segment (an edit list of media time 0).
ffmpeg $q -f lavfi -i sine=f=440:r=48000:d=1.2585 -ac 2 -c:a pcm_s16le s48.wav
sweep gst-launch-1.0 -q filesrc location=s48.wav ! wavparse ! audioconvert ! opusenc ! mp4mux fragment-duration=1000 ! filesink location=mp4-opus-gst-frag.mp4
ffmpeg $q -i s48.wav -c:a libopus -b:a 32k -f hls -hls_segment_type fmp4 -hls_flags single_file hls.m3u8
mv hls.m4s m4s-opus-hls.m4s

# liquidsoap's file outputs: per-track files (an empty first one, and a last
# page one sample past the packets), and one file over several tracks (empty
# first link, and with %ogg(%flac) end pages whose CRC is bad).
ffmpeg $q -f lavfi -i sine=f=440:r=44100:d=0.5 -ac 2 -c:a pcm_s16le ls1.wav
ffmpeg $q -f lavfi -i sine=f=660:r=44100:d=0.4 -ac 2 -c:a pcm_s16le ls2.wav
ffmpeg $q -f lavfi -i sine=f=990:r=22050:d=0.4 -ac 2 -c:a pcm_s16le ls3.wav
tracks='sequence([once(single("/w/ls1.wav")), once(single("/w/ls2.wav"))])'
cat > ls-reopen.liq <<EOF
settings.log.stdout := false
settings.log.file := false
n = ref(0)
def fname() = n := n() + 1; "/w/ls-reopen-#{n()}.opus" end
output.file(%opus, fname, reopen_on_metadata=fun (_) -> true, fallible=true, on_stop=shutdown, $tracks)
EOF
cat > ls-opus.liq <<EOF
settings.log.stdout := false
settings.log.file := false
output.file(%opus, "/w/opus-liquidsoap-file.opus", fallible=true, on_stop=shutdown, $tracks)
EOF
cat > ls-flac.liq <<'EOF'
settings.log.stdout := false
settings.log.file := false
output.file(%ogg(%flac), "/w/oga-liquidsoap.oga", fallible=true, on_stop=shutdown, sequence([once(single("/w/ls1.wav")), once(single("/w/ls2.wav")), once(single("/w/ls3.wav"))]))
EOF
for l in reopen opus flac; do sweep liquidsoap ls-$l.liq; done
mv ls-reopen-3.opus opus-liquidsoap.opus

# FLAC whose STREAMINFO a pipe left overstated, here in Ogg.
ffmpeg $q -f lavfi -i sine=f=440:r=22050:d=0.5 -ac 2 -f wav pipe:1 | flac -s --ogg -c - > oga-wavpipe-overstated.oga 2> /dev/null

# WMA Standard from Windows Media Foundation, cut where its last packet starts.
ffmpeg $q -f lavfi -i anoisesrc=seed=3:a=0.3:r=44100:d=1.5 -ac 2 -c:a pcm_s16le wmf-src.wav
wp() { wslpath -w "$1" 2> /dev/null || echo "$1"; }
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$(wp "$repo/scripts/wmfenc/wmfenc.ps1")" \
	-In "$(wp "$PWD/wmf-src.wav")" -Out "$(wp "$PWD/wmf.wma")" -Rate 44100 -Channels 2 -BitRate 48000 -Subtype Wma8 > /dev/null
head -c "$(ffprobe -v error -select_streams a:0 -show_entries packet=pos -of csv=p=0 wmf.wma | sort -un | tail -1)" wmf.wma > cut-wma-wmf.wma

# Files cut short inside a header or a block: an M4A inside its cover, a WavPack
# inside its first block, an Ogg FLAC inside its first audio page, and an MP3
# and an ADTS file inside the header of their last frame.
ffmpeg $q $sig -c:a aac -b:a 48k cover-src.m4a
ffmpeg $q -f lavfi -i testsrc2=s=64x64:d=1 -frames:v 1 -q:v 5 cover.jpg
$mut python -I - cover-src.m4a cover.jpg <<'EOF'
import sys
from mutagen.mp4 import MP4, MP4Cover
f = MP4(sys.argv[1])
f['covr'] = [MP4Cover(open(sys.argv[2], 'rb').read(), MP4Cover.FORMAT_JPEG)]
f.save()
EOF
head -c $(($(grep -abo covr cover-src.m4a | cut -d: -f1) + 1000)) cover-src.m4a > cut-in-cover.m4a
# flac writing to stdout from a file states the file's true total and cannot
# finish its header; stopped between frames, its first six survive.
ffmpeg $q $sig -ac 2 pipe-src.wav && flac -s -f -c pipe-src.wav > pipe-src.flac
head -c 16039 pipe-src.flac > cut-flac-pipe-at-frame.flac
ffmpeg $q -f lavfi -i sine=f=440:r=22050:d=1 -ac 2 oga-src.wav
flac -s -f --ogg -o cut-src.oga oga-src.wav && head -c 10400 cut-src.oga > cut-oga-before-audio.oga
ffmpeg $q $sig -c:a libmp3lame -b:a 32k -f mp3 pipe:1 > tail-src.mp3 && head -c 4121 tail-src.mp3 > cut-mp3-in-last-header.mp3
ffmpeg $q $sig -c:a aac -b:a 32k -f adts tail-src.aac && head -c 4429 tail-src.aac > cut-adts-in-last-header.aac

# An Icecast rip of ezstream passing Vorbis files of three rates through,
# recorded by curl from the first page: links of 44.1 kHz 1 s, 48 kHz
# 1.2345 s and 32 kHz 0.777 s.
mkdir -p ez/src ez/log ez/rips
cat > ez/icecast.xml <<'XML'
<icecast>
  <limits><clients>20</clients><sources>2</sources><burst-size>2048</burst-size><source-timeout>10</source-timeout></limits>
  <authentication><source-password>pw</source-password><admin-user>admin</admin-user><admin-password>pw</admin-password></authentication>
  <listen-socket><port>8000</port><bind-address>127.0.0.1</bind-address></listen-socket>
  <fileserve>0</fileserve>
  <paths><basedir>/w</basedir><logdir>/w/log</logdir><webroot>/etc/icecast2/web</webroot><adminroot>/etc/icecast2/admin</adminroot><pidfile>/w/log/ice.pid</pidfile></paths>
  <logging><accesslog>access.log</accesslog><errorlog>error.log</errorlog><loglevel>2</loglevel></logging>
  <security><chroot>0</chroot></security>
</icecast>
XML
cat > ez/ez.xml <<'XML'
<ezstream>
 <servers><server><protocol>HTTP</protocol><hostname>127.0.0.1</hostname><port>8000</port><password>pw</password></server></servers>
 <streams><stream><mountpoint>/ez.ogg</mountpoint><format>Ogg</format></stream></streams>
 <intakes><intake><type>playlist</type><filename>/w/list.m3u</filename><stream_once>yes</stream_once></intake></intakes>
</ezstream>
XML
printf '/w/src/f1.ogg\n/w/src/f2.ogg\n/w/src/f3.ogg\n' > ez/list.m3u
cat > ez/rip.sh <<'SH'
set -e
cd /w/src
sox -n -b 16 -e signed -r 44100 -c 2 f1.wav synth 1.0 sine 440 sine 550 gain -6
sox -n -b 16 -e signed -r 48000 -c 2 f2.wav synth 1.2345 sine 880 sine 660 gain -6
sox -n -b 16 -e signed -r 32000 -c 2 f3.wav synth 0.777 sine 220 sine 990 gain -6
for t in f1 f2 f3; do oggenc -Q -q 0 -o $t.ogg $t.wav; done
cd /w
icecast2 -c /w/icecast.xml & ice=$!
sleep 1
ezstream -c /w/ez.xml > /w/log/ez.log 2>&1 &
sleep 0.15
curl -s -o /w/rips/rip.ogg http://127.0.0.1:8000/ez.ogg & rec=$!
sleep 6
kill $rec; sleep 0.3; kill $ice; wait
SH
docker run --rm --network none -u "$(id -u):$(id -g)" -e HOME=/tmp -v "$PWD/ez":/w -w /w waxflow-sweep:26.04 bash /w/rip.sh
cp ez/rips/rip.ogg chained-ezstream-rates.ogg && rm -rf ez

rm -f yt-*.webm cp-src*.wav cp.mp3 cp.opus gst-src.wav splt-src.* fdk-src.wav he?.aac s48.wav hls.m3u8 ls?.wav ls-*.liq \
	ls-reopen-*.opus oga-src.wav wmf-src.wav wmf.wma cover-src.m4a cover.jpg cut-src.* tail-src.* pipe-src.*
rm -rf splt

# Matroska movies whose audio waxlabel measures by its timestamps: Vorbis and
# PCM beside video (ffmpeg, and a yt-dlp merge), and movies joined with
# mkvmerge's append (two 1 s movies; a 3 s movie split by mkvmerge and joined
# back).
sweep sh -c 'q="-v error -y"; vid="-f lavfi -i testsrc2=s=64x36:r=10:d=1"
	ffmpeg $q $vid -f lavfi -i sine=f=440:r=44100:d=0.5 -c:v libx264 -preset ultrafast -b:v 20k -c:a pcm_s16le mkv-video-pcm.mkv
	ffmpeg $q $vid -f lavfi -i sine=f=440:r=44100:d=1.013 -c:v libx264 -preset ultrafast -b:v 20k -c:a libvorbis mkv-video-vorbis.mkv
	ffmpeg $q $vid -c:v libvpx-vp9 -b:v 20k -deadline realtime -cpu-used 8 mv-v.webm
	ffmpeg $q -f lavfi -i sine=f=440:r=44100:d=1.013 -c:a libvorbis mv-a.webm
	ffmpeg $q -i mv-v.webm -i mv-a.webm -map 0:v -map 1:a -c copy webm-video-ytdlp-vorbis.webm
	ffmpeg $q $vid -f lavfi -i sine=f=440:r=48000:d=1.013 -c:v libx264 -preset ultrafast -b:v 20k -c:a libopus mv-1s.mkv
	mkvmerge -q -o mkv-append-opus.mkv mv-1s.mkv + mv-1s.mkv
	ffmpeg $q -f lavfi -i testsrc2=s=64x36:r=10:d=3 -f lavfi -i sine=f=440:r=48000:d=3 -c:v libx264 -preset ultrafast -g 10 -b:v 10k -c:a libopus mv-3s.mkv
	mkvmerge -q -o mv-split.mkv --split duration:00:00:01 mv-3s.mkv
	mkvmerge -q -o mkv-append-split-opus.mkv mv-split-001.mkv + mv-split-002.mkv + mv-split-003.mkv'

# GStreamer's mp4mux puts the tags and cover inside the track
# (moov.trak.udta); a download cut there, in the cover.
ffmpeg $q -f lavfi -i sine=f=440:r=44100:d=1.0003 -ac 2 -c:a pcm_s16le gstm4a-src.wav
ffmpeg $q -f lavfi -i testsrc2=s=300x300:d=1 -frames:v 1 -q:v 3 gstm4a-cover.jpg
sweep flac -s -f --picture=gstm4a-cover.jpg -T TITLE=Song -T ARTIST=Band -o gstm4a.flac gstm4a-src.wav
sweep gst-launch-1.0 -q filesrc location=gstm4a.flac ! decodebin ! audioconvert ! avenc_aac ! aacparse ! mp4mux ! filesink location=gstm4a.m4a
head -c 23000 gstm4a.m4a > cut-gst-in-trak-cover.m4a

# WMA Pro, Lossless and Voice from Windows' own encoders, each cut where
# ffprobe places its third packet.
ffmpeg $q -f lavfi -i "anoisesrc=seed=3:a=0.3:r=44100:d=2" -af lowpass=f=14700 -ac 2 -c:a pcm_s16le pro-src.wav
ffmpeg $q -f lavfi -i "aevalsrc=0.3*sin(2*PI*440*t)+0.2*sin(2*PI*1234*t)|0.3*sin(2*PI*523*t)+0.2*sin(2*PI*2345*t):s=44100:d=2" \
	-f lavfi -i "anoisesrc=seed=5:a=0.05:r=44100:d=2" -filter_complex "[0:a][1:a]amerge=inputs=2,pan=stereo|c0=c0+c2|c1=c1+c3" \
	-c:a pcm_s16le ll-src.wav
ffmpeg $q -f lavfi -i "aevalsrc=0.5*sin(2*PI*(200+150*t)*t)*(0.6+0.4*sin(2*PI*3*t)):s=16000:d=3" -c:a pcm_s16le vo-src.wav
ps1() { powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$(wp "$repo/scripts/wmfenc/$1")" "${@:2}" > /dev/null; }
ps1 wmfenc.ps1 -In "$(wp "$PWD/pro-src.wav")" -Out "$(wp "$PWD/pro.wma")" -Rate 44100 -Channels 2 -BitRate 128000 -Subtype Wma9
ps1 wmfll.ps1 -In "$(wp "$PWD/ll-src.wav")" -Out "$(wp "$PWD/ll.wma")"
ps1 wmfenc.ps1 -In "$(wp "$PWD/vo-src.wav")" -Out "$(wp "$PWD/vo.wma")" -Rate 16000 -Channels 1 -BitRate 12000 \
	-Subtype '{0000000A-0000-0010-8000-00AA00389B71}'
third() { ffprobe -v error -select_streams a:0 -show_entries packet=pos -of csv=p=0 "$1" | sort -un | sed -n 3p; }
head -c "$(third pro.wma)" pro.wma > cut-wmapro.wma
head -c "$(third ll.wma)" ll.wma > cut-wmalossless.wma
head -c "$(third vo.wma)" vo.wma > cut-wmavoice.wma

# Radio rips that open mid-frame: curl recording an Icecast MP3, AAC and
# HE-AAC mount from whatever byte the server sends first, as streamripper's
# single-file mode (-a) records it too.
mkdir -p ice/src ice/log ice/rips
cp "$repo/codec/aac/testdata/fdk_he_v1.aac" ice/src/he1.aac
cat > ice/icecast.xml <<'XML'
<icecast>
  <limits><clients>20</clients><sources>6</sources><burst-size>2048</burst-size><source-timeout>10</source-timeout></limits>
  <authentication><source-password>pw</source-password><admin-user>admin</admin-user><admin-password>pw</admin-password></authentication>
  <listen-socket><port>8000</port><bind-address>127.0.0.1</bind-address></listen-socket>
  <fileserve>0</fileserve>
  <paths><basedir>/w</basedir><logdir>/w/log</logdir><webroot>/etc/icecast2/web</webroot><adminroot>/etc/icecast2/admin</adminroot><pidfile>/w/log/ice.pid</pidfile></paths>
  <logging><accesslog>access.log</accesslog><errorlog>error.log</errorlog><loglevel>2</loglevel></logging>
  <security><chroot>0</chroot></security>
</icecast>
XML
cat > ice/rip.sh <<'SH'
set -e
cd /w
sox -n -b 16 -e signed -r 44100 -c 2 src/s.wav synth 2.0 sine 440 sine 550 gain -6
icecast2 -c /w/icecast.xml > /dev/null 2>&1 & ice=$!
sleep 1
ffmpeg -v error -re -stream_loop 9 -i src/s.wav -c:a aac -b:a 96k -content_type audio/aac -f adts icecast://source:pw@127.0.0.1:8000/aac.aac & s1=$!
ffmpeg -v error -re -stream_loop 9 -i src/he1.aac -c copy -content_type audio/aac -f adts icecast://source:pw@127.0.0.1:8000/he.aac & s2=$!
ffmpeg -v error -re -stream_loop 9 -i src/s.wav -c:a libmp3lame -b:a 128k -content_type audio/mpeg -f mp3 icecast://source:pw@127.0.0.1:8000/mp3.mp3 & s3=$!
sleep 1.7
curl -s -o rips/aac.aac http://127.0.0.1:8000/aac.aac & c1=$!
curl -s -o rips/he.aac http://127.0.0.1:8000/he.aac & c2=$!
curl -s -o rips/mp3.mp3 http://127.0.0.1:8000/mp3.mp3 & c3=$!
sleep 2
kill $c1 $c2 $c3; sleep 0.3; kill $s1 $s2 $s3 $ice; wait
SH
docker run --rm --network none -u "$(id -u):$(id -g)" -e HOME=/tmp -v "$PWD/ice":/w -w /w waxflow-sweep:26.04 bash /w/rip.sh
cp ice/rips/mp3.mp3 rip-icecast-mp3.mp3 && cp ice/rips/aac.aac rip-icecast-aac.aac && cp ice/rips/he.aac rip-icecast-heaac.aac && rm -rf ice

rm -f mv-*.webm mv-*.mkv gstm4a* pro-src.wav ll-src.wav vo-src.wav pro.wma ll.wma vo.wma
