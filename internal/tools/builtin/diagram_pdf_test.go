package builtin

import (
	"bytes"
	"context"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiagramProducesSafeEditableVector(t *testing.T) {
	svg, drawio, err := diagram(diagramInput{Title: "test", Nodes: []diagramNode{{ID: "a", Label: `<script>alert(1)</script>`}, {ID: "b", Label: "Result", Shape: "ellipse"}}, Edges: []diagramEdge{{From: "a", To: "b", Label: "next"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range [][]byte{svg, drawio} {
		var v any
		if err := xml.Unmarshal(doc, &v); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(doc, []byte("<script>")) {
			t.Fatal("unescaped script")
		}
	}
	if !bytes.Contains(drawio, []byte(`vertex="1"`)) || !bytes.Contains(svg, []byte("<svg")) {
		t.Fatal("missing vector or editable graph")
	}
	if _, _, err = diagram(diagramInput{Nodes: []diagramNode{{ID: "a"}}, Edges: []diagramEdge{{From: "a", To: "missing"}}}); err == nil {
		t.Fatal("accepted unknown node")
	}
}
func TestPDFCreatesRealDocument(t *testing.T) {
	p, err := makePDF("Design", "Hello, мир!\nSecond paragraph.")
	if err != nil {
		if strings.Contains(err.Error(), "Unicode font") {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	if !bytes.HasPrefix(p, []byte("%PDF-")) {
		t.Fatal("not a PDF")
	}
}

func TestPDFToolRoundTrip(t *testing.T) {
	reg, deps, _, _ := setup(t)
	out, err := run(t, reg, "pdf_create", map[string]any{"title": "Test", "content": "A useful example sentence."})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[file:") {
		t.Fatal(out)
	}
	artifacts, err := ListArtifacts(context.Background(), deps.DB)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("artifacts: %v %v", artifacts, err)
	}
	out, err = run(t, reg, "pdf_read", map[string]any{"id": artifacts[0].ID})
	if err != nil || !strings.Contains(out, "useful example") {
		t.Fatalf("PDF read %q: %v", out, err)
	}
}

func TestDiagramRendersSelfLoopAndWrapsLabels(t *testing.T) {
	svg, source, err := diagram(diagramInput{Nodes: []diagramNode{{ID: "a", Label: "A very long agent loop label that should wrap across several lines"}}, Edges: []diagramEdge{{From: "a", To: "a", Label: "repeat"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(svg, []byte("<path d=\"M")) || !bytes.Contains(svg, []byte("<tspan")) || !bytes.Contains(source, []byte(`source="n0" target="n0"`)) {
		t.Fatalf("loop or wrapped label missing: %s", svg)
	}
}

func TestPDFReadLocalFileUsesFilePolicy(t *testing.T) {
	reg, deps, _, _ := setup(t)
	data, err := makePDF("Test", "A local PDF test sentence.")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(deps.DataDir, "work", "input.pdf")
	if err = os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, reg, "pdf_read", map[string]any{"path": "input.pdf"})
	if err != nil || !strings.Contains(out, "local PDF test") {
		t.Fatalf("path: %q %v", out, err)
	}
	if _, err = run(t, reg, "pdf_read", map[string]any{"path": "/etc/passwd"}); err == nil {
		t.Fatal("protected path accepted")
	}
	if _, err = run(t, reg, "pdf_read", map[string]any{"path": "input.pdf", "id": 1}); err == nil {
		t.Fatal("ambiguous arguments accepted")
	}
}

func TestArtifactReadDirectsPDFToPDFReader(t *testing.T) {
	reg, _, _, _ := setup(t)
	_, err := run(t, reg, "artifact_save", map[string]any{"name": "example.pdf", "mime": "application/pdf", "content": "%PDF-1.4\nplain ascii pdf"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := run(t, reg, "artifact_read", map[string]any{"id": 1})
	if err != nil || !strings.Contains(out, "pdf_read") {
		t.Fatalf("artifact read: %q %v", out, err)
	}
}
