package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

// samplePDF returns the committed one-page timetable PDF (generated once with
// the same fpdf the pdf_create tool uses): tests read real PDF bytes with no
// font or network dependency at test time.
func samplePDF(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/sample.pdf")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The everyday case this round exists for: a PDF link (a timetable, a manual, a
// menu) fetched over HTTP comes back as its selectable text — whatever the
// server labeled it, including a mislabeled charset that would otherwise run
// the binary through a text decoder and corrupt it.
func TestFetchRendersPDFAsText(t *testing.T) {
	body := samplePDF(t)
	st := settings.New(testutil.DB(t).Pool)
	for _, ct := range []string{"application/pdf", "application/pdf; charset=utf-8", ""} {
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			_, _ = w.Write([]byte(body))
		}))
		f := &Fetcher{Settings: st, AllowPrivate: true}
		p, err := f.Fetch(context.Background(), site.URL, "http", "", 0)
		site.Close()
		if err != nil || p.Status != 200 {
			t.Fatalf("fetch (%s): %v %+v", ct, err, p)
		}
		out, _ := renderPage(p, "markdown")
		for _, want := range []string{
			"Bus 42 Timetable",
			"Main Street: 08:15, 09:15, 10:15",
			"Railway Station: 08:40, 09:40, 10:40",
			"Saturday and Sunday service starts one hour later.",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered PDF (labeled %q) missing %q in:\n%s", ct, want, out)
			}
		}
	}
}

// A PDF the reader cannot parse is named as unreadable instead of dumping raw
// binary at the model.
func TestRenderBrokenPDF(t *testing.T) {
	p := &Page{FinalURL: "https://transit.example/broken.pdf", ContentType: "application/pdf", Body: "%PDF-1.4\nplain ascii pdf"}
	out, _ := renderPage(p, "text")
	if !strings.Contains(out, "could not be read") {
		t.Fatalf("a broken PDF must be named, got:\n%s", out)
	}
}

// Extraction runs on a fetched PDF like on any page: the model sees the
// extracted text as its source, not binary bytes.
func TestExtractFromPDF(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, _ := testutil.Setup(t, d, fake)
	var seen string
	fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		ms := req["messages"].([]any)
		seen = ms[len(ms)-1].(map[string]any)["content"].(string)
		return testutil.Reply{Content: `{"data":[{"stop":"Main Street","times":"08:15, 09:15, 10:15"}]}`}
	}
	p := &Page{FinalURL: "https://transit.example/42.pdf", ContentType: "application/pdf", Body: samplePDF(t)}
	v, err := (&Extractor{LLM: r}).Extract(context.Background(), p, "every stop with its departure times", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	if !strings.Contains(string(b), "Main Street") {
		t.Fatalf("extract result: %s", b)
	}
	if !strings.Contains(seen, "Railway Station: 08:40, 09:40, 10:40") {
		t.Fatalf("the model must see the extracted PDF text; its prompt held:\n%s", seen)
	}
}

// decodeBody must never run a PDF through a charset decoder: the bytes are the
// input pdfText parses, and a decoder would replace its streams with U+FFFD.
func TestDecodeBodyLeavesPDFsAlone(t *testing.T) {
	b := []byte(samplePDF(t))
	if got := decodeBody(b, "application/pdf; charset=utf-8"); got != string(b) {
		t.Fatal("a PDF labeled with a charset must keep its raw bytes")
	}
}

// The crawl adapter feeds the walk extracted text for PDFs (wextract would
// otherwise parse binary bytes and find nothing).
func TestCrawlSourceExtractsPDF(t *testing.T) {
	// crawlSource needs only the Fetcher half for Fetch
	c := &crawlSource{web: &Fetcher{Settings: settings.New(testutil.DB(t).Pool), AllowPrivate: true}}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte(samplePDF(t)))
	}))
	defer site.Close()
	res, err := c.Fetch(context.Background(), site.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res.HTML), "Bus 42 Timetable") {
		t.Fatalf("the walk must receive extracted text, got %d bytes of non-text", len(res.HTML))
	}
}
