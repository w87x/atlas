# atlas

A personal, single-user, **single-agent AI assistant**. You talk to one agent — **Atlas** — who answers
directly, runs your tools, and keeps a long-term memory of what matters.

* **Backend:** Go (stdlib-first; `pgx`, `coder/websocket`, `chromedp` are the only runtime deps)
* **Storage:** PostgreSQL, with pgvector used automatically when the server has it
* **Frontend:** Svelte 5, built into the binary and served over one WebSocket (RPC + pushed events)
* **Models:** any OpenAI-compatible endpoint — GLM, LM Studio, OpenAI, OpenRouter, custom — providers and
  keys are managed in the database and edited from the web UI

## Requirements

* macOS or Linux (macOS is the primary target — Calendar, Reminders, Shortcuts and native notifications use
  macOS-only APIs and simply aren't available on Linux; everything else is platform-independent)
* Go (version in `go.mod`), Node.js to build the UI, PostgreSQL 14+ (pgvector optional but recommended)
* Optional: `aria2` (torrent/FTP downloads), Google Chrome (browser tools)

## Run it

```bash
go build ./cmd/atlas       # the UI is embedded in the binary
./atlas                    # → http://127.0.0.1:7799
```

Bootstrap config lives in `~/.atlas/config.json` (`ATLAS_HOME` overrides): `listen`
(default `127.0.0.1:7799`), `dsn` (PostgreSQL connection string) and `data_dir`. The same values can be
set with `ATLAS_LISTEN`, `ATLAS_DSN` and `ATLAS_DATA`. Migrations run on start; first start
opens the onboarding in the browser (database, models, a few words about you). Everything afterwards is
configured from the web UI.

Listening beyond loopback requires a token (generated automatically, sent as the `X-Atlas-Token`
header): atlas can run commands.
It serves HTTP, not HTTPS — for remote access use an encrypted private network (Tailscale) or a properly
configured HTTPS reverse proxy, and never expose the port to an untrusted network. Only one browser tab
edits at a time; a second tab is read-only until you click *Use this tab*.

## What Atlas can do

One agent, **152+ tools**, one context:

* **Memory** — facts in banks (user, profile, projects, domains) with decay, dedup, reflection, deep
  analysis, entity graphs and a periodic memory digest briefing. Atlas remembers between chats and cites
  the facts it answers from.
* **Synology NAS** — `ds_*` downloads (queue, pause, resume, clear) and `fs_*` files (list, tree, upload,
  share, copy, move…).
* **Torrents** — `torrent_search` via Jackett with a `t:` link hand-off into `ds_add`, so search and queue
  stay two steps.
* **Skills as tools** — SKILL.md procedures (imported from GitHub hubs and auto-adapted, or written from
  finished tasks) are matched to each task and loaded with `skill_load`.
* **MCP servers** — stdio and streamable-HTTP mounts; their tools appear next to the built-ins.
* **Web archives** — find and fetch dated Wayback, Arquivo.pt and Common Crawl captures; see [web archives](docs/web-archives.md).
* **Scheduling** — cron-style jobs and recurring work, reported on Today.
* **Briefings** — digests and questions from background analysis land in Briefings, where you can answer
  them inline.
* **Mid-turn steering** — send a message while Atlas is working and the run adapts; mid-run clarification
  questions come back as asks you answer in chat.
* Plus: web search/fetch with SSRF guards and a Cloudflare-bypass ladder (the built-in acf solver with
  its clearance cache, FlareSolverr, a real browser, then archives), browser automation, downloads and
  background processes,
  document inbox with OCR, bookmarks with decay, voice (ElevenLabs), macOS Reminders/Calendar/Shortcuts,
  Telegram, Obsidian vaults, code workspaces with review, image generation/saving, artifacts.

## Where things live

| Concept | Where |
|---|---|
| Chat, run loop, steering, asks, compaction | `internal/agent` |
| Memory: banks, facts, analysis, digest, sweep | `internal/memory` |
| Tools: registry, risk classes, SAFE/ARMED | `internal/tools` |
| Synology, Jackett, Telegram, macOS, ElevenLabs, Obsidian | `internal/integrations` |
| Skills store + hub import + LLM adaptation | `internal/skills` |
| Web search/fetch and browser automation | `internal/web`, `internal/browser` |
| MCP client | `internal/mcp` |
| Briefings, notifications, housekeeping loops | `internal/app` |
| WebSocket RPC server | `internal/server`, `internal/hub` |

## Development

UI dev server: `make dev` (backend on :7799, UI on :5173, proxying `/ws`).
Tests: `ATLAS_TEST_DSN="postgres://user@host:port/postgres" go test ./...` (creates and drops
throw-away databases).

## License

Released under the [MIT License](LICENSE). Third-party components keep their own licenses; see
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
