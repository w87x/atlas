package synology

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"atlas/internal/settings"
)

// apiInfo is one entry of SYNO.API.Info's query response: where an API lives
// and the newest version it speaks.
type apiInfo struct {
	Path       string `json:"path"`
	MaxVersion int    `json:"maxVersion"`
}

// dsmClient is one authenticated DSM session. It is built per settings
// generation (see Service.client) and shared by every concurrent tool call.
type dsmClient struct {
	cfg  settings.Synology // url, account, password, timeouts… frozen at build
	base string            // cfg.URL, trailing slash trimmed
	hc   *http.Client      // shared keep-alive client (see newHTTPClient)
	// sim: the runtime sim lane — call() answers from fixtures (see sim.go).
	sim bool

	mu     sync.Mutex
	sid    string
	apiMap map[string]apiInfo // keyed by API name

	// defDest caches Download Station's configured default destination for
	// this session (one lookup per settings generation instead of per ds_add).
	defMu    sync.Mutex
	defDest  string
	defDestF bool // defDest is known

	// loginMu serializes re-authentication — see reLogin.
	loginMu sync.Mutex
}

func newDSMClient(cfg settings.Synology, base string, hc *http.Client) *dsmClient {
	return &dsmClient{cfg: cfg, base: base, hc: hc, apiMap: make(map[string]apiInfo)}
}

// requestTimeout is the per-request deadline applied on top of the caller's
// context (the shared client has none of its own).
func (c *dsmClient) requestTimeout() time.Duration {
	if c.cfg.TimeoutSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(c.cfg.TimeoutSeconds) * time.Second
}

// authInfo returns the discovered entry point for SYNO.API.Auth, with the
// known-good fallback for a DSM that didn't list it.
func (c *dsmClient) authInfo() apiInfo {
	if info, ok := c.apiMap["SYNO.API.Auth"]; ok && info.Path != "" {
		return info
	}
	return apiInfo{Path: "auth.cgi", MaxVersion: 6}
}

// sessionID returns the current SID ("" before the first login).
func (c *dsmClient) sessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sid
}

// discoverAPIs asks SYNO.API.Info where everything lives. DSM 7's own wording
// for a missing API is "no such API", and paths differ between versions, so
// asking first beats hard-coding; every call sites' fallback path remains for
// a DSM that doesn't answer the query at all.
func (c *dsmClient) discoverAPIs(ctx context.Context) error {
	query := strings.Join([]string{
		"SYNO.API.Auth",
		"SYNO.DownloadStation2.Task",
		"SYNO.DownloadStation2.Task.Complete",
		"SYNO.DownloadStation.Task",
		"SYNO.DownloadStation.Statistic",
		"SYNO.DownloadStation.Info",
		"SYNO.FileStation.List",
		"SYNO.FileStation.Sharing",
		"SYNO.FileStation.Upload",
		"SYNO.FileStation.CreateFolder",
		"SYNO.FileStation.Rename",
		"SYNO.FileStation.Delete",
		"SYNO.FileStation.CopyMove",
	}, ",")

	u := c.base + "/webapi/query.cgi?api=SYNO.API.Info&version=1&method=query&query=" + url.QueryEscape(query)
	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return sanitizeErr(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}

	var result struct {
		Success bool               `json:"success"`
		Data    map[string]apiInfo `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return err
	}
	if !result.Success {
		return errors.New("SYNO.API.Info query failed")
	}
	for k, v := range result.Data {
		c.apiMap[k] = v
	}
	return nil
}

// login opens the DSM session.
func (c *dsmClient) login(ctx context.Context) error {
	authInfo := c.authInfo()

	p := url.Values{
		"api":     {"SYNO.API.Auth"},
		"version": {fmt.Sprint(authInfo.MaxVersion)},
		"method":  {"login"},
		"account": {c.cfg.Account},
		"passwd":  {c.cfg.Password},
		"session": {"DownloadStation"},
		"format":  {"sid"},
	}

	u := c.base + "/webapi/" + authInfo.Path + "?" + p.Encode()
	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	// The login URL carries the password as a query parameter; a transport
	// failure returning the URL verbatim would put it in the tool output.
	resp, err := c.hc.Do(req)
	if err != nil {
		return sanitizeErr(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var result struct {
		Success bool `json:"success"`
		Data    struct {
			SID string `json:"sid"`
		} `json:"data"`
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return err
	}
	if !result.Success {
		return fmt.Errorf("login failed: %s [raw=%s]", dsmErrMsg("SYNO.API.Auth", result.Error.Code), strings.TrimSpace(string(body)))
	}
	c.mu.Lock()
	c.sid = result.Data.SID
	c.mu.Unlock()
	return nil
}

// reLogin re-authenticates, but only if nobody else already did so since
// staleSID was found to be invalid. A session expiring is usually noticed by
// several concurrent tool calls at once, and each was about to call login()
// independently — a burst of near-simultaneous logins from one IP looks like
// credential stuffing to DSM's Auto Block security feature, which can
// outright block the source IP (error 407, "blocked IP source"). Once that
// happens every call fails, including the login itself, until an admin
// clears the block in DSM's Control Panel — so this is worth avoiding even
// though each individual login would otherwise have succeeded. Serializing
// here means only the first caller actually re-authenticates; the rest see
// c.sid already changed and reuse it.
func (c *dsmClient) reLogin(ctx context.Context, staleSID string) error {
	c.loginMu.Lock()
	defer c.loginMu.Unlock()

	if current := c.sessionID(); current != staleSID {
		return nil // someone else already refreshed it while we waited
	}
	return c.login(ctx)
}

// logout ends the session. Failures are logged and swallowed: a stale
// session expires on its own, and this must never mask a caller's outcome.
func (c *dsmClient) logout(ctx context.Context) {
	c.mu.Lock()
	sid := c.sid
	c.sid = ""
	c.mu.Unlock()
	if sid == "" {
		return
	}

	authInfo := c.authInfo()
	p := url.Values{
		"api":     {"SYNO.API.Auth"},
		"version": {fmt.Sprint(authInfo.MaxVersion)},
		"method":  {"logout"},
		"session": {"DownloadStation"},
		"_sid":    {sid},
	}

	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/webapi/"+authInfo.Path+"?"+p.Encode(), nil)
	if err != nil {
		return
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		slog.Debug("synology: logout failed", "err", sanitizeErr(err))
		return
	}
	resp.Body.Close()
}

// ── central request helpers ────────────────────────────────────────────────

// dsmErrMsg maps a DSM error code to a human-readable message. Codes above
// ~100 are API-specific — the same number means something different
// depending on which API produced it (e.g. 403 is "2-step verification
// required" for SYNO.API.Auth's login, but "destination does not exist" for
// SYNO.DownloadStation.Task) — so apiName picks the right table.
func dsmErrMsg(apiName string, code int) string {
	switch code {
	case 100:
		return "unknown error (100)"
	case 101:
		return "invalid parameter (101)"
	case 102:
		return "no such API (102)"
	case 103:
		return "no such method (103)"
	case 105:
		return "no permission (105)"
	case 106:
		return "session timeout (106)"
	case 107:
		return "session interrupted (107)"
	case 119:
		return "invalid session (119)"
	}

	if apiName == "SYNO.API.Auth" {
		switch code {
		case 400:
			return "authentication failed — wrong password? (400)"
		case 401:
			return "account disabled (401)"
		case 402:
			return "permission denied (402)"
		case 403:
			return "2FA required (403)"
		case 404:
			return "2FA required — failed (404)"
		case 406:
			return "2FA enforced for this account (406)"
		case 407:
			return "blocked IP source (407) — DSM's Auto Block security feature has blocked this host's " +
				"address after too many login attempts. Every action will keep failing like this until an " +
				"admin clears it: DSM Control Panel → Security → Protection (Auto Block) → find the blocked " +
				"address and unblock it, or add it to the allow list"
		case 408:
			return "password expired, cannot be changed via this API (408)"
		case 409:
			return "password expired (409)"
		case 410:
			return "password must be changed (410)"
		}
	}

	if apiName == "SYNO.DownloadStation.Task" || apiName == "SYNO.DownloadStation2.Task" {
		switch code {
		case 400:
			return "file upload failed (400)"
		case 401:
			return "max number of tasks reached (401)"
		case 402:
			return "destination denied (402)"
		case 403:
			return "destination does not exist (403)"
		case 404:
			return "invalid task id (404)"
		case 405:
			return "invalid task action (405)"
		case 406:
			return "no default destination configured (406)"
		case 407:
			return "set destination failed (407)"
		case 408:
			return "file does not exist (408)"
		}
	}

	if apiName == "SYNO.FileStation.Upload" {
		switch code {
		case 1800:
			return "missing or mismatched Content-Length (1800)"
		case 1801:
			return "upload timed out waiting for data (1801)"
		case 1802:
			return "no filename in the last part of the request (1802)"
		case 1803:
			return "upload connection was cancelled (1803)"
		case 1804:
			return "file too large for the destination FAT filesystem (1804)"
		case 1805:
			return "destination file already exists — pass overwrite (1805)"
		}
	}

	return fmt.Sprintf("error code %d", code)
}

// isSessionErr returns true for codes that mean the session expired.
func isSessionErr(code int) bool {
	return code == 105 || code == 106 || code == 107 || code == 119
}

// sanitizeErr strips the URL out of a transport error. Go's http.Client wraps
// failures in *url.Error, which prints the full request URL — and DSM request
// URLs carry the password (login) or session id, neither of which belongs in
// tool output.
func sanitizeErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// apiPath returns the discovered path for the given API, falling back to def.
func (c *dsmClient) apiPath(apiName, def string) string {
	if info, ok := c.apiMap[apiName]; ok && info.Path != "" {
		return info.Path
	}
	return def
}

// apiVersion returns the discovered maxVersion for the given API, or def.
func (c *dsmClient) apiVersion(apiName string, def int) int {
	if info, ok := c.apiMap[apiName]; ok && info.MaxVersion > 0 {
		return info.MaxVersion
	}
	return def
}

// idempotent reports whether the request can be repeated without changing
// anything on the NAS — the ones worth one retry when a network hiccup kills
// the response. Anything that creates, mutates or deletes is excluded, as is
// login itself (a retry would double the login count Auto Block watches).
func idempotent(params url.Values) bool {
	switch params.Get("method") {
	case "list", "list_share", "status", "getinfo", "getconfig", "query":
		return true
	}
	return false
}

// doCall performs one GET against a DSM WEBAPI endpoint and returns the body
// and the DSM error code (0 on success). Transport errors are returned as-is
// for the caller to sanitize.
func (c *dsmClient) doCall(ctx context.Context, cgiPath string, params url.Values, sid string) ([]byte, int, error) {
	// Clone: the retry and session-retry paths reuse params, and _sid must
	// not leak back into the caller's values.
	p := make(url.Values, len(params)+1)
	for k, v := range params {
		p[k] = v
	}
	p.Set("_sid", sid)

	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout())
	defer cancel()
	u := c.base + "/webapi/" + cgiPath + "?" + p.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, 0, err
	}
	var hdr struct {
		Success bool `json:"success"`
		Error   struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &hdr)
	if !hdr.Success {
		return body, hdr.Error.Code, nil
	}
	return body, 0, nil
}

// call makes a GET request to a DSM WEBAPI endpoint. On session errors it
// re-logs in once (single-flight, see reLogin) and retries; on a network
// failure of an idempotent request it retries once.
func (c *dsmClient) call(ctx context.Context, cgiPath string, params url.Values) ([]byte, error) {
	if c.sim {
		return simDSMCall(c, params), nil
	}
	sid := c.sessionID()

	body, code, err := c.doCall(ctx, cgiPath, params, sid)
	if err != nil && idempotent(params) && ctx.Err() == nil {
		// One retry on a network hiccup for read-only requests: listing,
		// status and tree calls are the modal NAS queries, and a flaky LAN
		// link shouldn't surface as a tool failure when the same GET would
		// answer a moment later.
		if b, cc, e2 := c.doCall(ctx, cgiPath, params, sid); e2 == nil {
			body, code, err = b, cc, nil
		}
	}
	if err != nil {
		return nil, sanitizeErr(err)
	}
	if code != 0 && isSessionErr(code) {
		// re-login once
		if lerr := c.reLogin(ctx, sid); lerr != nil {
			return nil, fmt.Errorf("re-login failed: %w", lerr)
		}
		body, code, err = c.doCall(ctx, cgiPath, params, c.sessionID())
		if err != nil {
			return nil, sanitizeErr(err)
		}
	}
	if code != 0 {
		return nil, &dsmError{api: params.Get("api"), code: code, raw: strings.TrimSpace(string(body))}
	}
	return body, nil
}

// dsmError is a non-zero error code in an otherwise successful HTTP response.
// It carries the code so callers can react to specific ones (see callDS).
type dsmError struct {
	api  string
	code int
	raw  string
}

// Error's message includes the raw response because dsmErrMsg is a
// best-effort human-readable guess based on Synology's published error tables
// — it can be wrong (a per-API code space we haven't seen before, or one that
// overlaps a code we've mapped for a different API), and a bad guess here
// shouldn't hide the actual DSM error from the caller.
func (e *dsmError) Error() string {
	return fmt.Sprintf("DSM API error: %s [api=%s raw=%s]", dsmErrMsg(e.api, e.code), e.api, e.raw)
}

// dsAPI returns which DownloadStation Task API to use (DS2 preferred).
func (c *dsmClient) dsAPI() (apiName, cgiPath string, version int) {
	if _, ok := c.apiMap["SYNO.DownloadStation2.Task"]; ok {
		return "SYNO.DownloadStation2.Task",
			c.apiPath("SYNO.DownloadStation2.Task", "DownloadStation/entry.cgi"),
			c.apiVersion("SYNO.DownloadStation2.Task", 2)
	}
	return "SYNO.DownloadStation.Task",
		c.apiPath("SYNO.DownloadStation.Task", "DownloadStation/task.cgi"),
		c.apiVersion("SYNO.DownloadStation.Task", 3)
}

// isDS2 reports whether apiName is one of the DownloadStation2 APIs, whose
// parameters are encoded differently from DS1's — see jsonParam.
func isDS2(apiName string) bool {
	return strings.HasPrefix(apiName, "SYNO.DownloadStation2.")
}

// jsonParam encodes v the way the DownloadStation2 APIs expect their
// parameters: as JSON values rather than bare text. DS2 runs every request
// through entry.cgi, which JSON-decodes each parameter, so a task id list is
// `["dbid_1","dbid_2"]` and even a lone string is `"url"` — quotes included.
// DS1's task.cgi takes the same things as plain text (`dbid_1,dbid_2`, `url`),
// which is why every DS2 call site pairs this with a DS1 form; see callDS.
//
// HTML escaping is off, and that is load-bearing rather than cosmetic.
// encoding/json escapes &, < and > to \u0026, \u003c and \u003e by default,
// for safety when JSON is embedded in a web page. DSM does not decode those
// escapes: a magnet URI arrives with a literal \u0026 where each & belonged,
// which corrupts every parameter after the first — so ds_add on any magnet
// carrying &dn= or &tr= failed or added a mangled task. The characters must
// reach DSM as themselves.
func jsonParam(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	// Encode terminates each value with a newline; a URL query parameter must
	// not carry one.
	return strings.TrimRight(buf.String(), "\n")
}

// paramRejected reports whether code means "DSM didn't accept the shape of
// these parameters" — as opposed to a real failure like an unknown task id.
// DSM 7 releases disagree on how strictly entry.cgi applies DS2's JSON
// encoding: some accept the DS1-style plain form too, and at least some
// reject the JSON form on APIs that are nominally DS2. 101 is the generic
// "invalid parameter"; 120 is what DS2's create returns for a parameter it
// can't parse (most often destination).
func paramRejected(code int) bool {
	return code == 101 || code == 120
}

// callDS makes a DownloadStation request, falling back to altParams if DSM
// rejects params as malformed. Call sites pass the encoding the API's own
// documentation specifies as params, and the other dialect's encoding as
// altParams; the error returned on a double failure is always the first one,
// since that's the response to the request that should have been correct.
func (c *dsmClient) callDS(ctx context.Context, cgiPath string, params, altParams url.Values) ([]byte, error) {
	body, err := c.call(ctx, cgiPath, params)
	if err == nil || altParams == nil {
		return body, err
	}
	var apiErr *dsmError
	if !errors.As(err, &apiErr) || !paramRejected(apiErr.code) {
		return nil, err
	}
	altBody, altErr := c.call(ctx, cgiPath, altParams)
	if altErr != nil {
		return nil, err
	}
	slog.Debug("synology: DSM rejected the documented parameter encoding, fallback form worked",
		"api", params.Get("api"), "method", params.Get("method"), "first_error", err)
	return altBody, nil
}

// defaultDestination fetches Download Station's configured default
// destination shared folder via SYNO.DownloadStation.Info.getconfig, once per
// client (i.e. per settings generation): ds_add consults it on every call
// without a destination, and it cannot have changed between two calls of one
// session.
func (c *dsmClient) defaultDestination(ctx context.Context) (string, error) {
	c.defMu.Lock()
	defer c.defMu.Unlock()
	if c.defDestF {
		return c.defDest, nil
	}

	p := url.Values{
		"api":     {"SYNO.DownloadStation.Info"},
		"version": {fmt.Sprint(c.apiVersion("SYNO.DownloadStation.Info", 2))},
		"method":  {"getconfig"},
	}
	body, err := c.call(ctx, c.apiPath("SYNO.DownloadStation.Info", "DownloadStation/info.cgi"), p)
	if err != nil {
		return "", err
	}
	var result struct {
		Data struct {
			DefaultDestination string `json:"default_destination"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", err
	}
	c.defDest, c.defDestF = result.Data.DefaultDestination, true
	return c.defDest, nil
}

// dsListPageSize is a per-request cap both Task APIs accept. DS1 documents
// limit=-1 as "all", but that is DS1's convention and DS2 need not share it,
// so this pages explicitly rather than relying on either default.
const dsListPageSize = 500

// listTasks fetches every Download Station task, with the transfer and detail
// extras that ds_list reports on.
func (c *dsmClient) listTasks(ctx context.Context) ([]dsTask, error) {
	apiName, cgiPath, ver := c.dsAPI()

	// The two Task APIs want the additional-fields list in their own dialect:
	// a JSON array for DS2, comma-separated for DS1. Getting this wrong is
	// silent — DSM returns the tasks with the extras simply missing, so every
	// task reads as 0 B at 0% with no destination.
	additional := "transfer,detail"
	if isDS2(apiName) {
		additional = jsonParam([]string{"transfer", "detail"})
	}

	var out []dsTask
	reported := 0
	for offset := 0; ; {
		p := url.Values{
			"api":        {apiName},
			"version":    {fmt.Sprint(ver)},
			"method":     {"list"},
			"limit":      {fmt.Sprint(dsListPageSize)},
			"offset":     {fmt.Sprint(offset)},
			"additional": {additional},
		}
		body, err := c.call(ctx, cgiPath, p)
		if err != nil {
			return nil, err
		}
		var result struct {
			Data dsTaskList `json:"data"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return nil, err
		}

		page := result.Data.items()
		reported = result.Data.Total
		out = append(out, page...)
		// An empty page ends the loop whatever total says, so a total DSM
		// reports inconsistently can't spin here forever.
		if len(page) == 0 || len(out) >= reported {
			break
		}
		offset = len(out)
	}

	// DSM counting tasks this code couldn't read means the response shape
	// changed again. Say so: "no tasks" would be a wrong answer, not an empty
	// one, and it's the kind of wrong answer that looks like a working tool.
	if len(out) == 0 && reported > 0 {
		return nil, fmt.Errorf("DSM reports %d task(s) but none could be read from the %s response "+
			"— its task list is under an unexpected key", reported, apiName)
	}
	return out, nil
}

// fetchStatistic reads Download Station's current transfer speeds.
func (c *dsmClient) fetchStatistic(ctx context.Context) (dsStatistic, error) {
	p := url.Values{
		"api":     {"SYNO.DownloadStation.Statistic"},
		"version": {fmt.Sprint(c.apiVersion("SYNO.DownloadStation.Statistic", 1))},
		"method":  {"getinfo"},
	}
	body, err := c.call(ctx, c.apiPath("SYNO.DownloadStation.Statistic", "DownloadStation/statistic.cgi"), p)
	if err != nil {
		return dsStatistic{}, err
	}
	var result struct {
		Data dsStatistic `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return dsStatistic{}, err
	}
	return result.Data, nil
}

// upload performs a multipart/form-data POST per RFC 1867, as required by
// SYNO.FileStation.Upload: every field is its own part, and the file's
// binary content must be the last part or Synology rejects the request
// (which is why fields are written before the file part, deliberately not
// taking the map's iteration order for granted). The SID travels in the
// query string, not as a form field. On session errors it re-logs in once
// and retries, mirroring call().
func (c *dsmClient) upload(ctx context.Context, cgiPath string, fields map[string]string, filename string, content []byte) ([]byte, error) {
	if c.sim { // the upload lands nowhere: the success envelope is the answer
		return []byte(`{"success":true,"data":{}}`), nil
	}
	sid := c.sessionID()

	do := func(sid string) ([]byte, int, error) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, v := range fields {
			if err := w.WriteField(k, v); err != nil {
				return nil, 0, err
			}
		}
		fw, err := w.CreateFormFile("file", filename)
		if err != nil {
			return nil, 0, err
		}
		if _, err := fw.Write(content); err != nil {
			return nil, 0, err
		}
		if err := w.Close(); err != nil {
			return nil, 0, err
		}

		ctx, cancel := context.WithTimeout(ctx, c.requestTimeout())
		defer cancel()
		u := c.base + "/webapi/" + cgiPath + "?_sid=" + url.QueryEscape(sid)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, &buf)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Content-Type", w.FormDataContentType())

		resp, err := c.hc.Do(req)
		if err != nil {
			return nil, 0, sanitizeErr(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, 0, err
		}
		var hdr struct {
			Success bool `json:"success"`
			Error   struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &hdr)
		if !hdr.Success {
			return body, hdr.Error.Code, nil
		}
		return body, 0, nil
	}

	body, code, err := do(sid)
	if err != nil {
		return nil, err
	}
	if code != 0 && isSessionErr(code) {
		if lerr := c.reLogin(ctx, sid); lerr != nil {
			return nil, fmt.Errorf("re-login failed: %w", lerr)
		}
		body, code, err = do(c.sessionID())
		if err != nil {
			return nil, err
		}
	}
	if code != 0 {
		return nil, fmt.Errorf("DSM API error: %s [api=%s raw=%s]",
			dsmErrMsg(fields["api"], code), fields["api"], strings.TrimSpace(string(body)))
	}
	return body, nil
}
