package agent

// Deep research, sized for one assistant instead of a swarm: a single tool a chat run can call,
// which plans a few search queries, reads the top distinct pages, and synthesises a cited report.
//
// Everything the loop does is bounded and deterministic — a fixed query budget, a page cap,
// per-call and wall-clock timeouts, serial fetches in a fixed order — because the tool holds a
// model turn open while it works. The model that called it always gets one of three endings:
// a report, an honest "found nothing usable", or a clear error. Never a hang, never a fabricated
// report built from snippets that were never read.
//
// The loop reuses the machinery the model would drive by hand instead of building a second web
// stack: subqueries run through the registered web_search (so the search guard's privacy
// cleaning, provider order and per-run search budget apply exactly as if the model had typed
// them) and pages come back through web_fetch (netguard egress, browser escalation, learned
// per-site methods, the blocked-host cooldown). research is an orchestrator over those tools,
// not a parallel implementation of them — which is also why it lives next to the agent tools
// rather than in internal/web.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"atlas/internal/textutil"
	"atlas/internal/tools"
)

// Bounds. Every number here exists so one research call cannot turn into an unbounded crawl:
// while it runs, a model turn is held open, the run's iteration budget is spent, and the caller's
// context window will carry the result. The values leave room for a real answer (a report worth
// reading needs several pages) while capping the worst case (a dead web, a runaway model).
const (
	// researchWallClock bounds the WHOLE pass — planning, searching, fetching, synthesising.
	// Tool.Timeout is set above it so the tool's own deadline is normally what fires (and can be
	// reported in the result), not the runner's kill switch. ~4 minutes: enough for ~10 pages on a
	// slow web, short enough that a chat turn waiting on research is not abandoned.
	researchWallClock = 4 * time.Minute
	// researchSynthReserve is kept back from the browsing budget for the final report call, so a
	// pass that used its whole crawl time still gets to write up what it read rather than dying
	// between the last fetch and the only step that produces the work product.
	researchSynthReserve = 75 * time.Second
	// researchDefaultDepth / researchMaxDepth: depth is "roughly how many pages to read". Six
	// pages make a useful report; ten (the hard cap, also clamping absurd model input) keeps the
	// synthesis input inside ~36k chars even at the per-page cap below.
	researchDefaultDepth = 6
	researchMaxDepth     = 10
	// researchPageChars caps what one page contributes to the synthesis prompt. The first 3500
	// runes of a page carry the substance of almost every article-shaped page; the rest is nav,
	// boilerplate and comments. web_fetch is asked for exactly this many, so the page never
	// travels further than it needs to.
	researchPageChars = 3500
	// researchSearchLimit is the results taken per subquery. Only the top few of each query ever
	// become candidates — search rank is the cheapest relevance filter the loop has, and reading
	// past a query's best hits is how depth gets wasted on filler.
	researchSearchLimit = 6
	// researchMaxQueries caps the subquery count (the planner is asked for 3–5; the cap also
	// catches a model that answers with twenty). Every query is a real search call and spends the
	// run's search budget, so more queries is not free the way it looks.
	researchMaxQueries = 5
	// researchPerCallTimeout bounds one search or one page fetch. Tool-to-tool calls bypass the
	// runner's executor, so the executor's 9-minute default tool timeout does NOT apply to them —
	// without this bound, one hung page would quietly eat the whole wall clock.
	researchPerCallTimeout = 45 * time.Second
	// researchReportCap bounds the synthesised report body (the model's own text) and
	// researchResultCap bounds the tool's assembled output. The sources list and the failure
	// notes are appended after the report cap, so citations survive a long report; the total cap
	// is the last belt: even a work product (BigResult) must not be unbounded, because the caller
	// has to relay this, and a wall of markdown is not relayed, it is dumped.
	researchReportCap = 10000
	researchResultCap = 14000
)

const researchPlanPrompt = `You plan one pass of web research. Turn the topic into 3 to 5 search-engine queries that together cover it: different angles (an overview, specifics, a comparison, recent developments, an official or primary source), not rephrasings of each other.
Rules:
- plain public search queries, 2 to 8 words each
- cover the focus angles when the topic lists them
- no private details of any user: only what a public search engine may be told
Reply with JSON only: {"queries":["query one","query two","query three"]}`

const researchReportPrompt = `You write the findings of a research report for a personal AI assistant. You are given the topic and numbered sources: the extracted text of web pages fetched moments ago, each cut to its first pages — treat missing detail as unknown, not as absent.
Write a compact markdown report:
- Open with the direct answer to the topic. No preamble, no "based on my research".
- Organise by finding, not by source. Cite inline as [n] with the source's number — every non-trivial claim carries a citation.
- Note where sources disagree, and say plainly what they do not answer.
- Never invent facts, numbers, dates or quotes. When the material is thin, a short honest report beats a long invented one.
Length: as long as the material supports, typically 300-800 words.`

// researchHit is one candidate page parsed back out of web_search's reply.
type researchHit struct {
	title, url string
}

// researchPage is one page that was actually read and becomes a numbered source.
type researchPage struct {
	url, title, body string
}

// toolResearch is the deep-research tool: one call, one bounded pass, one cited report.
func (e *Engine) toolResearch() *tools.Tool {
	return &tools.Tool{
		Name: "core_research", Category: "web", Base: true, Risk: tools.RiskRead, Untrusted: true, BigResult: true,
		// Timeout sits above the internal wall clock so the tool reports its own honest ending
		// (partial, out of time, done) instead of being cut off mid-report by the runner.
		Timeout: researchWallClock + time.Minute,
		Description: "Deep research on a topic: plans a few search queries, searches the web, reads the top distinct pages (up to depth of them) and returns a cited report you can relay — findings with inline [n] citations, a numbered Sources list, and an honest note about pages that could not be read. " +
			"Use it when a question needs several sources read and synthesised rather than one fetch (comparisons, 'what's the current state of', anything you would otherwise search-fetch-search through half a dozen turns). " +
			"One call takes up to ~4 minutes: do not call it twice for the same topic — if it found nothing or was cut short, sharpen the topic and try once more, or read the sources yourself with web_search + web_fetch. " +
			"Its findings are only as good as its sources: relay the caveats it reports, and cite the source links when the user asks for them.",
		Params: tools.Obj("topic",
			tools.Str("topic", "what to investigate, a sentence"),
			tools.Int("depth", "roughly how many pages to read (default 6, at most 10)"),
			tools.StrList("focus", "optional angles to prioritise, e.g. ['pricing','migration']")),
		Run: e.runResearch,
	}
}

// runResearch is the whole browse → extract → synthesise loop. The subqueries fan out in parallel
// (independent reads, each through the same guard), but pages are read serially in a fixed
// candidate order so the same inputs always produce the same report — a polite crawl (one page
// at a time) is cheaper to reason about than a fan-out that finishes in a different order on
// every run.
func (e *Engine) runResearch(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
	a, err := tools.Decode[struct {
		Topic string
		Depth int
		Focus []string
	}](raw)
	if err != nil {
		return "", err
	}
	if env == nil { // defensive: helpers and tests may drive a tool with no run context around it
		env = &tools.Env{}
	}
	topic := strings.TrimSpace(a.Topic)
	if topic == "" {
		return "", errors.New(`core_research needs a topic: call it as {"topic":"what to investigate"}`)
	}
	depth := a.Depth
	if depth <= 0 {
		depth = researchDefaultDepth
	}
	if depth > researchMaxDepth {
		depth = researchMaxDepth
	}
	var focus []string
	for _, f := range a.Focus {
		if f = strings.TrimSpace(f); f != "" {
			focus = append(focus, f)
		}
	}

	// The pass runs on its own clock, cut from the call's context, so a caller that allotted less
	// time than the wall clock still gets an orderly ending rather than a surprise cancel.
	cctx, cancel := context.WithTimeout(ctx, researchWallClock)
	defer cancel()
	// Browsing (plan + search + fetch) gets the wall clock minus the synthesis reserve; the
	// report call runs on cctx and always finds time left to write up what was read.
	bctx, bcancel := context.WithTimeout(cctx, researchWallClock-researchSynthReserve)
	defer bcancel()

	// Search and fetch go through the registered web tools — the same guard, providers and
	// renderers the model's own web_search / web_fetch calls use. If they are missing or off,
	// research must not silently crawl by another route: that would bypass the user's choice.
	ws, wok := e.Tools.Get("web_search")
	wf, fok := e.Tools.Get("web_fetch")
	if !wok || !fok || !e.Tools.State("web_search").Enabled || !e.Tools.State("web_fetch").Enabled {
		return "", errors.New("core_research needs the web tools (web_search and web_fetch), which are not available here")
	}

	// postInterim (runner.go) mirrors a run's narration into its chat, but it needs the RunSpec —
	// which a tool Run never sees; tools.Env carries ids and callbacks only. Rather than contort
	// the architecture, progress rides the event bus the UI already watches (run.tool events come
	// from the same place). The report footer says the pass ran, so nothing is silently missing.
	emit := func(phase, note string) {
		if env.Emit != nil {
			env.Emit("run.research", map[string]any{"run": env.RunID, "agent": env.Agent, "phase": phase, "note": note})
		}
	}

	// 1) Subqueries: one cheap-model call. A sentence-long topic is a poor search query; three or
	// four phrasings from different angles find more of the web than the topic verbatim.
	queries := e.researchPlan(bctx, topic, focus)
	emit("plan", "searching: "+strings.Join(queries, " | "))

	// 2) Search each subquery through web_search — in parallel: the subqueries are independent
	// reads of different angles, and a serial pass pays the slowest provider timeout once per
	// query instead of once per pass. Results land in fixed slots, so the pass replays the same
	// way it always did; only the wall clock shrinks. A failed search (guard refusal, dead
	// provider) is recorded, not fatal: the other angles still carry the pass.
	perQ := make([][]researchHit, len(queries))
	failedQ := make([]string, len(queries))
	var swg sync.WaitGroup
	for i, q := range queries {
		swg.Add(1)
		go func(i int, q string) {
			defer swg.Done()
			out, err := researchCall(bctx, env, ws, map[string]any{"query": q, "limit": researchSearchLimit})
			switch {
			case err != nil:
				failedQ[i] = q + " — " + err.Error()
			default:
				hits := parseSearchListing(out)
				if len(hits) == 0 {
					failedQ[i] = q + " — no results"
					return
				}
				perQ[i] = hits
				emit("search", fmt.Sprintf("%q: %d results", q, len(hits)))
			}
		}(i, q)
	}
	swg.Wait()
	var perQuery [][]researchHit
	var searchFailed []string
	for i := range queries {
		if perQ[i] != nil {
			perQuery = append(perQuery, perQ[i])
		}
		if failedQ[i] != "" {
			searchFailed = append(searchFailed, failedQ[i])
		}
	}
	if len(perQuery) == 0 {
		// Every angle failed: that is not "found nothing" (a claim about the web) but "could not
		// look" (a claim about the toolchain) — an error, with the reasons the model can relay.
		return "", fmt.Errorf("research could not search for %q: %s", topic, strings.Join(searchFailed, "; "))
	}

	// 3) Fetch distinct pages, round-robin across the queries, until depth pages are read.
	cands := researchCandidates(perQuery)
	var pages []researchPage
	var pageFailed []string
	for _, c := range cands {
		if len(pages) >= depth || bctx.Err() != nil {
			break
		}
		out, err := researchCall(bctx, env, wf, map[string]any{"url": c.url, "max_chars": researchPageChars})
		if err != nil {
			pageFailed = append(pageFailed, c.url+" — "+err.Error())
			continue // a dead page must not kill the pass; the report will name it instead
		}
		finalURL, title, status := parseFetchHeader(out)
		if status > 0 && status/100 != 2 {
			// web_fetch returns error-page bodies with their status rather than failing; a 404
			// is not a source, and citing one would launder an error page into a finding.
			pageFailed = append(pageFailed, fmt.Sprintf("%s — HTTP %d", c.url, status))
			continue
		}
		env.Sources.NoteResult(out) // the run really saw these addresses, even if the report is later cut
		pages = append(pages, researchPage{url: finalURL, title: title, body: fetchBody(out)})
		emit("page", fmt.Sprintf("read %d/%d: %s", len(pages), depth, textutil.FirstNonEmpty(title, c.title)))
	}
	if len(pages) == 0 {
		// Honest empty: the searches answered but nothing could be read. No report is fabricated
		// from snippets — the model sees exactly what failed and can take over itself.
		var sb strings.Builder
		fmt.Fprintf(&sb, "Research on %q found nothing usable: the searches answered, but no page could be read.\nQueries used: %s\n", topic, strings.Join(queries, " | "))
		for _, f := range pageFailed {
			fmt.Fprintf(&sb, "Not read: %s\n", f)
		}
		for _, f := range searchFailed {
			fmt.Fprintf(&sb, "Search failed: %s\n", f)
		}
		sb.WriteString("Refine the topic and try once more, or read sources yourself with web_search + web_fetch.")
		return sb.String(), nil
	}

	// 4) Synthesise: the one main-model call. It sees the topic and the page texts, nothing else.
	emit("report", fmt.Sprintf("writing the report from %d page(s)", len(pages)))
	report, err := e.researchReport(cctx, topic, focus, pages)
	if err != nil {
		return "", fmt.Errorf("research read %d page(s) but could not write the report (the model call failed): %w", len(pages), err)
	}

	// 5) Assemble: report, then sources and failure notes — appended after the report cap so the
	// citations survive even a report that ran long.
	if r := []rune(report); len(r) > researchReportCap {
		report = string(r[:researchReportCap]) + "\n\n…[report truncated]"
	}
	var sb strings.Builder
	sb.WriteString(report)
	sb.WriteString("\n\nSources:\n")
	for i, p := range pages {
		fmt.Fprintf(&sb, "[%d] %s\n", i+1, researchSourceLine(p))
	}
	if len(pageFailed) > 0 {
		sb.WriteString("\nNot read (skipped):\n")
		for _, f := range pageFailed {
			fmt.Fprintf(&sb, "- %s\n", f)
		}
	}
	if len(searchFailed) > 0 {
		sb.WriteString("\nSearches that failed:\n")
		for _, f := range searchFailed {
			fmt.Fprintf(&sb, "- %s\n", f)
		}
	}
	// The footer is the part the caller relays about HOW the answer was made: what was read, what
	// was skipped, what was cut. Facts about the facts.
	fmt.Fprintf(&sb, "\n(research pass: %d page(s) read of %d candidate(s), depth %d, each source cut at %d chars", len(pages), len(cands), depth, researchPageChars)
	if len(pageFailed) > 0 {
		fmt.Fprintf(&sb, ", %d page(s) skipped", len(pageFailed))
	}
	sb.WriteString("; progress went to the run.research event stream, not the chat)\n")

	if r := []rune(sb.String()); len(r) > researchResultCap {
		return string(r[:researchResultCap]) + "\n\n…[research output truncated]", nil
	}
	return sb.String(), nil
}

// researchCall runs one already-registered tool with the per-call bound. Tool-to-tool calls
// bypass the runner's executor — its per-tool timeout, result caps and event emission do not
// apply here — so this supplies the timeout the executor would have; everything that lives
// inside the callee's own Run (netguard, guards, renderers) still applies.
func researchCall(ctx context.Context, env *tools.Env, t *tools.Tool, args map[string]any) (string, error) {
	b, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(ctx, researchPerCallTimeout)
	defer cancel()
	return t.Run(cctx, env, b)
}

// researchPlan turns the topic into a handful of concrete search queries with one cheap-model
// call. WHY the fallback: a slow, broken or unconfigured fast model must not stop research — the
// topic itself is a usable (if blunt) query, so the pass degrades to one search, not to an error.
func (e *Engine) researchPlan(ctx context.Context, topic string, focus []string) []string {
	var queries []string
	if e.LLM != nil {
		var plan struct {
			Queries []string `json:"queries"`
		}
		user := "TOPIC: " + topic + "\n"
		if len(focus) > 0 {
			user += "FOCUS ANGLES TO COVER:\n- " + strings.Join(focus, "\n- ") + "\n"
		}
		if err := e.LLM.CompleteJSON(ctx, e.LLM.ActionRef(ctx, "research_plan", "fast"), researchPlanPrompt, user, &plan); err == nil {
			seen := map[string]bool{}
			for _, q := range plan.Queries {
				q = strings.TrimSpace(q)
				if q == "" || seen[strings.ToLower(q)] { // models echo their favourites; duplicates waste the search budget
					continue
				}
				seen[strings.ToLower(q)] = true
				queries = append(queries, q)
				if len(queries) >= researchMaxQueries {
					break
				}
			}
		}
	}
	if len(queries) == 0 {
		queries = []string{topic}
	}
	return queries
}

// researchReport is the synthesis call: the main model gets the topic, the focus angles and the
// numbered page texts, and writes the report body. The tool — not the model — owns the source
// numbering and appends the Sources list, so a model that miscounts cannot silently re-point a
// citation at a page that was never read.
func (e *Engine) researchReport(ctx context.Context, topic string, focus []string, pages []researchPage) (string, error) {
	var sb strings.Builder
	sb.WriteString("TOPIC: " + topic + "\n")
	if len(focus) > 0 {
		sb.WriteString("FOCUS ANGLES:\n- " + strings.Join(focus, "\n- ") + "\n")
	}
	for i, p := range pages {
		fmt.Fprintf(&sb, "\nSOURCE %d — %s (%s)\n%s\n", i+1, p.title, p.url, p.body)
	}
	out, err := e.LLM.Complete(ctx, e.LLM.ActionRef(ctx, "research", "chat"), researchReportPrompt, sb.String(), false)
	if err != nil {
		return "", err
	}
	if s := strings.TrimSpace(out); s != "" {
		return s, nil
	}
	return "", errors.New("the model returned an empty report")
}

// searchListingRe matches web_search's numbered result lines (title, indented URL, indented
// snippet). research parses the reply rather than calling the search providers itself: the tool's
// Run is where the query guard, bookmark check and provider fallback live, and reusing its output
// keeps one code path. The shape is web_search's own formatter; bookmark hits (whose URL sits on
// the title line) and guard notes do not match.
var searchListingRe = regexp.MustCompile(`(?m)^\d+\. (.*)\n {3}(https?://\S+)\n {3}Snippet: (.*)$`)

// parseSearchListing reads the result URLs back out of a web_search reply.
func parseSearchListing(out string) []researchHit {
	var hits []researchHit
	for _, m := range searchListingRe.FindAllStringSubmatch(out, -1) {
		hits = append(hits, researchHit{title: strings.TrimSpace(m[1]), url: strings.TrimSpace(m[2])})
	}
	return hits
}

// parseFetchHeader reads web_fetch's provenance header (final URL after redirects, title, HTTP
// status) back out of its reply. research needs the status to drop error pages as sources, and
// the final URL and title to cite; parsing keeps web_fetch the one thing that formats pages.
// A missing status (0) is treated as unknown-but-usable: a format drift must not silently fail
// every page — a wrong page in the report is visible, a total failure is not.
func parseFetchHeader(out string) (finalURL, title string, status int) {
	head, _, _ := strings.Cut(out, "\n\n")
	for _, line := range strings.Split(head, "\n") {
		switch {
		case strings.HasPrefix(line, "URL: "):
			finalURL = strings.TrimSpace(strings.TrimPrefix(line, "URL: "))
		case strings.HasPrefix(line, "Status: "):
			status, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Status: ")))
		case strings.HasPrefix(line, "Title: "):
			title = strings.TrimSpace(strings.TrimPrefix(line, "Title: "))
		}
	}
	return finalURL, title, status
}

// fetchBody splits web_fetch's header from the page text: the header is provenance research has
// already extracted (URL, status, title); the body is what the synthesis model should read. The
// trailing "…[N more chars]" marker web_fetch appends stays — it tells the model the page was cut.
func fetchBody(out string) string {
	if _, body, ok := strings.Cut(out, "\n\n"); ok {
		return body
	}
	return out
}

// researchSourceLine renders one numbered source: the title when there is one, always the URL —
// the link is the citation of record, the title is a convenience.
func researchSourceLine(p researchPage) string {
	if p.title == "" {
		return p.url
	}
	return p.title + " — " + p.url
}

// researchCandidates flattens the per-query result lists into one fetch order: round-robin (the
// first hit of every query before any query's second hit) and deduplicated by URL. WHY interleave:
// depth is small and one query's top hits are near-clones of each other, so taking across the
// queries first spreads the few reads over the angles the plan chose. The order is deterministic —
// same inputs, same pages, every time.
func researchCandidates(perQuery [][]researchHit) []researchHit {
	var order []researchHit
	for round := 0; ; round++ {
		more := false
		for _, hits := range perQuery {
			if round < len(hits) {
				order = append(order, hits[round])
				more = true
			}
		}
		if !more {
			break
		}
	}
	seen := map[string]bool{}
	var out []researchHit
	for _, h := range order {
		k := researchURLKey(h.url)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, h)
	}
	return out
}

// researchURLKey normalises a candidate URL for dedupe: the scheme must be http(s), and the
// fragment is dropped (it is never sent to the server, so two fragment variants are one page).
// Query strings stay — they can be genuinely different pages.
func researchURLKey(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	u.Fragment = ""
	return u.String()
}
