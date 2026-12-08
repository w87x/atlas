package web

import (
	"errors"
	"fmt"
	"io"
	"strings"

	pdfread "github.com/ledongthuc/pdf"
)

// Everyday links are full of PDFs — bus timetables, manuals, menus, papers — and
// before this file the fetch path handed their raw bytes to the model, which is
// garbage no tool could use. pdfText extracts the selectable text in memory (the
// same ledongthuc/pdf reader pdf_read uses on files, fed Page.Body instead of a
// path) so a fetched PDF becomes ordinary text that paging, condensing and
// extraction all work on like any other page. The caps mirror pdf_read: 100
// pages and 2 MB of text — a scanned or oversized PDF is named, not dumped.

const (
	pdfMaxPages = 100
	pdfMaxText  = 2 << 20
)

// isPDF says whether the page is a PDF: the content type says so, or the body
// opens with the %PDF- magic (some servers label PDFs text/plain or nothing).
func isPDF(p *Page) bool {
	if strings.Contains(strings.ToLower(p.ContentType), "pdf") {
		return true
	}
	return strings.HasPrefix(p.Body, "%PDF-")
}

// pdfText extracts the selectable text of a fetched PDF. It returns the text
// (empty when the PDF is scanned images — renderPage phrases that for the
// model) and an error only when the bytes are not a parsable PDF at all. The
// reader panics on some malformed files; like pdf_read, we catch that and
// answer with an error instead of a crash.
func pdfText(p *Page) (out string, err error) {
	defer func() {
		if recover() != nil {
			out, err = "", errors.New("could not parse this PDF")
		}
	}()
	// Page.Body holds the raw bytes (decodeBody passes PDFs through untouched),
	// so the string can be handed to the reader as-is.
	reader, rerr := pdfread.NewReader(strings.NewReader(p.Body), int64(len(p.Body)))
	if rerr != nil {
		return "", fmt.Errorf("could not parse this PDF: %w", rerr)
	}
	if reader.NumPage() > pdfMaxPages {
		return "", fmt.Errorf("the PDF has %d pages, over the %d-page limit", reader.NumPage(), pdfMaxPages)
	}
	text, terr := reader.GetPlainText()
	if terr != nil {
		return "", fmt.Errorf("could not read this PDF: %w", terr)
	}
	data, derr := io.ReadAll(io.LimitReader(text, pdfMaxText+1))
	if derr != nil {
		return "", derr
	}
	truncated := len(data) > pdfMaxText
	if truncated {
		data = data[:pdfMaxText]
	}
	out = strings.TrimSpace(string(data))
	if truncated {
		out += "\n[Text exceeds the 2 MB extraction limit.]"
	}
	return out, nil
}
