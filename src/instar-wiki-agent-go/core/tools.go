package core

// The two wiki tools. Parity rule (go_migration.md §4.4): the tool
// docstrings/descriptions the model sees stay word-for-word with the Python
// app's — the schemas below are the EXACT wire shape the Python runtime
// sends to Ollama (verified with langchain_core's convert_to_openai_tool;
// schema_test.go pins the marshalled JSON, parity_test.go re-derives it
// from the Python package and fails on any drift).

// SearchTool is the language-bound wiki search tool (parity with
// make_search_tool): the endpoints are baked in at construction and never
// part of the model-visible argument schema — only query + limit (§4.4).
type SearchTool struct {
	APIBase  string
	WikiBase string
}

// NewSearchTool binds one language pair's endpoints into the tool.
func NewSearchTool(apiBase, wikiBase string) SearchTool {
	return SearchTool{APIBase: apiBase, WikiBase: wikiBase}
}

// Schema is the model-visible tool schema, byte-exact with the Python
// tool's (name + verbatim docstring, query/limit only).
func (SearchTool) Schema() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "search_instar_wiki",
			"description": "Search the INSTAR camera wiki via the official Elasticsearch API.\n\n" +
				"Takes a natural-language or keyword query and returns the top matching\n" +
				"pages, each with: title, relevance score, a short description and the\n" +
				"full page URL. Use the scrape_wiki_page tool on a URL if you need\n" +
				"more detail than the description provides.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type": "string",
					},
					"limit": map[string]any{
						"type":    "integer",
						"default": 5,
					},
				},
				"required": []string{"query"},
			},
		},
	}
}

// Run executes one search call with the decoded JSON arguments.
// (Full port in Phase 3 — the exact error strings "Search failed: …" /
// "No wiki pages found for: …" are the model-visible contract.)
func (s SearchTool) Run(args map[string]any) (string, error) {
	return "", notImplemented("search_instar_wiki lands in Phase 3")
}

// ScrapeTool is the static scrape tool (parity with scrape_wiki_page).
type ScrapeTool struct{}

// Schema is the model-visible tool schema, byte-exact with the Python
// tool's (verbatim docstring, url only).
func (ScrapeTool) Schema() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "scrape_wiki_page",
			"description": "Fetch a wiki page and extract its readable text.\n\n" +
				"Only use URLs that search_instar_wiki returned. Returns the page text\n" +
				"with HTML stripped out (truncated if the page is very long).",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url": map[string]any{
						"type": "string",
					},
				},
				"required": []string{"url"},
			},
		},
	}
}

// Run fetches a whitelisted wiki page and extracts visible text
// (skip-tag set, whitespace collapse, 5000-char truncation — Phase 3).
func (ScrapeTool) Run(args map[string]any) (string, error) {
	return "", notImplemented("scrape_wiki_page lands in Phase 3")
}
