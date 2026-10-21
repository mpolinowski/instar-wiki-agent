//! The two wiki tools — `search_instar_wiki` and `scrape_wiki_page` —
//! ported from `agent.py`. Porting rules (plan §4.3):
//!
//! * error strings kept **identical** to the Python originals (they shape the
//!   model's behavior and appear in the prompt log):
//!   - `"No wiki pages found for: {query}"`
//!   - `"Search failed: {exc}"`
//!   - `"Refused: this tool only allows scraping pages from https://wiki.instar.com/"`
//!   - `"Scrape failed: {exc}"`
//!   - `"... [truncated]"`
//!   * plus the dispatch-level strings from `tool_node`:
//!   - `"Tool not found: {name}"`
//!   - `"Tool call failed: {exc}"`
//! * the search tool's *argument schema* is only `query` + `limit`; the
//!   language-specific endpoints are injected at construction (never leaked
//!   into the tool-args the model can see).

/// Exact refusal string (parity with `scrape_wiki_page`, §4.3).
pub const SCRAPE_REFUSAL: &str =
    "Refused: this tool only allows scraping pages from https://wiki.instar.com/";
/// Exact truncation marker (parity, §4.3).
pub const TRUNCATION_MARKER: &str = "... [truncated]";

/// Dispatch-level tool error strings (parity with `tool_node`). Used by the
/// tool-step in agent.rs (Phase 3).
pub const TOOL_NOT_FOUND_PREFIX: &str = "Tool not found: ";
pub const TOOL_CALL_FAILED_PREFIX: &str = "Tool call failed: ";

/// The search tool, pre-built with the language-specific endpoints the
/// evaluator picked (per-invocation binding, exactly like `make_search_tool`).
#[derive(Debug, Clone)]
pub struct SearchTool {
    /// Not part of the model-visible schema; injected from the evaluator.
    pub api_base: String,
    /// Not part of the model-visible schema; injected from the evaluator.
    pub wiki_base: String,
}

impl SearchTool {
    #[must_use]
    pub fn new(api_base: impl Into<String>, wiki_base: impl Into<String>) -> Self {
        Self { api_base: api_base.into(), wiki_base: wiki_base.into() }
    }

    /// The tool schema shown to the model: `query` + `limit` only (§4.3).
    /// Mirrors the docstring the Python `@tool` exposes as the description.
    #[must_use]
    pub fn schema() -> serde_json::Value {
        serde_json::json!({
            "type": "function",
            "function": {
                "name": "search_instar_wiki",
                "description": "Search the INSTAR camera wiki via the official \
                    Elasticsearch API. Takes a natural-language or keyword query and \
                    returns the top matching pages, each with: title, relevance \
                    score, a short description and the full page URL. Use the \
                    scrape_wiki_page tool on a URL if you need more detail than the \
                    description provides.",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "query": {
                            "type": "string",
                            "description": "The search query (natural language or keywords)."
                        },
                        "limit": {
                            "type": "integer",
                            "default": 5,
                            "description": "Maximum number of hits to return."
                        }
                    },
                    "required": ["query"]
                }
            }
        })
    }

    /// Execute one search call with the given decoded JSON arguments.
    /// Phase 3 implements the ES round-trip; the signature is frozen now.
    pub async fn invoke(&self, _args: &serde_json::Value) -> String {
        unimplemented!("Phase 3: GET api_base?q=… (wiremock-tested)")
    }
}

/// The static scrape tool (parity with `scrape_wiki_page`).
#[derive(Debug, Clone, Copy)]
pub struct ScrapeTool;

impl ScrapeTool {
    #[must_use]
    pub fn schema() -> serde_json::Value {
        serde_json::json!({
            "type": "function",
            "function": {
                "name": "scrape_wiki_page",
                "description": "Fetch a wiki.instar.com page and extract its \
                    readable text. Only use URLs that search_instar_wiki \
                    returned. Returns the page text with HTML stripped out \
                    (truncated if the page is very long).",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "url": {
                            "type": "string",
                            "description": "The wiki.instar.com page URL returned by search_instar_wiki."
                        }
                    },
                    "required": ["url"]
                }
            }
        })
    }

    /// Phase 3 implements fetch + visible-text extraction + 5000-char truncation.
    pub async fn invoke(_url: &str) -> String {
        unimplemented!("Phase 3: whitelist check + scrape + text extraction")
    }
}
