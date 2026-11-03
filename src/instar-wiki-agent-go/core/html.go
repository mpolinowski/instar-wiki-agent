package core

import (
	"strings"

	"golang.org/x/net/html"
)

// ExtractVisibleText is the port of the Python _TextExtractor (an
// html.parser.HTMLParser subclass): collect the text tokens that sit OUTSIDE
// the skip-tag blocks (script/style/noscript/svg/head/template —
// scrapeSkipTags), trim each one, and keep only the non-empty parts.
// ScrapeTool joins the parts with " " and collapses whitespace afterwards.
//
// Divergence note (deliberate, recorded for the A/B report): Python's
// HTMLParser never auto-closes tags, so an unclosed <svg> would raise the
// skip depth forever. golang.org/x/net/html is a *recoverer* parser and may
// synthesize closing tags for unclosed elements (e.g. it closes <head> when
// <body> starts). The two agree on the well-formed wiki markup this app
// fetches; for malformed markup the recoverer is the closer behavior.
func ExtractVisibleText(doc string) []string {
	tokenizer := html.NewTokenizer(strings.NewReader(doc))
	skipDepth := 0
	var parts []string
	for tt := tokenizer.Next(); tt != html.ErrorToken; tt = tokenizer.Next() {
		tok := tokenizer.Token()
		name := tok.DataAtom.String() // lower-cased, as in Python's tag names
		switch tok.Type {
		case html.StartTagToken:
			if scrapeSkipTags[name] {
				skipDepth++
			}
		case html.EndTagToken:
			if scrapeSkipTags[name] && skipDepth > 0 {
				skipDepth--
			}
		case html.TextToken:
			if skipDepth > 0 {
				continue
			}
			if text := strings.TrimSpace(string(tok.Data)); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return parts
}
