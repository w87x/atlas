#!/bin/zsh
# Pull the latest Atlas main branch on the host that runs Atlas, rebuild it,
# replace the signed binary atomically, and restart its launchd service.
#
# Install a shortcut once:
#   ln -s "$HOME/AI/atlas-source/scripts/pull-reload-local.sh" "$HOME/AI/atlas/reload-atlas"
# Then run: ~/AI/atlas/reload-atlas

set -euo pipefail

SOURCE_DIR="${ATLAS_SOURCE_DIR:-$HOME/AI/atlas-source}"
INSTALL_DIR="${ATLAS_INSTALL_DIR:-$HOME/AI/atlas}"
LABEL="${ATLAS_LAUNCHD_LABEL:-com.atlas.agent}"
PORT="${ATLAS_PORT:-7777}"

if [[ ! -d "$SOURCE_DIR/.git" ]]; then
  print -u2 "Atlas source checkout not found: $SOURCE_DIR"
  exit 1
fi

cd "$SOURCE_DIR"
if [[ -n "$(git status --porcelain)" ]]; then
  print -u2 "Refusing to update: $SOURCE_DIR has uncommitted changes. Commit, stash, or resolve them first."
  exit 1
fi

print "==> updating Atlas source"
if ! git fetch origin main; then
  print -u2 "Could not fetch origin. This Mac needs GitHub read access for w87x/atlas."
  print -u2 "Add $(cat "$HOME/.ssh/id_ed25519.pub" 2>/dev/null || print '<a deploy key>') as a read-only deploy key, then set origin to git@github.com:w87x/atlas.git."
  exit 1
fi
git merge --ff-only origin/main

VERSION="$(sed -nE 's/.*Version[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' internal/app/app.go | head -n 1)"
if [[ -z "$VERSION" ]]; then
  print -u2 "Could not read Atlas version from internal/app/app.go"
  exit 1
fi

mkdir -p "$INSTALL_DIR/bin"
INCOMING="$INSTALL_DIR/bin/atlas.incoming"
TARGET="$INSTALL_DIR/bin/atlas"

print "==> building Atlas v$VERSION"
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "-X atlas/internal/app.Version=$VERSION" -o "$INCOMING" ./cmd/atlas
chmod +x "$INCOMING"
codesign -f -s - "$INCOMING" >/dev/null
codesign --verify "$INCOMING"
mv -f "$INCOMING" "$TARGET"

print "==> restarting $LABEL"
launchctl kickstart -k "gui/$(id -u)/$LABEL"

print "==> waiting for Atlas"
for _ in {1..60}; do
  if curl -fsS -m 3 "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then
    print "ok   Atlas v$VERSION is running"
    exit 0
  fi
  sleep 2
done

print -u2 "Atlas did not answer on port $PORT within two minutes."
exit 1
