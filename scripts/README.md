# scripts

## web-smoke.mjs — read-only UI smoke (the gate `npm run build` is not)

Boots the SPA in headless Chromium against a live atlas, asserts the SPA and its WebSocket
(S.status) come up, walks the Chat page (opens a pending question's modal and closes it — never
answers or submits anything) and the Today page, and fails on ANY uncaught page error, so a
Svelte render-time crash can never ship unnoticed through three builds again.

    node scripts/web-smoke.mjs http://192.168.88.2:7777

Playwright resolves from a local install first, then the global npx cache on this Mac; if both
miss: `npm i -g playwright`. Exit 0 = SMOKE PASSED, 1 = FAILED, 2 = usage/playwright problem.
Run it after every deploy, and against :7799 during UI work.

## deploy.sh — build, ship and restart the production server

Reads the version from internal/app/app.go, builds darwin/arm64, scps to
danil@192.168.88.2:~/AI/atlas/bin/atlas (via .incoming, then mv — never truncates a running
binary), ad-hoc codesigns (launchd kills unsigned scp'd binaries), kickstarts com.atlas.agent,
then waits for /healthz and prints the running version and pending asks.

    scripts/deploy.sh                # build + ship + restart + verify
    scripts/deploy.sh --skip-build   # ship bin/atlas-darwin-arm64 as-is
    scripts/deploy.sh --no-restart   # scp + sign only, no kickstart

The binary embeds web/dist, so run `make ui` first when the front-end changed. Idempotent and
safe to re-run; it never submits anything anywhere.
