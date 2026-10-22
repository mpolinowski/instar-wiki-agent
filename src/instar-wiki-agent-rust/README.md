# INSTAR Wiki Agent

A desktop app that answers questions about INSTAR cameras from the official
INSTAR Wiki — live, in the language you asked in, with the wiki URLs it
actually used.

How to run it, what each part of the window does, and how to fix things when
they go quiet. (Architecture, testing, and migration history live in the
repository root [`../README.md`](../README.md).)

## Before the first question

Three things have to be true, or the app will tell you exactly which one is
missing:

1. **Ollama is running** on this machine, default address
   `http://localhost:11434`. Check with:

   ```bash
   curl http://localhost:11434/api/tags
   ```

2. **The model is pulled.** The app calls `qwen3.8:latest` (compile-time
   constant, no settings screen — see [Configuration](#configuration)):

   ```bash
   ollama list            # should show qwen3.8:latest
   ollama pull qwen3.8:latest
   ```

3. **The machine can reach the INSTAR Wiki**
   (`wiki.instar.com` search + page endpoints). The app will not answer from
   memory — every answer is grounded in what it retrieves, so an offline box
   gets an error turn, not an invented answer.

## Starting the app

- **Installed package** (deb/rpm built by the project): launch
  **INSTAR Wiki Agent** from the application menu.
- **From a source checkout:**

  ```bash
  npm install
  npm run tauri dev      # development window
  ```

## Asking a question

- **Type in the box at the bottom**, then press **Enter** (or the send
  button). **Shift+Enter** inserts a newline instead of sending.
- **No question yet?** The starter pills under *“Try asking:”* are real,
  working example questions — click one and it goes in as your question.

### What a turn looks like

1. Your question appears as a user bubble.
2. A status cue under it moves through the real stages:
   **Thinking → Searching the wiki → …** — and when the first word of the
   answer arrives it collapses into *“Thought”*.
3. The answer then streams in word by word (watch the cursor blink at the end
   while it's still arriving).
4. Wiki URLs in the answer are **clickable — they open in your normal
   browser**, never inside the app window. That's how you verify a claim:
   click the citation, read the page.

A turn that **fails** (Ollama down, wiki unreachable, …) never leaves an
empty answer behind — you get a single red *“Something went wrong: …”* cue
with the reason, and you can just ask again.

## One thing at a time

While an answer is streaming, the input box **and** the **New chat** button
are locked. This is deliberate: an in-flight stream is never interrupted.
Wait for the answer to finish (or the error cue), then continue.

- **New chat** clears the thread and starts fresh.
- **There is no conversation memory at all** — and this reaches *inside* a
  thread too. Every question, even the one you ask right after, starts from
  a blank slate: the agent does not remember the previous question in this
  window. Follow-ups need their own context; write a self-contained question
  ("the R750" → "the R750 V3 4K").

## About languages

- **The answer follows the language of your question.** Ask in German, get
  German (and the app searches the German wiki); ask in English, get English.
- The **interface language** switch in the header (English / German) only
  changes the app's own menus and labels — it never changes what language the
  agent will answer in. Don't expect the switch to “fix” an English reply to
  a German question; re-ask in German instead.

## Things that look wrong but are normal

- **The first visible word can take a while.** Runs on a local LLM with no
  cloud behind it; complex questions go through planning and several wiki
  searches before a single token lands. The status cue stays honest about
  which stage it's in — let it work.
- **Short, plain answers with links, no flourish.** The agent is instructed
  to answer only from retrieved wiki pages and cite the URLs it used, and to
  keep formatting simple. A terse, well-cited answer is the intended shape.
- **Two wordings of the same question can give different answers.** Local
  models are non-deterministic; what matters is that the citations match the
  claims.

## When it's actually broken

| You see | It means | Do this |
| --- | --- | --- |
| `Something went wrong: Ollama unreachable at http://localhost:11434/v1: …` | Ollama isn't running (or listens elsewhere) | `systemctl start ollama` or `ollama serve &`, then re-ask |
| `Something went wrong: LLM API error: HTTP 404: … not found …` | Ollama is up but the model isn't pulled | `ollama pull qwen3.8:latest` |
| Search-stage failures about the wiki, or an answer with no useful citations | No route to `wiki.instar.com` (offline, VPN, proxy) | Fix the network route; the app will not answer from memory by design |
| Answer arrives but seems off-topic | The model wandered | Re-ask with a tighter question — mention the camera series and the setting by name |

## Configuration

There is **no settings screen** by design. The model, endpoint, sampling,
and wiki endpoints are compile-time constants in
[`src-tauri/src/core/config.rs`](src-tauri/src/core/config.rs):

- `MODEL` — Ollama model tag (`qwen3.8:latest`)
- `BASE_URL` — Ollama's OpenAI-compatible endpoint (`http://localhost:11434/v1`)
- `TEMPERATURE` / `TOP_P` — sampling
- `WIKI_BASE_*` / `WIKI_API_*` — the wiki search + page endpoints per language

Change, rebuild (`npm run tauri build`), relaunch.
