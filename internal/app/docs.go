package app

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"assistant/internal/textutil"
)

var (
	docTagRe = regexp.MustCompile(`(?s)<[^>]+>`)
	docBrRe  = regexp.MustCompile(`(?i)<br\s*/?>`)
)

// readDocText reads a document the memory inbox can learn from into plain text. It replaced docsearch's
// extractor when that package left: plain-text-ish files are read as they are, HTML is stripped to text,
// and binary formats (PDF, Office) get a clear error instead of silently learning nothing.
func (a *App) readDocText(_ context.Context, path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".html", ".htm":
		s := docBrRe.ReplaceAllString(string(data), "\n")
		return strings.TrimSpace(html.UnescapeString(docTagRe.ReplaceAllString(s, ""))), nil
	case ".pdf", ".doc", ".docx", ".rtf", ".odt", ".pages", ".key", ".ppt", ".pptx", ".xls", ".xlsx", ".epub":
		return "", fmt.Errorf("%s: learning from %s files is not supported any more; export it as .txt or .md",
			filepath.Base(path), strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), "."))
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%s: does not look like a text document", filepath.Base(path))
	}
	return textutil.Clean(string(data)), nil
}
