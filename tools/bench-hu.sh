#!/bin/sh
# bench-hu.sh — point carfish-lib's head-unit simulator at a running daemon, grab
# what the "unit" sees, and measure the audio it received.
#
#   tools/bench-hu.sh [host] [port]
#
# The daemon must already be listening (USB/AOA over TCP:
# `daemon.listen: tcp://0.0.0.0:5277`, on the phone or on a desk). The simulator
# plays the head unit: it advertises video/touch/audio, decodes the H.264 stream,
# and writes the media audio to a file instead of to a speaker.
#
# Environment:
#   PRESET=wide|ford|small   screen to fake (default wide = 1280x720 + touch)
#   FRAMES=300               stop after this many decoded frames (30 s cap)
#   TAPS="x,y x,y"           tap these points before the screenshot
#   RES=WxH MARGINS=WxH TOUCH=WxH
#                            override the screen: margins are the unit's own
#                            totals, so RES=1280x720 MARGINS=0x144 reproduces a
#                            VW MIB3 config (UI 1280x576 with 72 px bars)
#   BENCH_DIR=/dev/shm/...   where the capture, frame and log go
#   CARFISH_TOOLS=...        directory holding hu_sim.py
#   HUSIM_PY=...             python that has protobuf, numpy and cv2
#
# It needs out/pcmcheck (`go build -o out/pcmcheck ./tools/pcmcheck`).
set -eu

host=${1:-127.0.0.1}
port=${2:-5277}
preset=${PRESET:-wide}
frames=${FRAMES:-300}
here=$(cd "$(dirname "$0")/.." && pwd)
tools=${CARFISH_TOOLS:-$here/../carfish-lib/tools}
py=${HUSIM_PY:-python3}
work=${BENCH_DIR:-/dev/shm/bench-hu-$(id -u)}

if [ ! -f "$tools/hu_sim.py" ]; then
	echo "bench-hu: $tools/hu_sim.py not found; set CARFISH_TOOLS" >&2
	exit 1
fi
mkdir -p "$work"
chmod 700 "$work"
rm -f "$work/audio.s16le" "$work/frame.png"

set -- --host "$host" --port "$port" --preset "$preset" \
	--headless --frames "$frames" --save "$work/frame.png"
for t in ${TAPS:-}; do
	set -- "$@" --tap "$t"
done
[ -n "${RES:-}" ] && set -- "$@" --res "$RES"
[ -n "${MARGINS:-}" ] && set -- "$@" --margins "$MARGINS"
[ -n "${TOUCH:-}" ] && set -- "$@" --touch "$TOUCH"

echo "bench-hu: $host:$port preset=$preset frames=$frames -> $work"
SIM_AUDIO_DUMP="$work/audio.s16le" "$py" "$tools/hu_sim.py" "$@" >"$work/sim.log" 2>&1 || true
grep -E "decoded|tap|saved|reached|HU: connecting" "$work/sim.log" | tail -5 || true
echo "bench-hu: frame  $work/frame.png"
if [ -s "$work/audio.s16le" ]; then
	if [ -x "$here/out/pcmcheck" ]; then
		"$here/out/pcmcheck" -f "$work/audio.s16le" | tail -8
	else
		echo "bench-hu: out/pcmcheck missing; build it with:" >&2
		echo "  go build -o out/pcmcheck ./tools/pcmcheck" >&2
	fi
else
	echo "bench-hu: no media audio arrived (audio channel not opened, or no tone)"
fi
