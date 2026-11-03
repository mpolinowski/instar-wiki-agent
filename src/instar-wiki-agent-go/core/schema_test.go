package core

import (
	"encoding/json"
	"testing"
)

// The tool schemas the model sees are word-for-word the Python app's
// (§4.4). These pin the marshalled JSON byte-for-byte against the exact
// wire shape the Python runtime sends to Ollama (verified with
// langchain_core.utils.function_calling.convert_to_openai_tool). Note the
// details the naive port gets wrong: the descriptions keep their
// newlines, and the property entries carry only type (+ default) — no
// invented per-property descriptions.
//
// Go marshals map keys alphabetically, so these canonical forms are
// deterministic. parity_test.go re-derives the same shapes from the Python
// package on every run, so this file is the tripwire and that one is the
// cross-check.
func TestSearchToolSchemaWireShape(t *testing.T) {
	got, err := json.Marshal(SearchTool{}.Schema())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"function":{"description":"Search the INSTAR camera wiki via the official Elasticsearch API.\n\nTakes a natural-language or keyword query and returns the top matching\npages, each with: title, relevance score, a short description and the\nfull page URL. Use the scrape_wiki_page tool on a URL if you need\nmore detail than the description provides.","name":"search_instar_wiki","parameters":{"properties":{"limit":{"default":5,"type":"integer"},"query":{"type":"string"}},"required":["query"],"type":"object"}},"type":"function"}`
	if string(got) != want {
		t.Fatalf("search schema drift:\n got: %s\nwant: %s", got, want)
	}
}

func TestScrapeToolSchemaWireShape(t *testing.T) {
	got, err := json.Marshal(ScrapeTool{}.Schema())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"function":{"description":"Fetch a wiki page and extract its readable text.\n\nOnly use URLs that search_instar_wiki returned. Returns the page text\nwith HTML stripped out (truncated if the page is very long).","name":"scrape_wiki_page","parameters":{"properties":{"url":{"type":"string"}},"required":["url"],"type":"object"}},"type":"function"}`
	if string(got) != want {
		t.Fatalf("scrape schema drift:\n got: %s\nwant: %s", got, want)
	}
}

// The evaluator's contract: the EXACT Python wire schema
// (convert_to_openai_tool of the model_schema pydantic model) — the class
// name as tool name, empty function description, all three properties
// with the verbatim Python field descriptions, all three required. The
// byte form below is deterministic (Go marshals map keys alphabetically;
// slices keep element order).
func TestEvaluatorToolSchemaWireShape(t *testing.T) {
	got, err := json.Marshal(EvaluatorToolSchema())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Python-generated ground truth: json.dumps(convert_to_openai_tool(
	// model_schema), sort_keys=True) compact (pasted verbatim — never typed
	// by hand). parity_test.go re-derives it live from the Python package,
	// so a settings change stays loud there instead of going quiet here.
	want := `{"function":{"description":"","name":"model_schema","parameters":{"properties":{"language":{"description":"Decide what language the user's query is being asked in. Return 'German language' for German and 'English language' for everything else.","enum":["German language","English language"],"type":"string"},"wiki_api":{"description":"The Elasticsearch search endpoint: 'https://search.instar.wiki/wiki_de/_search' when the query is German, otherwise 'https://search.instar.wiki/wiki_en/_search'.","type":"string"},"wiki_base":{"description":"The wiki base URL used to build full page URLs: 'https://wiki.instar.com/de' when the query is German, otherwise 'https://wiki.instar.com/en'.","type":"string"}},"required":["language","wiki_base","wiki_api"],"type":"object"}},"type":"function"}`
	if string(got) != want {
		t.Fatalf("evaluator schema drift:\n got: %s\nwant: %s", got, want)
	}
}
