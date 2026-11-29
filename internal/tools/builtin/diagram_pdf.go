package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	"atlas/internal/tools"
	"github.com/go-pdf/fpdf"
	pdfread "github.com/ledongthuc/pdf"
)

type diagramNode struct {
	ID    string  `json:"id"`
	Label string  `json:"label"`
	Shape string  `json:"shape"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
}
type diagramEdge struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Label string `json:"label"`
}
type diagramInput struct {
	Title string        `json:"title"`
	Nodes []diagramNode `json:"nodes"`
	Edges []diagramEdge `json:"edges"`
}

// diagram renders only fixed SVG elements and escaped text. The companion mxGraph is editable in draw.io.
func diagram(a diagramInput) ([]byte, []byte, error) {
	if len(a.Nodes) == 0 || len(a.Nodes) > 60 || len(a.Edges) > 120 {
		return nil, nil, fmt.Errorf("provide 1–60 nodes and at most 120 edges")
	}
	nodes := map[string]diagramNode{}
	width, height := 400.0, 220.0
	for i, n := range a.Nodes {
		n.ID = strings.TrimSpace(n.ID)
		if n.ID == "" || len(n.ID) > 80 || len(n.Label) > 200 || nodes[n.ID].ID != "" {
			return nil, nil, fmt.Errorf("nodes need unique IDs and labels up to 200 bytes")
		}
		if n.X == 0 && n.Y == 0 {
			n.X = float64(i%3)*240 + 40
			n.Y = float64(i/3)*130 + 60
		}
		if n.X < 0 || n.Y < 0 || n.X > 5000 || n.Y > 5000 || math.IsNaN(n.X) || math.IsNaN(n.Y) {
			return nil, nil, fmt.Errorf("node coordinates must be between 0 and 5000")
		}
		nodes[n.ID] = n
		a.Nodes[i] = n
		width = math.Max(width, n.X+270)
		height = math.Max(height, n.Y+120)
	}
	var svg, dx strings.Builder
	fmt.Fprintf(&svg, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" viewBox="0 0 %.0f %.0f"><rect width="100%%" height="100%%" fill="#f8fafc"/><defs><marker id="arrow" markerWidth="8" markerHeight="8" refX="7" refY="4" orient="auto"><path d="M0 0 L8 4 L0 8z" fill="#52677d"/></marker></defs>`, width, height, width, height)
	dx.WriteString(`<mxfile><diagram name="Diagram"><mxGraphModel><root><mxCell id="0"/><mxCell id="1" parent="0"/>`)
	for i, e := range a.Edges {
		from, ok := nodes[e.From]
		if !ok {
			return nil, nil, fmt.Errorf("unknown edge source %q", e.From)
		}
		to, ok := nodes[e.To]
		if !ok {
			return nil, nil, fmt.Errorf("unknown edge target %q", e.To)
		}
		if len(e.Label) > 200 {
			return nil, nil, fmt.Errorf("edge label too long")
		}
		x1, y1, x2, y2 := from.X+90, from.Y+40, to.X+90, to.Y+40
		vx, vy := x2-x1, y2-y1
		if e.From == e.To {
			fmt.Fprintf(&svg, `<path d="M %.0f %.0f C %.0f %.0f %.0f %.0f %.0f %.0f" fill="none" stroke="#52677d" stroke-width="2" marker-end="url(#arrow)"/><text x="%.0f" y="%.0f" font-family="sans-serif" font-size="12" fill="#334155">%s</text>`, from.X+178, from.Y+20, from.X+250, from.Y-15, from.X+250, from.Y+95, from.X+178, from.Y+60, from.X+195, from.Y+12, xmlText(e.Label))
		} else {
			if vx == 0 && vy == 0 {
				return nil, nil, fmt.Errorf("overlapping node centers are not supported")
			}
			scale := math.Min(90/math.Max(math.Abs(vx), 0.001), 40/math.Max(math.Abs(vy), 0.001))
			x1, y1, x2, y2 = x1+vx*scale, y1+vy*scale, x2-vx*scale, y2-vy*scale
			fmt.Fprintf(&svg, `<line x1="%.0f" y1="%.0f" x2="%.0f" y2="%.0f" stroke="#52677d" stroke-width="2" marker-end="url(#arrow)"/><text x="%.0f" y="%.0f" text-anchor="middle" font-family="sans-serif" font-size="12" fill="#334155">%s</text>`, x1, y1, x2, y2, (x1+x2)/2, (y1+y2)/2-5, xmlText(e.Label))
		}
		fmt.Fprintf(&dx, `<mxCell id="e%d" value="%s" edge="1" parent="1" source="n%d" target="n%d" style="endArrow=block;html=0;"><mxGeometry relative="1" as="geometry"/></mxCell>`, i, xmlText(e.Label), nodeIndex(a.Nodes, e.From), nodeIndex(a.Nodes, e.To))
	}
	for i, n := range a.Nodes {
		shape := "rounded=1;"
		if n.Shape == "diamond" {
			shape = "rhombus;"
		} else if n.Shape == "ellipse" {
			shape = "ellipse;"
		}
		if n.Shape == "ellipse" {
			fmt.Fprintf(&svg, `<ellipse cx="%.0f" cy="%.0f" rx="90" ry="40" fill="#e0edff" stroke="#3565a1" stroke-width="2"/>`, n.X+90, n.Y+40)
		} else if n.Shape == "diamond" {
			fmt.Fprintf(&svg, `<polygon points="%.0f,%.0f %.0f,%.0f %.0f,%.0f %.0f,%.0f" fill="#e0edff" stroke="#3565a1" stroke-width="2"/>`, n.X+90, n.Y, n.X+180, n.Y+40, n.X+90, n.Y+80, n.X, n.Y+40)
		} else {
			fmt.Fprintf(&svg, `<rect x="%.0f" y="%.0f" width="180" height="80" rx="12" fill="#e0edff" stroke="#3565a1" stroke-width="2"/>`, n.X, n.Y)
		}
		lines := diagramLabelLines(n.Label)
		size, leading := 13.0, 15.0
		if len(lines) > 3 {
			size, leading = 9, 10
		}
		fmt.Fprintf(&svg, `<text x="%.0f" y="%.0f" text-anchor="middle" dominant-baseline="middle" font-family="sans-serif" font-size="%.0f" fill="#172b47">`, n.X+90, n.Y+40-float64(len(lines)-1)*leading/2, size)
		for i, line := range lines {
			dy := 0.0
			if i > 0 {
				dy = leading
			}
			fmt.Fprintf(&svg, `<tspan x="%.0f" dy="%.0f">%s</tspan>`, n.X+90, dy, xmlText(line))
		}
		svg.WriteString(`</text>`)
		fmt.Fprintf(&dx, `<mxCell id="n%d" value="%s" vertex="1" parent="1" style="%shtml=0;whiteSpace=wrap;"><mxGeometry x="%.0f" y="%.0f" width="180" height="80" as="geometry"/></mxCell>`, i, xmlText(n.Label), shape, n.X, n.Y)
	}
	svg.WriteString(`</svg>`)
	dx.WriteString(`</root></mxGraphModel></diagram></mxfile>`)
	return []byte(svg.String()), []byte(dx.String()), nil
}
func diagramLabelLines(s string) []string {
	words := strings.Fields(s)
	var lines []string
	line := ""
	flush := func() {
		if line != "" {
			lines = append(lines, line)
			line = ""
		}
	}
	for _, word := range words {
		r := []rune(word)
		for len(r) > 22 {
			flush()
			lines = append(lines, string(r[:22]))
			r = r[22:]
		}
		word = string(r)
		if word == "" {
			continue
		}
		if line != "" && len([]rune(line))+1+len(r) > 22 {
			flush()
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	flush()
	if len(lines) == 0 {
		return []string{""}
	}
	if len(lines) > 7 {
		lines = lines[:7]
		lines[6] += "…"
	}
	return lines
}
func xmlText(s string) string {
	return html.EscapeString(strings.Map(func(r rune) rune {
		if r == 9 || r == 10 || r == 13 || r >= 32 {
			return r
		}
		return -1
	}, s))
}
func nodeIndex(ns []diagramNode, id string) int {
	for i, n := range ns {
		if n.ID == id {
			return i
		}
	}
	return -1
}

func registerDiagramPDF(reg *tools.Registry, d Deps) {
	reg.Register(&tools.Tool{Name: "diagram_create", Category: "files", Base: true, Risk: tools.RiskWrite, Auto: true, Description: "Create an editable draw.io vector diagram and an SVG preview. Put the returned [diagram:N] and [file:N] markers in your reply. Nodes can specify x,y coordinates, otherwise a grid is used.", Params: tools.Obj("title,nodes", tools.Str("title", "Diagram title"), tools.ObjList("nodes", "Nodes", "id,label", tools.Str("id", "Unique ID"), tools.Str("label", "Short label"), tools.Enum("shape", "Shape", "rectangle", "ellipse", "diamond"), tools.Num("x", "Horizontal position"), tools.Num("y", "Vertical position")), tools.ObjList("edges", "Directed connections", "from,to", tools.Str("from", "Source ID"), tools.Str("to", "Target ID"), tools.Str("label", "Optional label"))), Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
		a, err := tools.Decode[diagramInput](raw)
		if err != nil {
			return "", err
		}
		svg, dx, err := diagram(a)
		if err != nil {
			return "", err
		}
		name := safeName(a.Title)
		if name == "artifact.txt" {
			name = "diagram"
		}
		s, err := SaveArtifactOpts(ctx, d, name+".svg", "image/svg+xml", svg, env.Agent, ArtifactOpts{Tainted: env.Tainted, SessionID: env.SessionID})
		if err != nil {
			return "", err
		}
		x, err := SaveArtifactOpts(ctx, d, name+".drawio", "application/vnd.jgraph.mxfile", dx, env.Agent, ArtifactOpts{Tainted: env.Tainted, SessionID: env.SessionID})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Diagram: [diagram:%d]\nEditable draw.io: [file:%d]", s.ID, x.ID), nil
	}})
	reg.Register(&tools.Tool{Name: "pdf_create", Category: "files", Base: true, Risk: tools.RiskWrite, Auto: true, Description: "Create a downloadable PDF document from a title and plain text. Supports Unicode and automatically wraps text. Put the returned [file:N] marker in your reply.", Params: tools.Obj("title,content", tools.Str("title", "Document title"), tools.Str("content", "Document body, paragraphs separated by newlines")), Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
		a, err := tools.Decode[struct{ Title, Content string }](raw)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(a.Content) == "" || len(a.Content) > 200000 {
			return "", fmt.Errorf("content must be 1–200000 bytes")
		}
		data, err := makePDF(a.Title, a.Content)
		if err != nil {
			return "", err
		}
		name := safeName(a.Title)
		if name == "artifact.txt" {
			name = "document"
		}
		art, err := SaveArtifactOpts(ctx, d, name+".pdf", "application/pdf", data, env.Agent, ArtifactOpts{Tainted: env.Tainted, SessionID: env.SessionID})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("PDF document: [file:%d]", art.ID), nil
	}})

	reg.Register(&tools.Tool{Name: "pdf_read", Category: "files", Base: true, Risk: tools.RiskRead, Description: "Extract selectable text from a PDF artifact by id or a local PDF file by path. Reads text, not scanned images; use offset to page through long documents.", Params: tools.Obj("", tools.Int("id", "PDF artifact ID"), tools.Str("path", "local PDF path, alternative to id"), tools.Int("offset", "Character offset")), Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (out string, err error) {
		defer func() {
			if recover() != nil {
				out = ""
				err = fmt.Errorf("could not parse PDF")
			}
		}()
		a, err := tools.Decode[struct {
			ID     int64  `json:"id"`
			Path   string `json:"path"`
			Offset int    `json:"offset"`
		}](raw)
		if err != nil {
			return "", err
		}
		if (a.ID > 0) == (strings.TrimSpace(a.Path) != "") {
			return "", fmt.Errorf("provide exactly one of id or path")
		}
		var path string
		if a.ID > 0 {
			art, err := GetArtifact(ctx, d.DB, a.ID)
			if err != nil {
				return "", err
			}
			if art.Tainted && env.Taint != nil {
				env.Taint()
			}
			path = art.Path
		} else {
			var err error
			path, err = d.resolve(ctx, a.Path)
			if err != nil {
				return "", err
			}
			if err = d.canReadTurn(ctx, env, "pdf_read", path); err != nil {
				return "", err
			}
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if info.Size() > 20<<20 {
			return "", fmt.Errorf("PDF exceeds 20 MB")
		}
		f, reader, err := pdfread.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if reader.NumPage() > 100 {
			return "", fmt.Errorf("PDF exceeds 100 pages")
		}
		text, err := reader.GetPlainText()
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(io.LimitReader(text, (2<<20)+1))
		if err != nil {
			return "", err
		}
		truncated := len(data) > 2<<20
		if truncated {
			data = data[:2<<20]
		}
		r := []rune(string(data))
		if a.Offset < 0 || a.Offset > len(r) {
			return "", fmt.Errorf("invalid offset")
		}
		end := min(len(r), a.Offset+16000)
		out = string(r[a.Offset:end])
		if end < len(r) {
			out += fmt.Sprintf("\n[continue with offset=%d]", end)
		} else if truncated {
			out += "\n[Text exceeds the 2 MB extraction limit.]"
		}
		if out == "" {
			out = "No selectable text found; this may be a scanned PDF."
		}
		return out, nil
	}})

}
func makePDF(title, body string) ([]byte, error) {
	font := ""
	for _, p := range []string{"/System/Library/Fonts/Supplemental/Arial Unicode.ttf", "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"} {
		if _, err := os.Stat(p); err == nil {
			font = p
			break
		}
	}
	if font == "" {
		return nil, fmt.Errorf("PDF requires an installed Unicode font (Arial Unicode or DejaVu Sans)")
	}
	pdf := fpdf.New("P", "mm", "A4", filepath.Dir(font))
	pdf.AddUTF8Font("unicode", "", filepath.Base(font))
	pdf.SetMargins(20, 20, 20)
	pdf.SetAutoPageBreak(true, 20)
	pdf.AddPage()
	pdf.SetFont("unicode", "", 19)
	pdf.MultiCell(0, 10, title, "", "L", false)
	pdf.Ln(5)
	pdf.SetFont("unicode", "", 10)
	for _, line := range strings.Split(body, "\n") {
		if line == "" {
			pdf.Ln(4)
		} else {
			pdf.MultiCell(0, 5.5, line, "", "L", false)
		}
	}
	var b bytes.Buffer
	if err := pdf.Output(&b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
