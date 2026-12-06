#!/usr/bin/env bash
# Build the web UI (embedded into the Go binary) and the server.
set -euo pipefail
# a small server runs other services too: build at low priority
[ "$(nice)" -ge 10 ] || exec nice -n 10 "$0" "$@"
cd "$(dirname "$0")"
export GOPATH=$PWD/.gopath GOMODCACHE=$PWD/.gopath/pkg/mod GOCACHE=$PWD/.gocache GOFLAGS=-mod=mod
(cd web && npm ci --no-audit --no-fund --loglevel=error && npx tsc --noEmit && npx vite build --logLevel warn)
touch server/webdist/.keep   # vite empties the dir; keep the tracked placeholder
VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT=$(git rev-parse --verify -q HEAD 2>/dev/null || true) # 一键升级 compares it with the checkout
(cd server && go build -ldflags "-X main.Version=$VERSION -X main.Commit=$COMMIT" -o ../bin/claude-hub .)
printf '%s\n' "$PATH" > bin/build-path   # 一键升级 builds with the PATH that worked here (nvm, a Go outside /usr/bin)
echo "built bin/claude-hub $VERSION"
