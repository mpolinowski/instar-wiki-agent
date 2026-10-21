//! Manual live smoke test against local Ollama (not part of `cargo test`).
//! Usage: cargo run --example live_chat
use futures_util::StreamExt;

use instar_wiki_agent_rust_lib::core::llm::LlmClient;
use instar_wiki_agent_rust_lib::core::messages::Message;

#[tokio::main]
async fn main() {
    let c = LlmClient::default();

    // 1) non-streaming
    let r = c
        .complete(
            &[
                Message::system("You are a language expert. Reply with de or en only."),
                Message::user("Wie richte ich den MQTT Broker ein?"),
            ],
            None,
            None,
        )
        .await
        .expect("complete");
    println!("COMPLETE content: {:?}", r.content);
    println!("COMPLETE tools:   {:?}", r.tool_calls);

    // 2) SSE streaming
    let mut s = c.stream(&[Message::user("Say exactly: one two three")], None).await.expect("stream start");
    let mut out = String::new();
    let mut n = 0u32;
    while let Some(chunk) = s.next().await {
        let chunk = chunk.expect("chunk ok");
        n += 1;
        if let Some(choice) = chunk.choices.first().and_then(|c| c.delta.content.as_ref()) {
            if let Some(t) = choice.as_str() {
                out.push_str(t);
                print!("{t}");
            }
        }
    }
    println!("\nSTREAM chunks: {n}  text: {out}");
    assert!(!out.is_empty(), "empty stream");
    println!("LIVE_SMOKE_OK");
}
