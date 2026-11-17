#!/bin/bash
# scripts/deploy.sh — build atlas, ship it to the server, restart the launchd service, verify.
#
# Reads the version dynamically from internal/app/app.go (another agent may own that file), builds
# GOOS=darwin GOARCH=arm64 with the version stamped via -ldflags, scps the binary to
# danil@192.168.88.2:~/AI/atlas/bin/atlas (through .incoming — never truncated in place, the
# running binary keeps its inode), ad-hoc codesigns it (launchd kills unsigned scp'd binaries)
# and kickstarts com.atlas.agent. Then it waits for the service to answer and prints version +
# pending asks. Safe to re-run: every step is idempotent.
#
# Usage: scripts/deploy.sh [--skip-build] [--no-restart]
#   --skip-build   deploy the existing bin/atlas-darwin-arm64 as-is
#   --no-restart   scp + codesign only; the service keeps running the old binary

set -euo pipefail

REMOTE="danil@192.168.88.2"
REMOTE_DIR='AI/atlas'          # relative to the remote home dir (works for both scp and sftp modes)
BIN_LOCAL="bin/atlas-darwin-arm64"
BASE_URL="http://192.168.88.2:7777"
LABEL="com.atlas.agent"
SSH_OPTS="-o ConnectTimeout=10"

SKIP_BUILD=0
NO_RESTART=0
for arg in "$@"; do
  case "$arg" in
    --skip-build) SKIP_BUILD=1 ;;
    --no-restart) NO_RESTART=1 ;;
    *) echo "unknown flag: $arg" >&2; echo "usage: scripts/deploy.sh [--skip-build] [--no-restart]" >&2; exit 2 ;;
  esac
done

cd "$(dirname "$0")/.."

# the version is read at deploy time so app.go can change underneath this script
VERSION="$(sed -nE 's/.*Version[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' internal/app/app.go | head -n 1)"
if [ -z "$VERSION" ]; then
  echo "deploy: could not read the Version const from internal/app/app.go" >&2
  exit 1
fi

if [ "$SKIP_BUILD" = 1 ]; then
  echo "==> skipping build (--skip-build); deploying existing $BIN_LOCAL"
else
  echo "==> building atlas v$VERSION (darwin/arm64, static)"
  GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "-X atlas/internal/app.Version=$VERSION" -o "$BIN_LOCAL" ./cmd/atlas
fi
[ -f "$BIN_LOCAL" ] || { echo "deploy: no binary at $BIN_LOCAL — run without --skip-build" >&2; exit 1; }

echo "==> copying binary to $REMOTE"
ssh $SSH_OPTS "$REMOTE" "mkdir -p \"\$HOME/$REMOTE_DIR/bin\""
scp -q "$BIN_LOCAL" "$REMOTE:$REMOTE_DIR/bin/atlas.incoming"

echo "==> installing + ad-hoc signing (launchd kills unsigned scp'd binaries)"
ssh $SSH_OPTS "$REMOTE" 'set -eu
  mv -f "$HOME/'"$REMOTE_DIR"'/bin/atlas.incoming" "$HOME/'"$REMOTE_DIR"'/bin/atlas"
  chmod +x "$HOME/'"$REMOTE_DIR"'/bin/atlas"
  codesign -f -s - "$HOME/'"$REMOTE_DIR"'/bin/atlas"
  codesign --verify "$HOME/'"$REMOTE_DIR"'/bin/atlas"
  echo "ok   binary signed (ad-hoc)"'

if [ "$NO_RESTART" = 1 ]; then
  echo "==> --no-restart: service NOT restarted (it keeps running the previous binary)"
else
  echo "==> restarting $LABEL (launchctl kickstart)"
  ssh $SSH_OPTS "$REMOTE" "launchctl kickstart -k gui/\$(id -u)/$LABEL"
fi

# lightest probe: plain HTTP /healthz, then the status event a fresh /ws client gets on connect
echo "==> waiting for $BASE_URL to answer"
up=0
for _ in $(seq 1 60); do
  if curl -fsS -m 3 "$BASE_URL/healthz" >/dev/null 2>&1; then up=1; break; fi
  sleep 2
done
if [ "$up" != 1 ]; then
  echo "deploy: $BASE_URL/healthz did not answer within 120s after deploy" >&2
  exit 1
fi
echo "ok   service answers /healthz"

# status over /ws: the server pushes the first status event on connect; v… + N asks (may report
# "starting" for a while after a kickstart — poll until it settles; keeps the last good answer)
WS_URL="ws://${BASE_URL#http://}/ws"
last=''
for _ in $(seq 1 30); do
  if line="$(node -e '
    const u = process.argv[1], ws = new WebSocket(u);
    const t = setTimeout(() => { console.error("no answer"); process.exit(1); }, 15000);
    ws.onmessage = (m) => { let d; try { d = JSON.parse(m.data); } catch { return; }
      if (d.event !== "status") return; clearTimeout(t); ws.close();
      const s = d.data || {};
      console.log([s.version || "?", s.asks ?? 0, (s.starting ? 1 : 0)].join("|")); process.exit(0); };
    ws.onerror = () => { clearTimeout(t); console.error("ws error"); process.exit(1); };
  ' "$WS_URL" 2>/dev/null)"; then
    last="$line"
    if [ "$(printf '%s' "$line" | awk -F'|' '{print $3}')" != 1 ]; then break; fi
    echo "     service is starting… waiting for it to settle"
  fi
  sleep 4
done
if [ -z "$last" ]; then
  echo "warn: service is up but no status could be read from $WS_URL" >&2
else
  IFS='|' read -r rver rasks rstarting <<< "$last"
  if [ "$SKIP_BUILD" = 0 ] && [ "$rver" != "$VERSION" ]; then
    echo "warn: running version v$rver differs from the built v$VERSION" >&2
  fi
  note=""
  if [ "${rstarting:-0}" = "1" ]; then note=" · still starting"; fi
  echo "ok   atlas v$rver running · $rasks pending ask(s)$note"
fi

echo "==> deploy complete"
