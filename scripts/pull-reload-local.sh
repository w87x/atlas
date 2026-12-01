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
DEPLOY_KEY="${ATLAS_GIT_DEPLOY_KEY:-$HOME/.ssh/atlas_github_deploy}"
UPSTREAM="${ATLAS_GIT_UPSTREAM:-origin}"
GO_BIN="${ATLAS_GO_BIN:-}"

if [[ ! -d "$SOURCE_DIR/.git" ]]; then
  print -u2 "Atlas source checkout not found: $SOURCE_DIR"
  exit 1
fi

cd "$SOURCE_DIR"
# launchd and an SSH one-liner do not read the user's interactive-shell setup.
# Homebrew owns Node and Go on the Atlas Mac, so make their standard locations
# available before make invokes npm.
export PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"
if [[ -n "$(git status --porcelain)" ]]; then
  print -u2 "Refusing to update: $SOURCE_DIR has uncommitted changes. Commit, stash, or resolve them first."
  exit 1
fi

print "==> updating Atlas source"
if [[ -f "$DEPLOY_KEY" ]]; then
  UPSTREAM="${ATLAS_GIT_SSH_UPSTREAM:-git@github.com:w87x/atlas.git}"
  export GIT_SSH_COMMAND="ssh -i $DEPLOY_KEY -o IdentitiesOnly=yes -o BatchMode=yes"
fi
if ! git fetch "$UPSTREAM" main; then
  print -u2 "Could not fetch origin. This Mac needs GitHub read access for w87x/atlas."
  print -u2 "Add a read-only deploy key or set ATLAS_GIT_UPSTREAM to an authenticated Git remote."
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

if [[ -z "$GO_BIN" ]]; then
  for candidate in "$(command -v go 2>/dev/null || true)" /opt/homebrew/bin/go /usr/local/go/bin/go; do
    if [[ -n "$candidate" && -x "$candidate" ]]; then
      GO_BIN="$candidate"
      break
    fi
  done
fi
if [[ -z "$GO_BIN" ]]; then
  print -u2 "Go is not installed or not on PATH. Set ATLAS_GO_BIN to the Go executable."
  exit 1
fi

print "==> building embedded web UI"
make ui

print "==> building Atlas v$VERSION"
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 "$GO_BIN" build -ldflags "-X atlas/internal/app.Version=$VERSION" -o "$INCOMING" ./cmd/atlas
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
