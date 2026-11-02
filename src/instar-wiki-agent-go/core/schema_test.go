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

// The evaluator's contract (plan: set_language-style tool + tool_choice
// "required"): the enum must be the Python word-for-word values and the
// field description the Python model_schema field description, verbatim.
func TestEvaluatorToolSchemaWireShape(t *testing.T) {
	got, err := json.Marshal(EvaluatorToolSchema())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	fn := m["function"].(map[string]any)
	if fn["name"] != "set_language" {
		t.Errorf("name = %v, want set_language", fn["name"])
	}
	params := fn["parameters"].(map[string]any)
	props := params["properties"].(map[string]any)
	lang := props["language"].(map[string]any)
	enum, ok := lang["enum"].([]any)
	if !ok || len(enum) != 2 || enum[0] != "German language" || enum[1] != "English language" {
		t.Errorf("enum = %v, want [German language English language]", lang["enum"])
	}
	wantDesc := "Decide what language the user's query is being asked in. " +
		"Return 'German language' for German and 'English language' for " +
		"everything else."
	if lang["description"] != wantDesc {
		t.Errorf("field description drift:\n got: %v\nwant: %v", lang["description"], wantDesc)
	}
	req, ok := params["required"].([]any)
	if !ok || len(req) != 1 || req[0] != "language" {
		t.Errorf("required = %v, want [language]", params["required"])
	}
}
