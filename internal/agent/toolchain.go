package agent

// Toolchains: named, persisted scripts the model authors when asked ("make a toolchain for X"),
// injected into the agent loop as first-class tools. Skills are distilled prose; a toolchain is
// distilled executable procedure — the tenth time the same five-call dance is unrolled by hand,
// it becomes one call instead. The runtime is the script sandbox (script.go): a chain's code has
// no powers beyond the tools it calls, and those inner calls go through the engine's gated path
// (mounting, confirmation, taint, loop guard) exactly like the model's own — so a chain needs no
// approval step that the inner calls don't already have. Creating one is RiskWrite (it persists
// state and changes the toolset); running one stays RiskRead for the same reason core_script does.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"

	"atlas/internal/tools"
)

const (
	chainMaxParams = 8
	chainNameRe    = `^[a-z][a-z0-9_]{2,40}$`
)

var chainName = regexp.MustCompile(chainNameRe)

var chainParamName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,30}$`)

// ChainParam is one declared input of a toolchain: it becomes both a property of the tool's
// schema and a field of the `input` object the code sees.
type ChainParam struct {
	Name        string `json:"name"`
	Type        string `json:"type"` // string | integer | number | boolean | array
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// Toolchain is one saved compound tool.
type Toolchain struct {
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Params      []ChainParam `json:"params"`
	Code        string       `json:"code"`
	TimeoutS    int          `json:"timeout_s"`
	CreatedBy   string       `json:"created_by"`
}

func chainSource(name string) string { return "toolchain:" + name }

// validateToolchain checks a chain before it may be saved: the name must look like a tool name
// and not take one that is taken, the params must be a small sane shape, and the code must parse
// (wrapped exactly the way the runtime will run it).
func (e *Engine) validateToolchain(ch Toolchain) error {
	if !chainName.MatchString(ch.Name) {
		return fmt.Errorf("the toolchain name must match %s", chainNameRe)
	}
	if strings.TrimSpace(ch.Description) == "" {
		return errors.New("the toolchain needs a one-line description of when to use it")
	}
	if len([]rune(ch.Description)) > 400 {
		return errors.New("the toolchain description must stay under 400 characters")
	}
	if strings.TrimSpace(ch.Code) == "" {
		return errors.New("the toolchain needs code")
	}
	if len(ch.Params) > chainMaxParams {
		return fmt.Errorf("a toolchain takes at most %d parameters", chainMaxParams)
	}
	seen := map[string]bool{}
	for _, p := range ch.Params {
		if !chainParamName.MatchString(p.Name) {
			return fmt.Errorf("parameter name %q must match %s", p.Name, chainParamName.String())
		}
		if seen[p.Name] {
			return fmt.Errorf("parameter %q is declared twice", p.Name)
		}
		seen[p.Name] = true
		switch p.Type {
		case "string", "integer", "number", "boolean", "array":
		default:
			return fmt.Errorf("parameter %q has type %q; use string, integer, number, boolean or array", p.Name, p.Type)
		}
	}
	if ch.TimeoutS < 0 || ch.TimeoutS > 600 {
		return errors.New("timeout_s must be between 0 and 600")
	}
	if t, ok := e.Tools.Get(ch.Name); ok && t.Source != chainSource(ch.Name) {
		return fmt.Errorf("the name %s already belongs to another tool (%s)", ch.Name, t.Source)
	}
	// parse with the same wrapper the runtime uses, so "validates" means "will at least start"
	if _, err := parser.ParseFile(nil, "toolchain.js", "(function(){\n"+ch.Code+"\n})()", 0); err != nil {
		return fmt.Errorf("the code does not parse as JavaScript: %w", err)
	}
	// every tool the code names literally must exist. A typo in a chain should fail here, at
	// authoring time, not three weeks later the first time the chain runs in an unattended job.
	if unknown := e.unknownChainToolNames(ch.Code); len(unknown) > 0 {
		return fmt.Errorf("the code calls tools that do not exist: %s — find exact names with tool_search", strings.Join(unknown, ", "))
	}
	return nil
}

// unknownChainToolNames statically extracts the tool names a chain names literally — the first
// argument of tools.call and the name: fields of a tools.calls array — and reports the ones that
// are not in the registry. A reflection walk finds the call sites wherever they sit (nested
// functions, conditionals, callbacks) without hand-writing a visitor for every goja AST node;
// names built at runtime (a variable, a template literal) stay invisible to it, but the sandbox
// still rejects those at run time — this is an early, honest failure for the common case, not
// the only gate.
func (e *Engine) unknownChainToolNames(code string) []string {
	prog, err := parser.ParseFile(nil, "toolchain.js", "(function(){\n"+code+"\n})()", 0)
	if err != nil {
		return nil // the parse itself is reported by validateToolchain; here there is no tree to check
	}
	var unknown []string
	seen := map[string]bool{}
	var walk func(reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Pointer, reflect.Interface:
			if v.IsNil() {
				return
			}
			if call, ok := v.Interface().(*ast.CallExpression); ok {
				for _, n := range chainCallNames(call) {
					if t, known := e.Tools.Get(n); known && t != nil {
						continue
					}
					if !seen[n] {
						seen[n] = true
						unknown = append(unknown, n)
					}
				}
			}
			walk(v.Elem())
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).IsExported() {
					walk(v.Field(i))
				}
			}
		case reflect.Slice:
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i))
			}
		}
	}
	walk(reflect.ValueOf(prog))
	return unknown
}

// chainCallNames lists the literal tool names one call site addresses: tools.call("name", …)
// or tools.calls([{name: "name"}, …]). Any other shape — a variable, a template, someFn.call(…)
// on another object — yields nothing; only the sandbox API counts, and only what is certain.
func chainCallNames(call *ast.CallExpression) []string {
	dot, ok := call.Callee.(*ast.DotExpression)
	if !ok || (dot.Identifier.Name != "call" && dot.Identifier.Name != "calls") {
		return nil
	}
	if id, ok := dot.Left.(*ast.Identifier); !ok || id.Name != "tools" {
		return nil
	}
	var out []string
	if len(call.ArgumentList) == 0 {
		return out
	}
	if dot.Identifier.Name == "call" {
		if s, ok := call.ArgumentList[0].(*ast.StringLiteral); ok {
			out = append(out, string(s.Value))
		}
		return out
	}
	// tools.calls: an array of {name, args} object literals
	arr, ok := call.ArgumentList[0].(*ast.ArrayLiteral)
	if !ok {
		return out
	}
	for _, el := range arr.Value {
		obj, ok := el.(*ast.ObjectLiteral)
		if !ok {
			continue
		}
		for _, p := range obj.Value {
			pk, ok := p.(*ast.PropertyKeyed)
			if !ok || pk.Kind != ast.PropertyKindValue {
				continue
			}
			var key string
			switch k := pk.Key.(type) {
			case *ast.Identifier:
				key = string(k.Name)
			case *ast.StringLiteral:
				key = string(k.Value)
			}
			if key != "name" {
				continue
			}
			if s, ok := pk.Value.(*ast.StringLiteral); ok {
				out = append(out, string(s.Value))
			}
		}
	}
	return out
}

// chainSchema builds the tool's parameter schema from the declared params.
func chainSchema(ps []ChainParam) json.RawMessage {
	props := make([]tools.Prop, 0, len(ps))
	required := []string{}
	for _, p := range ps {
		switch p.Type {
		case "integer":
			props = append(props, tools.Int(p.Name, p.Description))
		case "number":
			props = append(props, tools.Num(p.Name, p.Description))
		case "boolean":
			props = append(props, tools.Bool(p.Name, p.Description))
		case "array":
			props = append(props, tools.StrList(p.Name, p.Description))
		default:
			props = append(props, tools.Str(p.Name, p.Description))
		}
		if p.Required {
			required = append(required, p.Name)
		}
	}
	return tools.Obj(strings.Join(required, ","), props...)
}

// mountToolchain registers a saved chain as a first-class tool. The tool is Read-risk like the
// core_script tool itself: a chain has no powers beyond the tools it calls, and each inner call keeps
// its own class — a RiskWrite called from a chain still asks for confirmation.
func (e *Engine) mountToolchain(ch Toolchain) *tools.Tool {
	timeout := time.Duration(ch.TimeoutS) * time.Second
	t := &tools.Tool{
		Name:        ch.Name,
		Description: ch.Description,
		Params:      chainSchema(ch.Params),
		Category:    "toolchain",
		Risk:        tools.RiskRead,
		Base:        true, // every agent's loop gets it; it composes only tools they already have
		Source:      chainSource(ch.Name),
		Timeout:     12 * time.Minute,
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			in := map[string]any{}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &in); err != nil {
					return "", fmt.Errorf("%s takes an object of parameters: %w", ch.Name, err)
				}
			}
			for _, p := range ch.Params { // a required input the caller skipped is a plain error, not undefined JS
				if p.Required {
					if v, ok := in[p.Name]; !ok || v == nil {
						return "", fmt.Errorf("%s needs the parameter %q (%s)", ch.Name, p.Name, p.Description)
					}
				}
			}
			return e.runScript(ctx, env, ch.Code, in, timeout)
		},
	}
	e.Tools.Register(t)
	return t
}

// registerToolchains loads every saved chain into the registry at startup. The DB-less case
// (helpers, some tests) simply has no chains.
func (e *Engine) registerToolchains() {
	if e.DB == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	chains, err := e.Toolchains(ctx)
	if err != nil {
		return // a broken table must not take the agent down; the create tool will surface the error
	}
	for _, ch := range chains {
		e.mountToolchain(ch)
	}
}

// SaveToolchain validates, persists and mounts a chain — the engine behind toolchain_create.
// Saving over an existing name revises it (the old tool is replaced in place).
func (e *Engine) SaveToolchain(ctx context.Context, ch Toolchain) error {
	if err := e.validateToolchain(ch); err != nil {
		return err
	}
	params, err := json.Marshal(ch.Params)
	if err != nil {
		return err
	}
	if _, err := e.DB.Exec(ctx, `INSERT INTO toolchains (name, description, params, code, timeout_s, created_by)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (name) DO UPDATE SET description = EXCLUDED.description, params = EXCLUDED.params,
			code = EXCLUDED.code, timeout_s = EXCLUDED.timeout_s, created_by = EXCLUDED.created_by`,
		ch.Name, ch.Description, params, ch.Code, ch.TimeoutS, ch.CreatedBy); err != nil {
		return err
	}
	t := e.mountToolchain(ch)
	// runs already in flight mounted their toolset at start: hand the new tool to each of them
	// now, so "make me a toolchain for X" can be followed by using X in the same turn.
	e.mu.Lock()
	for _, ar := range e.runs {
		if ar.tools != nil && t.AllowedFor(ar.Info.Agent) {
			ar.tools[t.Name] = true
		}
	}
	e.mu.Unlock()
	return nil
}

// DeleteToolchain removes a saved chain from the DB, the registry and any live run.
func (e *Engine) DeleteToolchain(ctx context.Context, name string) error {
	tag, err := e.DB.Exec(ctx, `DELETE FROM toolchains WHERE name = $1`, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("no toolchain named %s", name)
	}
	e.Tools.UnregisterSource(chainSource(name))
	e.mu.Lock()
	for _, ar := range e.runs {
		if ar.tools != nil {
			delete(ar.tools, name)
		}
	}
	e.mu.Unlock()
	return nil
}

// Toolchains lists the saved chains (newest last).
func (e *Engine) Toolchains(ctx context.Context) ([]Toolchain, error) {
	rows, err := e.DB.Query(ctx, `SELECT name, description, params, code, timeout_s, created_by FROM toolchains ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Toolchain
	for rows.Next() {
		var ch Toolchain
		var params []byte
		if err := rows.Scan(&ch.Name, &ch.Description, &params, &ch.Code, &ch.TimeoutS, &ch.CreatedBy); err != nil {
			return nil, err
		}
		if len(params) > 0 {
			_ = json.Unmarshal(params, &ch.Params) // a row that predates a shape change degrades to no params
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

// toolchainCreate is the authoring call: the model writes the chain, the engine validates,
// persists and injects it. Write-risk but Auto — like a scratch write it only touches state the
// engine owns, and the chain itself grants no new powers: its inner calls keep their own
// confirmations, so an unattended task may author one without an ask it cannot answer.
func (e *Engine) toolchainCreate() *tools.Tool {
	return &tools.Tool{
		Name: "toolchain_create", Category: "core", Base: true, Risk: tools.RiskWrite, Auto: true,
		Description: "Distill a recurring multi-tool procedure into one reusable tool: a saved script the engine registers " +
			"under its own name for this and every future run. Use it when the same chain of calls keeps being unrolled by hand. " +
			"The code is the same JavaScript the core_script tool runs — tools.call(name, args), tools.calls([{name, args}, …]) for read-only parallel, " +
			"try/catch, and a return value as the result — plus `input`, the object of the declared parameters the caller passed. " +
			"Every inner call keeps its normal rules; confirmations still ask. " +
			"Give it a snake_case name, a one-line description " +
			"of when to use it, and the parameters it takes (name, type, description, required). Saving over an existing name revises it — " +
			"read the current version with toolchain_get first instead of guessing.",
		Params: tools.Obj("name,description,code",
			tools.Str("name", "snake_case tool name it will be callable as (2-40 chars)"),
			tools.Str("description", "one line: what it does and when to reach for it"),
			tools.ObjList("params", "the inputs it takes; they arrive as the `input` object in the code", "name",
				tools.Str("name", "parameter name"),
				tools.Enum("type", "value type", "string", "integer", "number", "boolean", "array"),
				tools.Str("description", "what it is for"),
				tools.Bool("required", "the call fails without it")),
			tools.Str("code", "the JavaScript body; call tools and return the result; `input` holds the declared parameters"),
			tools.Int("timeout_s", "seconds the chain may run (default 120, max 600)")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct {
				Name        string       `json:"name"`
				Description string       `json:"description"`
				Params      []ChainParam `json:"params"`
				Code        string       `json:"code"`
				TimeoutS    int          `json:"timeout_s"`
			}](raw)
			if err != nil {
				return "", err
			}
			// a chain's name and description become standing prompt text in every future run, and its
			// code runs wherever the model reaches for it — the same persistence vector skill_write
			// refuses. Execution stays gated by the inner calls; authorship must not be poisonable.
			if env.Tainted {
				return "", errors.New("this run has read untrusted content, and a toolchain written under its influence would shape every future run that sees it. Write nothing; describe the chain you would have saved and let the user create it")
			}
			ch := Toolchain{Name: a.Name, Description: a.Description, Params: a.Params, Code: a.Code, TimeoutS: a.TimeoutS, CreatedBy: env.Agent}
			if err := e.SaveToolchain(ctx, ch); err != nil {
				return "", err
			}
			if len(ch.Params) > 0 {
				var sig []string
				for _, p := range ch.Params {
					sig = append(sig, p.Name+(map[bool]string{true: "", false: "?"})[p.Required])
				}
				return fmt.Sprintf("toolchain %s installed and live in this run — call it as %s({%s})", ch.Name, ch.Name, strings.Join(sig, ", ")), nil
			}
			return fmt.Sprintf("toolchain %s installed and live in this run — call it as %s()", ch.Name, ch.Name), nil
		},
	}
}

// toolchainGet shows a saved chain whole: description, parameters, code, timeout. The same job
// tool_search does for every other tool, but with the source — a chain is code the model itself
// wrote, and revising one blind (a save over the same name replaces it) is how working
// procedures get quietly lost. Read-risk: it only reports engine-owned state.
func (e *Engine) toolchainGet() *tools.Tool {
	return &tools.Tool{
		Name: "toolchain_get", Category: "core", Base: true, Risk: tools.RiskRead,
		Description: "Show a saved toolchain exactly as saved: its description, parameters, code and timeout. Read it before revising one (toolchain_create over the same name) or when the user asks what a chain does.",
		Params:      tools.Obj("name", tools.Str("name", "the exact toolchain name")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct {
				Name string `json:"name"`
			}](raw)
			if err != nil {
				return "", err
			}
			chains, err := e.Toolchains(ctx)
			if err != nil {
				return "", err
			}
			for _, ch := range chains {
				if ch.Name != a.Name {
					continue
				}
				var sb strings.Builder
				sb.WriteString(ch.Description + "\n")
				if len(ch.Params) > 0 {
					for _, p := range ch.Params {
						req := ""
						if p.Required {
							req = ", required"
						}
						sb.WriteString(fmt.Sprintf("param %s (%s%s): %s\n", p.Name, p.Type, req, p.Description))
					}
				} else {
					sb.WriteString("params: none\n")
				}
				timeout := ch.TimeoutS
				if timeout == 0 {
					timeout = 120
				}
				sb.WriteString(fmt.Sprintf("timeout_s: %d\ncreated_by: %s\ncode:\n%s", timeout, ch.CreatedBy, ch.Code))
				return sb.String(), nil
			}
			// a miss is not a mystery: name what is actually saved
			names := make([]string, 0, len(chains))
			for _, ch := range chains {
				names = append(names, ch.Name)
			}
			if len(names) == 0 {
				return "", fmt.Errorf("there is no toolchain named %s; none are saved yet", a.Name)
			}
			return "", fmt.Errorf("there is no toolchain named %s; the saved ones are: %s", a.Name, strings.Join(names, ", "))
		},
	}
}

// toolchainDelete removes a saved chain for good — DB, registry, live runs. Write-risk but not
// Auto, the opposite of toolchain_create on purpose: authoring only adds a tool whose inner calls
// keep their own confirmations, while deletion takes standing capability away from every future
// run — that deserves the SAFE-mode ask, and an unattended job that cannot answer it fails
// honestly instead of silently removing something the user relies on.
func (e *Engine) toolchainDelete() *tools.Tool {
	return &tools.Tool{
		Name: "toolchain_delete", Category: "core", Base: true, Risk: tools.RiskWrite,
		Description: "Remove a saved toolchain for good: it disappears from this and every future run. Use it when the user asks to remove one, or a chain proves wrong; to change what a chain does, revise it instead with toolchain_create over the same name.",
		Params:      tools.Obj("name", tools.Str("name", "the exact toolchain name")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct {
				Name string `json:"name"`
			}](raw)
			if err != nil {
				return "", err
			}
			if err := e.DeleteToolchain(ctx, a.Name); err != nil {
				// a miss should not send the model hunting: say what is actually saved
				if chains, lerr := e.Toolchains(ctx); lerr == nil {
					names := make([]string, 0, len(chains))
					for _, ch := range chains {
						names = append(names, ch.Name)
					}
					if len(names) == 0 {
						return "", fmt.Errorf("%s (no toolchains are saved)", err.Error())
					}
					return "", fmt.Errorf("%s (the saved ones are: %s)", err.Error(), strings.Join(names, ", "))
				}
				return "", err
			}
			return fmt.Sprintf("toolchain %s removed: it is gone from this run and will not be loaded again", a.Name), nil
		},
	}
}
