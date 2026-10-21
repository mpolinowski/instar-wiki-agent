//! Hard-coded model + endpoint constants, ported 1:1 from `agent.py`.
//! Config / settings UI is explicitly out of scope (plan §3 / risk 8).

pub const MODEL: &str = "qwen3.8:latest";
pub const TEMPERATURE: f64 = 0.6;
pub const TOP_P: f64 = 0.95;
/// Ollama's OpenAI-compatible API (kept identical to the Python version so
/// request payloads stay comparable in the A/B parity run).
pub const BASE_URL: &str = "http://localhost:11434/v1";
/// Dummy key — Ollama is local (plan risk 9).
pub const API_KEY: &str = "ollama";

/// Shared by the search and scrape tools (parity with `_http_get` in agent.py).
pub const USER_AGENT: &str = "Mozilla/5.0 (INSTAR-Intro/0.5)";
pub const HTTP_TIMEOUT_SECS: u64 = 20;

// Language-specific wiki endpoints (evaluator's derived values, §4.3).
pub const WIKI_BASE_EN: &str = "https://wiki.instar.com/en";
pub const WIKI_BASE_DE: &str = "https://wiki.instar.com/de";
pub const WIKI_API_EN: &str = "https://search.instar.wiki/wiki_en/_search";
pub const WIKI_API_DE: &str = "https://search.instar.wiki/wiki_de/_search";

/// Only pages under this prefix may be scraped (tool whitelist, §4.3).
pub const WIKI_SCRAPE_PREFIX: &str = "https://wiki.instar.com/";

/// The detected language is the single source of truth; endpoints derive from
/// it so an inconsistent structured-output call can't cause a mismatch (§4.3).
#[must_use]
pub fn endpoints_for_german(german: bool) -> (String, String) {
    if german {
        (WIKI_BASE_DE.to_owned(), WIKI_API_DE.to_owned())
    } else {
        (WIKI_BASE_EN.to_owned(), WIKI_API_EN.to_owned())
    }
}

/// The base system prompt, verbatim from `agent.py::BASE_SYSTEM_PROMPT`.
pub const BASE_SYSTEM_PROMPT: &str = concat!(
    "You are a helpful assistant that answers questions about the INSTAR camera ",
    "product line. ",
    "Use the search tool to find relevant wiki pages. If the descriptions are not ",
    "detailed enough, use the scrape tool on one of the returned URLs to read the ",
    "full page. ",
    "Base your final answer ONLY on the information you retrieved, and cite the ",
    "URLs you used. ",
    "Do not use any Markdown formatting in your response."
);

/// Per-call system prompt: fresh, with the reply-language directive appended.
#[must_use]
pub fn system_prompt(german: bool) -> String {
    let language = if german { "German" } else { "English" };
    format!("{BASE_SYSTEM_PROMPT} Always answer in {language}.")
}

/// The evaluator's system message, verbatim from `evaluator_node`.
pub const EVALUATOR_SYSTEM_PROMPT: &str = concat!(
    "You are a language expert and have to analyze an incoming query. ",
    "Respond with 'de' if the language the query is in is German. For ",
    "every other language return 'en'."
);
