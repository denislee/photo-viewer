#!/bin/sh
# GUI memory soak (ML-34 #3): builds a synthetic library in a temp dir, runs
# ./photo-viewer with PV_DEBUG_SOAK so it drives the viewer (paging, a video),
# Settings and People for a few cycles, then checks the JSON report's verdict:
# RSS and Go heap must stop growing after the first (cache-filling) cycle.
# Needs a Wayland/X display and ffmpeg. Usage: scripts/soak.sh [./photo-viewer]
# The window must stay visible (exit 3 otherwise, see SOAK_ALLOW_HIDDEN).
# Env: SOAK_PHOTOS (default 150), SOAK_KEEP=1 keeps the temp dir, plus the
# PV_DEBUG_SOAK_* knobs read by internal/ui/debug_soak.go.
set -eu

BIN=${1:-./photo-viewer}
PHOTOS=${SOAK_PHOTOS:-150}
[ -x "$BIN" ] || { echo "soak: $BIN not built (make build)"; exit 2; }
command -v ffmpeg >/dev/null || { echo "soak: ffmpeg is required"; exit 2; }
[ -n "${WAYLAND_DISPLAY:-}${DISPLAY:-}" ] || { echo "soak: no display"; exit 2; }

TMP=$(mktemp -d "${TMPDIR:-/tmp}/pv-soak.XXXXXX")
if [ "${SOAK_KEEP:-}" != 1 ]; then trap 'rm -rf "$TMP"' EXIT; fi
LIB=$TMP/lib
mkdir -p "$LIB/2026-01-01" "$TMP/xdg/config" "$TMP/xdg/cache" "$TMP/xdg/data"

# Distinct 2400x1600 frames (testsrc2 draws a running counter) and two clips.
ffmpeg -loglevel error -f lavfi -i "testsrc2=size=2400x1600:rate=1" \
	-frames:v "$PHOTOS" -q:v 4 "$LIB/2026-01-01/img_%04d.jpg"
for n in 1 2; do
	ffmpeg -loglevel error -f lavfi -i "testsrc2=size=1280x720:rate=30" -t 6 \
		-c:v libx264 -preset ultrafast -pix_fmt yuv420p "$LIB/2026-01-01/clip_$n.mp4"
done

REPORT=$TMP/soak.json
echo "soak: library $LIB ($PHOTOS photos, 2 clips), report $REPORT"
# Private XDG dirs: the run never touches the user's config or cache.
XDG_CONFIG_HOME=$TMP/xdg/config XDG_CACHE_HOME=$TMP/xdg/cache XDG_DATA_HOME=$TMP/xdg/data \
PV_DEBUG_SOAK=$REPORT timeout 300 "$BIN" -root "$LIB" >"$TMP/photo-viewer.log" 2>&1 || {
	echo "soak: photo-viewer exited $?"; tail -20 "$TMP/photo-viewer.log"; exit 1; }

grep 'soak:' "$TMP/photo-viewer.log" || true
[ -f "$REPORT" ] || { echo "soak: no report written"; exit 1; }
cat "$REPORT"
ls "$TMP"/soak-heap-*.pb.gz >/dev/null 2>&1 &&
	echo "soak: heap profiles: go tool pprof -base $TMP/soak-heap-cycle1.pb.gz $BIN <last> (SOAK_KEEP=1 to keep them)"
grep -q '"pass": true' "$REPORT" || { echo "soak: FAIL"; exit 1; }
# A window the compositor does not show (locked screen, hidden workspace or
# tab) gets no frame callbacks, so nothing is drawn: the render paths
# (textures, video frames) were not exercised.
frames=$(sed -n 's/^ *"frames": \([0-9]*\).*/\1/p' "$REPORT")
if [ "${frames:-0}" -lt 50 ] && [ "${SOAK_ALLOW_HIDDEN:-}" != 1 ]; then
	echo "soak: INCONCLUSIVE: only ${frames:-0} frames drawn (window not visible?); SOAK_ALLOW_HIDDEN=1 accepts it"
	exit 3
fi
echo "soak: PASS (frames=$frames)"
