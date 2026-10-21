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
//!   * plus the dispatch-level strings from `tool_node` (agent.rs):
//!   - `"Tool not found: {name}"`
//!   - `"Tool call failed: {exc}"`
//! * the search tool's *argument schema* is only `query` + `limit`; the
//!   language-specific endpoints are injected at construction (never leaked
//!   into the tool-args the model can see).
//!
//! Text-processing fidelity: `visible_text` mirrors `agent.py::_TextExtractor`
//! (skip-tag list verbatim, whitespace collapse after joining), and truncation
//! counts **characters** like Python's `len()`, not bytes.

use std::sync::OnceLock;
use std::time::Duration;

use ego_tree::NodeRef;
use percent_encoding::{utf8_percent_encode, NON_ALPHANUMERIC};
use scraper::{Html, Node};
use serde_json::{json, Value};

use crate::core::config::{
    HTTP_TIMEOUT_SECS, USER_AGENT,
};

/// Exact refusal string (parity with `scrape_wiki_page`, §4.3).
pub const SCRAPE_REFUSAL: &str =
    "Refused: this tool only allows scraping pages from https://wiki.instar.com/";
/// Exact truncation marker (parity, §4.3).
pub const TRUNCATION_MARKER: &str = "... [truncated]";
/// Hard cap on extracted page text, in characters (parity: `text[:5000]`).
pub const SCRAPE_MAX_CHARS: usize = 5000;
/// Cap on a hit's description (parity: `(source.get("description") or "")[:700]`).
const DESCRIPTION_MAX_CHARS: usize = 700;

/// Dispatch-level tool error strings (parity with `tool_node`). Used by the
/// tool-step in agent.rs.
pub const TOOL_NOT_FOUND_PREFIX: &str = "Tool not found: ";
pub const TOOL_CALL_FAILED_PREFIX: &str = "Tool call failed: ";

/// Tags whose content is dropped (parity with `_TextExtractor.SKIP_TAGS`).
const SKIP_TAGS: &[&str] = &["script", "style", "noscript", "svg", "head", "template"];

/// One shared HTTP client for the wiki calls (connection pool reuse); the
/// 20 s timeout + User-Agent are applied per request, exactly like
/// `agent.py::_http_get` does.
fn http_client() -> &'static reqwest::Client {
    static CLIENT: OnceLock<reqwest::Client> = OnceLock::new();
    CLIENT.get_or_init(reqwest::Client::new)
}

/// The "curl call" — parity with `_http_get`: UA header, 20 s timeout,
/// lossy UTF-8 decode (reqwest's `.text()` does `String::from_utf8_lossy`,
/// same as Python's `decode("utf-8", errors="replace")`).
async fn http_get(url: &str) -> Result<String, String> {
    http_client()
        .get(url)
        .header(reqwest::header::USER_AGENT, USER_AGENT)
        .timeout(Duration::from_secs(HTTP_TIMEOUT_SECS))
        .send()
        .await
        .map_err(|e| e.to_string())?
        .text()
        .await
        .map_err(|e| e.to_string())
}

/// Python `round(x, 3)` for scores (float edge cases differ only in the
/// exact .0005 half-banker zone — scores never land there in practice).
#[must_use]
fn round3(x: f64) -> f64 {
    (x * 1000.0).round() / 1000.0
}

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
    pub fn schema() -> Value {
        json!({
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
    /// `query` must be present (the dispatch step in agent.rs validates it);
    /// `limit` defaults to 5 exactly like the Python signature.
    pub async fn invoke(&self, args: &Value) -> String {
        let query = args
            .get("query")
            .and_then(Value::as_str)
            .expect("dispatch guarantees a string 'query'")
            .to_owned();
        // Negative limits clamp to 0 (Python's `hits[:n]` slicing has no sane
        // negative form to copy; the model never sends them).
        let limit = args.get("limit").and_then(Value::as_i64).unwrap_or(5).max(0) as usize;

        // Parity: f"{api_base}?q={urllib.parse.quote(query)}".
        // (percent-encoding's NON_ALPHANUMERIC encodes `/` where `quote` keeps it
        // safe — the ES server decodes both to the same query value.)
        let url = format!("{}?q={}", self.api_base, utf8_percent_encode(&query, NON_ALPHANUMERIC));

        let body = match http_get(&url).await {
            Ok(b) => b,
            Err(e) => return format!("Search failed: {e}"),
        };
        let data: Value = match serde_json::from_str(&body) {
            Ok(d) => d,
            Err(e) => return format!("Search failed: {e}"),
        };
        // Parity: `data["hits"]["hits"][:limit]` — a missing/invalid `hits`
        // raised `KeyError`/`TypeError` inside the try → "Search failed: …".
        let Some(hits) = data.pointer("/hits/hits").and_then(Value::as_array) else {
            return "Search failed: missing 'hits' in response".to_owned();
        };
        if limit == 0 {
            return format!("No wiki pages found for: {query}");
        }

        let mut results = Vec::with_capacity(limit.min(hits.len()));
        for hit in hits.iter().take(limit) {
            let source = hit.get("_source").cloned().unwrap_or(json!({}));
            // sublink1 already starts with "/"; empty/absent → null (parity).
            let sublink = source
                .get("sublink1")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty());
            let description = source
                .get("description")
                .and_then(Value::as_str)
                .unwrap_or("")
                .chars()
                .take(DESCRIPTION_MAX_CHARS)
                .collect::<String>();
            results.push(json!({
                "title": source.get("title").cloned().unwrap_or(Value::Null),
                "score": round3(hit.get("_score").and_then(Value::as_f64).unwrap_or(0.0)),
                "description": description,
                // Parity: `"url": wiki_base + sublink if sublink else None`.
                "url": sublink
                    .map(|s| Value::String(format!("{}{s}", self.wiki_base)))
                    .unwrap_or(Value::Null),
            }));
        }

        if results.is_empty() {
            return format!("No wiki pages found for: {query}");
        }
        // Parity: json.dumps(results, ensure_ascii=False, indent=2) —
        // serde_json's pretty printer uses the same `", "/": "` separators,
        // and `preserve_order` keeps the dict key order.
        serde_json::to_string_pretty(&results).expect("JSON serialization cannot fail for built Values")
    }
}

/// The static scrape tool (parity with `scrape_wiki_page`).
#[derive(Debug, Clone, Copy)]
pub struct ScrapeTool;

impl ScrapeTool {
    #[must_use]
    pub fn schema() -> Value {
        json!({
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

    /// Fetch + visible-text extraction + 5000-char truncation. The `url`
    /// argument is validated by the dispatch step (agent.rs); the whitelist
    /// check stays here as the tool's own contract.
    pub async fn invoke(url: &str) -> String {
        if !url.starts_with(crate::core::config::WIKI_SCRAPE_PREFIX) {
            return SCRAPE_REFUSAL.to_owned();
        }
        match http_get(url).await {
            Ok(html) => truncate_chars(&visible_text(&html), SCRAPE_MAX_CHARS),
            Err(e) => format!("Scrape failed: {e}"),
        }
    }
}

/// Visible text of an HTML document (parity with `_TextExtractor`):
/// skip-tag subtrees are dropped, remaining text nodes are trimmed, joined
/// with a single space, then runs of whitespace collapse to one space.
///
/// Document-mode parsing (not fragment mode): the scraper's body-context
/// *fragment* parser strips a top-level `<head>` and re-parents `title` /
/// `style` above it, which would leak their text past the skip list. Real
/// scraped pages are full documents; document mode keeps the head nesting
/// the Python stream parser sees (its skip is depth-based on tag order).
///
/// Pure (no network) so it can be unit-tested in isolation — `invoke` is
/// fetch → this → truncate. Walks scraper 0.27's ego-tree directly.
#[must_use]
pub fn visible_text(html: &str) -> String {
    let dom = Html::parse_document(html);
    let mut parts: Vec<String> = Vec::new();
    walk(dom.tree.root(), &mut parts);
    collapse_whitespace(&parts.join(" "))
}

fn walk(node: NodeRef<Node>, parts: &mut Vec<String>) {
    match node.value() {
        // Parity: `handle_data` — only non-blank data goes in, trimmed.
        Node::Text(text) => {
            let trimmed = text.trim();
            if !trimmed.is_empty() {
                parts.push(trimmed.to_owned());
            }
        }
        // Parity: skip-tag subtrees are dropped entirely (skip_depth > 0
        // suppressed both data and nested processing).
        Node::Element(element) if SKIP_TAGS.contains(&element.name()) => {
            return;
        }
        _ => {}
    }
    for child in node.children() {
        walk(child, parts);
    }
}

/// Parity: `re.sub(r"\s{2,}", " ", ...)` — any run of whitespace → one space
/// (both sides treat Unicode whitespace broadly).
#[must_use]
fn collapse_whitespace(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    let mut prev_space = true;
    for ch in text.chars() {
        if ch.is_whitespace() {
            if !prev_space {
                out.push(' ');
            }
            prev_space = true;
        } else {
            out.push(ch);
            prev_space = false;
        }
    }
    out
}

/// Parity: `text[:5000] + ("... [truncated]" if len(text) > 5000 else "")` —
/// character-based, like Python's `len()`.
#[must_use]
pub fn truncate_chars(text: &str, max_chars: usize) -> String {
    if text.chars().count() <= max_chars {
        return text.to_owned();
    }
    let cut: String = text.chars().take(max_chars).collect();
    format!("{cut}{TRUNCATION_MARKER}")
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use wiremock::matchers::{header, method, path, query_param};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    // -- search ----------------------------------------------------------------

    #[tokio::test]
    async fn search_maps_hits_like_python_with_ua_and_encoded_query() {
        let server = MockServer::start().await;
        let long_desc: String = "x".repeat(720);
        Mock::given(method("GET"))
            .and(path("/wiki_de/_search"))
            .and(query_param("q", "mqtt broker"))
            .and(header("user-agent", USER_AGENT))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "hits": { "total": 2, "hits": [
                    {"_score": 12.34567, "_source": {
                        "title": "MQTT Setup",
                        "description": long_desc.clone(),
                        "sublink1": "/mqtt"
                    }},
                    {"_score": 0.125, "_source": {"description": "no title here"}}
                ]}
            })))
            .expect(1)
            .mount(&server)
            .await;

        let tool = SearchTool::new(format!("{}/wiki_de/_search", server.uri()), "https://wiki.instar.com/de");
        let out = tool.invoke(&json!({"query": "mqtt broker", "limit": 2})).await;

        let expected = serde_json::to_string_pretty(&json!([
            {
                "title": "MQTT Setup",
                "score": 12.346,
                "description": "x".repeat(700),
                "url": "https://wiki.instar.com/de/mqtt"
            },
            {
                "title": null,
                "score": 0.125,
                "description": "no title here",
                "url": null
            }
        ]))
        .unwrap();
        assert_eq!(out, expected);
    }

    #[tokio::test]
    async fn search_returns_exact_no_pages_string_when_empty() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/wiki_en/_search"))
            .and(query_param("q", "zzz no such page"))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({"hits": {"hits": []}})))
            .expect(1)
            .mount(&server)
            .await;

        let tool = SearchTool::new(format!("{}/wiki_en/_search", server.uri()), "https://wiki.instar.com/en");
        let out = tool.invoke(&json!({"query": "zzz no such page"})).await;
        assert_eq!(out, "No wiki pages found for: zzz no such page");
    }

    #[tokio::test]
    async fn search_surfaces_failures_with_exact_prefix() {
        let server = MockServer::start().await;
        // Non-JSON body — the Python try/except catches this too → "Search failed: …".
        Mock::given(method("GET"))
            .and(path("/a"))
            .and(query_param("q", "x"))
            .respond_with(ResponseTemplate::new(200).set_body_string("<html>service down</html>"))
            .expect(1)
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(path("/b"))
            .and(query_param("q", "x"))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({"total": 0})))
            .expect(1)
            .mount(&server)
            .await;

        let base = server.uri();
        let tool = SearchTool::new(format!("{base}/a"), "https://wiki.instar.com/en");
        assert!(tool.invoke(&json!({"query": "x"})).await.starts_with("Search failed: "));
        let tool2 = SearchTool::new(format!("{base}/b"), "https://wiki.instar.com/en");
        assert!(tool2.invoke(&json!({"query": "x"})).await.starts_with("Search failed: "));
    }

    // -- scrape ------------------------------------------------------------------

    #[tokio::test]
    async fn scrape_refuses_non_wiki_urls_with_exact_string() {
        // No network involved: the refusal happens before any fetch.
        let out = ScrapeTool::invoke("https://evil.example.com/page").await;
        assert_eq!(out, SCRAPE_REFUSAL);
        let out2 = ScrapeTool::invoke("http://wiki.instar.com/page").await; // wrong scheme
        assert_eq!(out2, SCRAPE_REFUSAL);
        let out3 = ScrapeTool::invoke("https://wiki.instar.com.evil.com/page").await;
        assert_eq!(out3, SCRAPE_REFUSAL);
    }

    #[test]
    fn visible_text_drops_skip_tags_and_collapses_whitespace() {
        let html = concat!(
            "<head><title>SKIP-TITLE</title><style>body{}</style></head>",
            "<body>",
            "<h1>  Hello \n  world </h1>",
            "<script>var leaked = 'script-data';</script>",
            "<noscript>ns</noscript>",
            "<svg><text>svg-text</text></svg>",
            "<template>tpl-content</template>",
            "<p>line\t2</p>",
            "</body>"
        );
        assert_eq!(visible_text(html), "Hello world line 2");
    }

    #[test]
    fn visible_text_keeps_multiline_paragraph_separate_and_trims() {
        let html = "<article><p>  First  part  </p><p>Second</p></article>";
        assert_eq!(visible_text(html), "First part Second");
    }

    #[test]
    fn truncation_marks_exactly_over_5000_chars() {
        let at_limit: String = "a".repeat(5000);
        assert_eq!(truncate_chars(&at_limit, 5000), at_limit);

        let over: String = "a".repeat(5001);
        let out = truncate_chars(&over, 5000);
        assert_eq!(out, format!("{}{TRUNCATION_MARKER}", "a".repeat(5000)));
        assert_eq!(out.chars().count(), 5000 + TRUNCATION_MARKER.chars().count());
    }

    #[test]
    fn truncation_counts_chars_not_bytes() {
        let mut text: String = "äöü".repeat(1700); // 3 bytes/char → 5103 bytes, 5100 chars
        text.push('x'); // 5101 chars
        let out = truncate_chars(&text, 5000);
        assert_eq!(out.chars().count(), 5000 + TRUNCATION_MARKER.chars().count());
        assert!(out.ends_with(TRUNCATION_MARKER));
    }
}
