package core

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
)

// Language-detection parity notes (§4.4): Go sends the EXACT Python
// evaluator wire — bind_tools([model_schema]) (schema in
// EvaluatorToolSchema, no tool_choice), the same prompt — and the
// acceptance, retry budget, text fallback and failure message are 1:1 with
// Python's evaluator_node:
//
//   - 3 attempts, each accepting BOTH a schema-valid tool call AND a
//     parseable de/en in the reply text (in that preference order);
//   - only after all 3 fail, the exact Python RuntimeError text;
//   - the endpoints are DERIVED from the language (§4.4) — the model's
//     (ignored) wiki_base/wiki_api arguments never pick a pair.
//
// parity_test.go re-extracts the failure message from the Python source
// on every run, so a reword can never go quiet.

// EvaluatorError is the language step's last-resort failure.
type EvaluatorError struct{ Message string }

func (e *EvaluatorError) Error() string { return e.Message }

// EvaluatorExhaustedMessage — verbatim Python RuntimeError text
// (evaluator_node, after the 3-attempt budget).
const EvaluatorExhaustedMessage = "The language-evaluation step did not return a usable result after 3 attempts (no tool call and no parseable 'de'/'en' text). Check the LLM endpoint and model."

// EvaluatorAttempts is the parity retry budget (Python: range(3)).
const EvaluatorAttempts = 3

// runEvaluator runs the language step for one turn and returns the decided
// language plus that language's wiki endpoint pair. Transport/LLM errors
// propagate untouched — RunStream turns them into the "error" event,
// exactly like Python's stream_query try/except.
func (a *Agent) runEvaluator(ctx context.Context, query string) (language, wikiBase, wikiAPI string, err error) {
	for attempt := 0; attempt < EvaluatorAttempts; attempt++ {
		msg, callErr := a.LLM.Complete(ctx,
			[]Message{SystemMessage(EvaluatorSystemPrompt), UserMessage(query)},
			LlmOptions{
				Temperature: floatPtr(EvaluatorTemperature), // parity: evaluator client — NO top_p
				Tools:       []map[string]any{EvaluatorToolSchema()},
				// NO tool_choice: parity — LangChain's bind_tools sends none,
				// and the live model fills all three required fields on its
				// own (the set_language + tool_choice:"required" adaptation
				// from plan D3 measurably broke the call: 0/3 vs 6/6).
			})
		if callErr != nil {
			return "", "", "", callErr
		}
		// Preference order (parity): valid tool call first, text fallback
		// second.
		if lang := languageFromToolCall(msg); lang != "" {
			return a.bindLanguage(lang)
		}
		if lang := languageFromText(msg.Text()); lang != "" {
			return a.bindLanguage(lang)
		}
	}
	return "", "", "", &EvaluatorError{Message: EvaluatorExhaustedMessage}
}

// bindLanguage derives the endpoints from the decision — the single source
// of truth (parity with evaluator_node: a weird structured-output call that
// disagrees with its own text can't cause "answer in German / search the
// English wiki").
// NAMED-RETURN TRAP (caught by engine_test.go): the blank return parameter
// `language` reads back as "" even after the German branch runs, so the
// caller gets the right WIKI PAIR and the wrong PROMPT. Return `lang`
// explicitly.
func (a *Agent) bindLanguage(lang string) (language, wikiBase, wikiAPI string, err error) {
	if lang == LanguageGerman {
		return lang, a.DE.Base, a.DE.API, nil
	}
	return lang, a.EN.Base, a.EN.API, nil
}

// languageFromToolCall validates the model's tool-call arguments the way
// Python's model_schema(**args) does: all three fields present, language one
// of the exact enum words. (Python binds the pydantic model, whose three
// required fields force wiki_base/wiki_api presence even though they are
// ignored server-side — matched here for accept/reject parity.)
func languageFromToolCall(msg Message) string {
	for _, tc := range msg.ToolCalls {
		var args map[string]any
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			continue
		}
		lang, ok := args["language"].(string)
		if !ok {
			continue
		}
		if _, ok := args["wiki_base"].(string); !ok {
			continue
		}
		if _, ok := args["wiki_api"].(string); !ok {
			continue
		}
		if lang == LanguageGerman || lang == LanguageEnglish {
			return lang
		}
	}
	return ""
}

var evaluatorTokenSplit = regexp.MustCompile(`[^a-z]+`)

// languageFromText is the parity port of _language_from_text: standalone
// tokens only, so a rambling answer that merely CONTAINS "de" or "en"
// (inside "default", "engine", ...) cannot misfire. German is checked first
// (Python sets intersection order), so an answer with both markers is
// German. Returns "" where Python returns None.
//
// (The list-of-parts content shape is pre-normalized by the LLM client's
// content join — same joined text Python builds before tokenizing.)
func languageFromText(text string) string {
	tokens := map[string]bool{}
	for _, tok := range evaluatorTokenSplit.Split(strings.ToLower(text), -1) {
		tokens[tok] = true
	}
	if tokens["de"] || tokens["deutsch"] || tokens["german"] {
		return LanguageGerman
	}
	if tokens["en"] || tokens["english"] {
		return LanguageEnglish
	}
	return ""
}
