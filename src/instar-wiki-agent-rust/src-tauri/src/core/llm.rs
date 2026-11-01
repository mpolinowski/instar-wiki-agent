//! Minimal OpenAI-compatible client for local Ollama (plan §4.2: replaces both
//! the plain `ChatOpenAI` path and the `with_structured_output` path).
//!
//! Phase 2 implements `complete` (non-streaming, for the evaluator) and
//! `stream` (SSE, for the agent step); Phase 1 froze the shapes + errors.

use std::pin::Pin;
use std::task::{Context, Poll};

use futures_util::Stream;
use futures_util::StreamExt;
use thiserror::Error;

use crate::core::config::{API_KEY, BASE_URL, EVALUATOR_TEMPERATURE, MODEL, TEMPERATURE, TOP_P};
use crate::core::messages::Message;

/// Transport-level failure of an LLM call (surfaced as an `error` event).
#[derive(Debug, Error, PartialEq)]
pub enum LlmError {
    /// The request could not be made at all (connection refused, timeout).
    #[error("Ollama unreachable at {base_url}: {reason}")]
    Unreachable { base_url: String, reason: String },

    /// The server answered but the body is not what we can consume.
    #[error("LLM API error: HTTP {status}: {body}")]
    Api { status: u16, body: String },

    /// The evaluator exhausted its attempt budget (parity: the Python
    /// `evaluator_node` raises a `RuntimeError` with this exact message so the
    /// user gets something they can act on).
    #[error("{0}")]
    Exhausted(String),
}

/// One streamed `choices[0].delta` (the JSON object of an SSE `data:` line).
#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamDelta {
    pub role: Option<String>,
    /// Usually a string; kept `Value` to survive non-string edge cases.
    pub content: Option<serde_json::Value>,
    /// Tool-call fragments arriving with an `index` (plan §6 risk 2).
    pub tool_calls: Option<Vec<StreamToolCall>>,
}

#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamToolCall {
    pub index: Option<u32>,
    pub id: Option<String>,
    pub r#type: Option<String>,
    pub function: Option<StreamToolCallFunction>,
}

#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamToolCallFunction {
    pub name: Option<String>,
    /// A JSON *string fragment* — concatenated across deltas (risk 2).
    pub arguments: Option<String>,
}

/// One `data:` line of an SSE stream.
#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamChunk {
    pub choices: Vec<StreamChoice>,
}

#[derive(Debug, Clone, Default, PartialEq, serde::Deserialize)]
#[serde(default)]
pub struct StreamChoice {
    pub delta: StreamDelta,
    pub finish_reason: Option<String>,
}

/// Bound to the local Ollama endpoint (config in `config.rs`, kept identical
/// to `agent.py` so request payloads compare in the A/B parity run).
#[derive(Debug, Clone)]
pub struct LlmClient {
    pub base_url: String,
    pub model: String,
    /// Shared HTTP client (connection pool kept per app instance).
    pub http: reqwest::Client,
}

impl Default for LlmClient {
    fn default() -> Self {
        Self::new(BASE_URL, MODEL)
    }
}

/// One complete (non-streamed) assistant message back from the model.
#[derive(Debug, Clone, PartialEq)]
pub struct CompleteResult {
    pub content: Option<String>,
    pub tool_calls: Vec<CompleteToolCall>,
}

#[derive(Debug, Clone, PartialEq)]
pub struct CompleteToolCall {
    pub id: String,
    pub name: String,
    /// Raw JSON-object string (parsed by the caller — the agent loop).
    pub arguments: String,
}
#[derive(serde::Serialize)]
struct RequestBody<'a> {
    model: &'a str,
    messages: &'a [Message],
    temperature: f64,
    top_p: f64,
    #[serde(skip_serializing_if = "Option::is_none")]
    tools: Option<&'a [serde_json::Value]>,
    #[serde(skip_serializing_if = "Option::is_none")]
    tool_choice: Option<&'a str>,
    stream: bool,
}

impl LlmClient {
    #[must_use]
    pub fn new(base_url: impl Into<String>, model: impl Into<String>) -> Self {
        Self {
            base_url: base_url.into(),
            model: model.into(),
            http: reqwest::Client::new(),
        }
    }

    /// The dummy bearer (parity with the Python client — the same wire payload).
    #[must_use]
    pub fn bearer(&self) -> String {
        format!("Bearer {API_KEY}")
    }

    fn url(&self) -> String {
        format!("{}/chat/completions", self.base_url.trim_end_matches('/'))
    }

    /// Non-streaming completion — used by the evaluator (tool calling with
    /// `tool_choice: "required"`). Returns the first choice's message.
    pub async fn complete(
        &self,
        messages: &[Message],
        tools: Option<Vec<serde_json::Value>>,
        tool_choice: Option<&str>,
    ) -> Result<CompleteResult, LlmError> {
        let tools_ref: Option<&[serde_json::Value]> = tools.as_deref();
        let body = RequestBody { model: &self.model, messages, temperature: EVALUATOR_TEMPERATURE, top_p: TOP_P, tools: tools_ref, tool_choice, stream: false };
        let resp = self
            .http
            .post(self.url())
            .bearer_auth(API_KEY)
            .json(&body)
            .send()
            .await
            .map_err(|e| LlmError::Unreachable { base_url: self.base_url.clone(), reason: e.to_string() })?;
        let status = resp.status();
        if !status.is_success() {
            let body = resp.text().await.unwrap_or_default();
            return Err(LlmError::Api { status: status.as_u16(), body });
        }
        let parsed: serde_json::Value = resp
            .json()
            .await
            .map_err(|e| LlmError::Api { status: 200, body: e.to_string() })?;
        let message = parsed
            .pointer("/choices/0/message")
            .ok_or_else(|| LlmError::Api { status: 200, body: "missing choices[0].message".into() })?;
        // Ollama sometimes returns content as a list of typed parts — join
        // the `text` fields (parity: `_content_to_text` in agent.py).
        let content = match message.get("content") {
            Some(serde_json::Value::String(s)) => Some(s.clone()),
            Some(serde_json::Value::Array(parts)) => Some(
                parts
                    .iter()
                    .filter_map(|p| p.get("text").and_then(|t| t.as_str()).map(str::to_string))
                    .collect(),
            ),
            _ => None,
        };
        let tool_calls = message
            .get("tool_calls")
            .and_then(|t| t.as_array())
            .map(|arr| {
                arr.iter()
                    .filter_map(|tc| {
                        let id = tc.get("id")?.as_str()?.to_string();
                        let function = tc.get("function")?;
                        let name = function.get("name")?.as_str()?.to_string();
                        let arguments = function.get("arguments").and_then(|a| a.as_str()).unwrap_or("{}").to_string();
                        Some(CompleteToolCall { id, name, arguments })
                    })
                    .collect()
            })
            .unwrap_or_default();
        Ok(CompleteResult { content, tool_calls })
    }

    /// OpenAI-compatible embeddings — the codebase RAG query vector (parity:
    /// `codebase.py`'s `OpenAIEmbeddings`). Returns `data[0].embedding`; a
    /// malformed or empty body is a typed `Api` error, never a panic.
    pub async fn embed(&self, input: impl Into<String>) -> Result<Vec<f32>, LlmError> {
        let body = serde_json::json!({ "model": self.model, "input": input.into() });
        let url = format!("{}/embeddings", self.base_url.trim_end_matches('/'));
        let resp = self
            .http
            .post(url)
            .bearer_auth(API_KEY)
            .json(&body)
            .send()
            .await
            .map_err(|e| LlmError::Unreachable { base_url: self.base_url.clone(), reason: e.to_string() })?;
        let status = resp.status();
        if !status.is_success() {
            let body = resp.text().await.unwrap_or_default();
            return Err(LlmError::Api { status: status.as_u16(), body });
        }
        let parsed: serde_json::Value = resp
            .json()
            .await
            .map_err(|e| LlmError::Api { status: 200, body: e.to_string() })?;
        let arr = parsed
            .pointer("/data/0/embedding")
            .and_then(|v| v.as_array())
            .ok_or_else(|| LlmError::Api { status: 200, body: "missing data[0].embedding".into() })?;
        let vec: Vec<f32> = arr.iter().filter_map(|x| x.as_f64().map(|f| f as f32)).collect();
        if vec.is_empty() {
            return Err(LlmError::Api { status: 200, body: "empty embedding vector".into() });
        }
        Ok(vec)
    }

    /// Streaming completion (SSE) — the agent step. Returns an async stream
    /// of parsed `data:` payloads; `[DONE]` ends the stream.
    pub async fn stream(
        &self,
        messages: &[Message],
        tools: Option<Vec<serde_json::Value>>,
    ) -> Result<SseStream, LlmError> {
        let tools_ref: Option<&[serde_json::Value]> = tools.as_deref();
        let body = RequestBody { model: &self.model, messages, temperature: TEMPERATURE, top_p: TOP_P, tools: tools_ref, tool_choice: None, stream: true };
        let resp = self
            .http
            .post(self.url())
            .bearer_auth(API_KEY)
            .json(&body)
            .send()
            .await
            .map_err(|e| LlmError::Unreachable { base_url: self.base_url.clone(), reason: e.to_string() })?;
        let status = resp.status();
        if !status.is_success() {
            let body = resp.text().await.unwrap_or_default();
            return Err(LlmError::Api { status: status.as_u16(), body });
        }
        Ok(SseStream {
            stream: resp.bytes_stream().boxed(),
            buf: Vec::new(),
            done: false,
        })
    }
}

/// Hand-rolled SSE line parser (plan §5 step 5 / decision §9.1): tolerates
/// byte-chunk-boundary splits, CRLF, comments (`: keep-alive`) and `data:`
/// payloads split across network chunks. `[DONE]` ends the stream.
pub struct SseStream {
    stream: futures_util::stream::BoxStream<'static, Result<bytes::Bytes, reqwest::Error>>,
    buf: Vec<u8>,
    done: bool,
}

impl SseStream {
    /// Classify one line. `None` = "not a data event, keep going".
    fn handle_line(&mut self, line: &str) -> Option<Result<StreamChunk, LlmError>> {
        let line = line.trim_end_matches([' ', '\r']);
        if line.is_empty() || line.starts_with(':') {
            return None;
        }
        let Some(rest) = line.strip_prefix("data:") else {
            return None;
        };
        let payload = rest.trim();
        if payload == "[DONE]" {
            self.done = true;
            return None;
        }
        match serde_json::from_str::<StreamChunk>(payload) {
            Ok(chunk) => Some(Ok(chunk)),
            Err(e) => Some(Err(LlmError::Api { status: 200, body: format!("invalid SSE data: {e}") })),
        }
    }
}

impl Stream for SseStream {
    type Item = Result<StreamChunk, LlmError>;

    fn poll_next(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        loop {
            if let Some(pos) = self.buf.iter().position(|b| *b == b'\n') {
                let line_bytes: Vec<u8> = self.buf.drain(0..=pos).collect();
                let line = String::from_utf8_lossy(&line_bytes);
                if let Some(item) = self.handle_line(&line) {
                    return Poll::Ready(Some(item));
                }
                continue;
            }
            if self.done {
                return Poll::Ready(None);
            }
            match Pin::new(&mut self.stream).poll_next(cx) {
                Poll::Ready(Some(Ok(bytes))) => {
                    self.buf.extend_from_slice(&bytes);
                    continue;
                }
                Poll::Ready(Some(Err(e))) => {
                    return Poll::Ready(Some(Err(LlmError::Unreachable {
                        base_url: String::new(),
                        reason: format!("stream interrupted: {e}"),
                    })))
                }
                Poll::Ready(None) => {
                    // EOF: drain a trailing line without a final newline.
                    if !self.buf.is_empty() {
                        let line = String::from_utf8_lossy(&self.buf).into_owned();
                        self.buf.clear();
                        if let Some(item) = self.handle_line(&line) {
                            return Poll::Ready(Some(item));
                        }
                    }
                    return Poll::Ready(None);
                }
                Poll::Pending => return Poll::Pending,
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use futures_util::StreamExt;
    use serde_json::json;
    use wiremock::matchers::{body_json, header, method, path};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    fn client(server: &MockServer) -> LlmClient {
        LlmClient::new(format!("{}/v1", server.uri()), "qwen3.8:latest")
    }

    async fn complete_result(client: &LlmClient) -> CompleteResult {
        client
            .complete(
                &[Message::user("hi")],
                None,
                None,
            )
            .await
            .expect("complete")
    }

    // -- non-streaming (evaluator path) --------------------------------------

    #[tokio::test]
    async fn complete_parses_content_and_sends_canonical_body() {
        let server = MockServer::start().await;
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .and(header("authorization", "Bearer ollama"))
            .and(body_json(json!({
                "model": "qwen3.8:latest",
                "messages": [{"role": "user", "content": "hi"}],
                "temperature": 0.0,
                "top_p": 0.95,
                "stream": false
            })))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "choices": [{"message": {"role": "assistant", "content": "Hello world"}}]
            })))
            .expect(1)
            .mount(&server)
            .await;

        let result = complete_result(&client(&server)).await;
        assert_eq!(result.content.as_deref(), Some("Hello world"));
        assert!(result.tool_calls.is_empty());
    }

    #[tokio::test]
    async fn complete_parses_tool_call_and_forwards_tool_choice() {
        let server = MockServer::start().await;
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .and(body_json(json!({
                "model": "qwen3.8:latest",
                "messages": [{"role": "user", "content": "Wie richte ich MQTT ein?"}],
                "temperature": 0.0,
                "top_p": 0.95,
                "tools": [json!({"type": "function", "function": {
                    "name": "set_language",
                    "description": "Report the language of the query.",
                    "parameters": {
                        "type": "object",
                        "properties": {"language": {"type": "string", "enum": ["de", "en"]}},
                        "required": ["language"]
                    }
                }})],
                "tool_choice": "required",
                "stream": false
            })))
            .respond_with(ResponseTemplate::new(200).set_body_json(json!({
                "choices": [{"message": {"role": "assistant", "content": null,
                    "tool_calls": [{"id": "call_42", "type": "function",
                        "function": {"name": "set_language",
                                    "arguments": "{\"language\": \"de\"}"}}]}}]
            })))
            .expect(1)
            .mount(&server)
            .await;

        let tools = vec![json!({"type": "function", "function": {
            "name": "set_language",
            "description": "Report the language of the query.",
            "parameters": {
                "type": "object",
                "properties": {"language": {"type": "string", "enum": ["de", "en"]}},
                "required": ["language"]
            }
        }})];
        let result = client(&server)
            .complete(
                &[Message::user("Wie richte ich MQTT ein?")],
                Some(tools),
                Some("required"),
            )
            .await
            .expect("complete");
        assert!(result.content.is_none());
        assert_eq!(result.tool_calls.len(), 1);
        assert_eq!(result.tool_calls[0].id, "call_42");
        assert_eq!(result.tool_calls[0].name, "set_language");
        assert_eq!(result.tool_calls[0].arguments, "{\"language\": \"de\"}");
    }

    #[tokio::test]
    async fn complete_surfaces_api_error_verbatim() {
        let server = MockServer::start().await;
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .respond_with(ResponseTemplate::new(400).set_body_json(json!({
                "error": {"message": "model qwen3.8:latest not found"}
            })))
            .expect(1)
            .mount(&server)
            .await;

        let err = client(&server)
            .complete(&[Message::user("hi")], None, None)
            .await
            .expect_err("must fail");
        match err {
            LlmError::Api { status, body } => {
                assert_eq!(status, 400);
                assert!(body.contains("model qwen3.8:latest not found"));
            }
            other => panic!("expected Api error, got {other}"),
        }
    }

    #[tokio::test]
    async fn complete_reports_unreachable_when_connection_refused() {
        // 127.0.0.1 port 1 (discard) is closed on this host → clean Unreachable.
        let c = LlmClient::new("http://127.0.0.1:1/v1", "qwen3.8:latest");
        let err = c.complete(&[Message::user("hi")], None, None)
            .await
            .expect_err("must fail");
        match err {
            LlmError::Unreachable { base_url, reason } => {
                assert!(base_url == "http://127.0.0.1:1/v1");
                assert!(!reason.is_empty());
            }
            other => panic!("expected Unreachable, got {other}"),
        }
    }

    // -- streaming (agent path) ----------------------------------------------

    fn sse(chunks: &[&str], done: bool) -> String {
        let mut body = String::new();
        for c in chunks { body.push_str(&format!("data: {c}\n\n")); }
        if done { body.push_str("data: [DONE]\n\n"); }
        body
    }

    async fn collect(client: &LlmClient) -> Vec<Result<StreamChunk, LlmError>> {
        let mut items = Vec::new();
        let mut stream = client
            .stream(&[Message::user("hi")], None)
            .await
            .expect("stream start");
        while let Some(item) = stream.next().await {
            items.push(item);
        }
        items
    }

    #[tokio::test]
    async fn stream_reassembles_text_chunks_and_stops_on_done() {
        let server = MockServer::start().await;
        let body = sse(
            &[
                r#"{"choices":[{"delta":{"role":"assistant","content":"Hel"},"index":0}],"model":"qwen3.8:latest"}"#,
                r#"{"choices":[{"delta":{"content":"lo"},"index":0}],"model":"qwen3.8:latest"}"#,
                r#"{"choices":[{"delta":{"content":" world"},"finish_reason":"stop","index":0}],"model":"qwen3.8:latest"}"#,
            ],
            true,
        );
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .respond_with(ResponseTemplate::new(200)
                .insert_header("content-type", "text/event-stream")
                .set_body_string(body))
            .expect(1)
            .mount(&server)
            .await;

        let items = collect(&client(&server)).await;
        let texts: Vec<String> = items
            .into_iter()
            .map(|r| r.expect("ok"))
            .filter_map(|c| c.choices.first().and_then(|c| c.delta.content.as_ref()).map(|v| v.as_str().unwrap_or_default().to_string()))
            .collect();
        assert_eq!(texts, vec!["Hel", "lo", " world"]);
    }


    #[tokio::test]
    async fn stream_carries_tool_call_argument_fragments_raw() {
        let server = MockServer::start().await;
        // The model emits tool_call arguments split across two deltas — the
        // client must hand both fragments through untouched (reassembly is
        // the agent loop's job, plan §6 risk 2).
        let body = sse(
            &[
                r#"{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"search_instar_wiki","arguments":"{\"quer"}}]}}],"model":"qwen3.8:latest"}"#,
                r#"{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"y\": \"mqtt\"}"}}]},"finish_reason":"tool_calls"}],"model":"qwen3.8:latest"}"#,
            ],
            true,
        );
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .respond_with(ResponseTemplate::new(200)
                .insert_header("content-type", "text/event-stream")
                .set_body_string(body))
            .expect(1)
            .mount(&server)
            .await;

        let items = collect(&client(&server)).await;
        let calls: Vec<(String, String)> = items
            .into_iter()
            .map(|r| r.expect("ok"))
            .filter_map(|c| c.choices.into_iter().next())
            .filter_map(|c| {
                let mut name = String::new();
                let mut args = String::new();
                for tc in c.delta.tool_calls.into_iter().flatten() {
                    name.push_str(&tc.function.as_ref().and_then(|f| f.name.clone()).unwrap_or_default());
                    args.push_str(&tc.function.as_ref().and_then(|f| f.arguments.clone()).unwrap_or_default());
                }
                if name.is_empty() && args.is_empty() { None } else { Some((name, args)) }
            })
            .collect();
        assert_eq!(
            calls,
            vec![
                ("search_instar_wiki".to_string(), r#"{"quer"#.to_string()),
                (String::new(), r#"y": "mqtt"}"#.to_string()),
            ]
        );
    }

    #[tokio::test]
    async fn stream_tolerates_keepalive_comments_and_crlf() {
        let server = MockServer::start().await;
        // Real servers mix SSE comments/keep-alives in. CRLF line endings.
        let body = ": keepalive\r\n\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"A\"}}]}\r\n\n: another\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"B\"}}]}\r\n\r\ndata: [DONE]\r\n\r\n";
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .respond_with(ResponseTemplate::new(200)
                .insert_header("content-type", "text/event-stream")
                .set_body_string(body.to_string()))
            .expect(1)
            .mount(&server)
            .await;

        let items = collect(&client(&server)).await;
        let texts: Vec<String> = items
            .into_iter()
            .map(|r| r.expect("ok"))
            .filter_map(|c| c.choices.first().and_then(|c| c.delta.content.as_ref()).map(|v| v.as_str().unwrap_or_default().to_string()))
            .collect();
        assert_eq!(texts, vec!["A", "B"]);
    }

    #[tokio::test]
    async fn stream_errors_on_malformed_data_line() {
        let server = MockServer::start().await;
        let body = "data: {not json}\n\ndata: [DONE]\n\n";
        Mock::given(method("POST"))
            .and(path("/v1/chat/completions"))
            .respond_with(ResponseTemplate::new(200)
                .insert_header("content-type", "text/event-stream")
                .set_body_string(body.to_string()))
            .expect(1)
            .mount(&server)
            .await;

        let mut stream = client(&server).stream(&[Message::user("hi")], None).await.expect("start");
        let item = stream.next().await.expect("first item");
        match item {
            Err(LlmError::Api { body, .. }) => assert!(body.contains("invalid SSE data")),
            other => panic!("expected malformed-data error, got {other:?}"),
        }
    }
}
