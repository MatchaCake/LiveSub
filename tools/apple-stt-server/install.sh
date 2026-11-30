#!/bin/zsh
# Build and install livesub-apple-stt as the launchd agent com.matchacake.livesub-apple-stt.
#   ./install.sh                 # listens on LAN 192.168.1.211:8790 and the Tailscale IPv4:8790
#   ./install.sh --uninstall
# Needs: the shared secret in the login keychain (account happyclaw, service livesub-apple-stt):
#   printf 'add-generic-password -a happyclaw -s livesub-apple-stt -w %s\n' "$(openssl rand -hex 32)" | security -i
# and the models: "$APP/bin/livesub-apple-stt" install-assets --lang ja-JP --engine transcriber (download only).
set -e
D=${0:A:h}
APP="$HOME/Library/Application Support/livesub-apple-stt"
LOGDIR="$HOME/Library/Logs/livesub-apple-stt"
PL="$HOME/Library/LaunchAgents/com.matchacake.livesub-apple-stt.plist"
NODE=${NODE:-$HOME/.local/node/bin/node}
PORT=${PORT:-8790}
LAN=${LAN:-192.168.1.211}
TS=${TS-$(/usr/local/bin/tailscale ip -4 2>/dev/null | head -1)}
launchctl bootout "gui/$(id -u)/com.matchacake.livesub-apple-stt" 2>/dev/null || true
if [ "${1:-}" = "--uninstall" ]; then rm -f "$PL"; echo "uninstalled (kept $APP and $LOGDIR)"; exit 0; fi
mkdir -p "$APP" "$LOGDIR"
"$D/build.sh" "$APP/bin"
cp "$D/front.js" "$APP/front.js"
L="    <string>--listen</string><string>$LAN:$PORT</string>"
[ -n "$TS" ] && L="$L
    <string>--listen</string><string>$TS:$PORT</string>"
python3 - "$D/com.matchacake.livesub-apple-stt.plist.in" "$PL" "$NODE" "$APP" "$LOGDIR/server.log" "$L" <<'PY'
import sys
src, dst, node, app, log, listens = sys.argv[1:]
s = open(src).read().replace('@NODE@', node).replace('@APP@', app).replace('@LOG@', log).replace('@LISTENS@', listens)
open(dst, 'w').write(s)
PY
launchctl bootstrap "gui/$(id -u)" "$PL"
echo "installed: $PL (listening on $LAN:$PORT${TS:+ and $TS:$PORT}); log: $LOGDIR/server.log"
