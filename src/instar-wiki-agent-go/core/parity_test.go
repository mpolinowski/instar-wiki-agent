package core

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// PythonParity runs one comparison program inside the repo's venv and
// compares the Go constants/schemas against the LIVE Python reference
// (src/instar_wiki_agent). It fails with a per-field drift report on any
// mismatch — a word-drop in a prompt, a schema adaptation, an enum rename
// can never go quiet again.
func TestPythonParity(t *testing.T) {
	root := pyRoot(t)
	pyBin := filepath.Join(root, ".venv", "bin", "python")

	exp := map[string]any{
		"base_prompt":             BaseSystemPrompt,
		"camera_rules":            CameraSystemRules,
		"codebase_rules":          CodebaseRules,
		"evaluator_prompt":        EvaluatorSystemPrompt,
		"command_reference":       CommandReference(),
		"phase3_prompt_en":        (&Agent{}).SystemPrompt(LanguageEnglish),
		"search_schema":           SearchTool{}.Schema(),
		"scrape_schema":           ScrapeTool{}.Schema(),
		"investigate_schema":      InvestigateSchema(),
		"propose_schema":          ProposeSchema(),
		"codebase_search_schema":  SearchCodebaseSchema(),
		"codebase_context_schema": GetCodeContextSchema(),
		"evaluator_schema":        EvaluatorToolSchema(),
		"evaluator_failure":       EvaluatorExhaustedMessage,
		"contract_strings": []string{
			"Search failed: ",
			"No wiki pages found for: ",
			"No code sections found for: ",
			"Refused: this tool only allows scraping pages from https://wiki.instar.com/",
			"Scrape failed: ",
			"... [truncated]",
			"Tool not found: ",
			"Tool call failed: ",
			"changes_json is not valid JSON: ",
		},
	}
	payload, err := json.Marshal(exp)
	if err != nil {
		t.Fatalf("marshal expectations: %v", err)
	}
	f, err := os.CreateTemp("", "go-parity-*")
	if err != nil {
		t.Fatalf("temp: %v", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	f.Close()

	cmd := exec.Command(pyBin, "-c", parityProgram, f.Name())
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if len(out) > 0 {
		t.Logf("python side: %s", out)
	}
	if err != nil {
		t.Fatalf("python parity failed: %v\n%s", err, out)
	}
}

// pyRoot locates the repo root (two levels up from core/) and verifies the
// venv interpreter exists; skips cleanly on a machine without it.
func pyRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../../")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	pyBin := filepath.Join(root, ".venv", "bin", "python")
	if _, err := os.Stat(pyBin); err != nil {
		t.Skipf("Python reference not present (%s) — parity checks need the venv; run with the repo root checked out", pyBin)
	}
	return root
}

// parityProgram: compare the Go expectations (JSON in argv[1]) against the
// live Python package.
const parityProgram = `
import inspect, json, re, sys
from typing import get_args

import instar_wiki_agent.agent as a
from instar_wiki_agent import commands as C
from langchain_core.utils.function_calling import convert_to_openai_tool

exp = json.load(open(sys.argv[1]))
fails = []

def check(name, go, py):
    if go != py:
        fails.append((name, repr(go)[:600], repr(py)[:600]))

# 1. The three prompt constants, byte-exact.
check("BASE_SYSTEM_PROMPT", exp["base_prompt"], a.BASE_SYSTEM_PROMPT)
check("CAMERA_SYSTEM_RULES", exp["camera_rules"], a.CAMERA_SYSTEM_RULES)
check("CODEBASE_RULES", exp["codebase_rules"], a.CODEBASE_RULES)
# The command-id reference now sits INSIDE the agent system prompt (step 2
# assembly) — pin it byte-exact so no reformatting of the id list can go
# quiet.
check("COMMAND_REFERENCE", exp["command_reference"], C.command_reference())

# 2. The evaluator system prompt: literal inside evaluator_node's source —
#    extract and concatenate the string literals there.
src = inspect.getsource(a.evaluator_node)
m = re.search(r'\("system",\s*((?:"[^"]*"\s*)+)', src)
if not m:
    fails.append(("evaluator system prompt", "literal not found in evaluator_node", src[:300]))
else:
    check("EVALUATOR_SYSTEM_PROMPT", exp["evaluator_prompt"], "".join(re.findall(r'"([^"]*)"', m.group(1))))

# 3. Tool schemas: semantic JSON equality against what LangChain actually
#    hands to Ollama (key order is not part of the contract).
def canon(v):
    return json.loads(json.dumps(v, sort_keys=True))

tool = a.make_search_tool("https://search.instar.wiki", "https://wiki.instar.com/en")
if canon(convert_to_openai_tool(tool)) != canon(exp["search_schema"]):
    fails.append(("search_instar_wiki schema", json.dumps(exp["search_schema"], sort_keys=True), json.dumps(convert_to_openai_tool(tool), sort_keys=True)))
if canon(convert_to_openai_tool(a.scrape_wiki_page)) != canon(exp["scrape_schema"]):
    fails.append(("scrape_wiki_page schema", json.dumps(exp["scrape_schema"], sort_keys=True), json.dumps(convert_to_openai_tool(a.scrape_wiki_page), sort_keys=True)))
if canon(convert_to_openai_tool(a.investigate_device)) != canon(exp["investigate_schema"]):
    fails.append(("investigate_device schema", json.dumps(exp["investigate_schema"], sort_keys=True), json.dumps(convert_to_openai_tool(a.investigate_device), sort_keys=True)))
if canon(convert_to_openai_tool(a.propose_device_changes)) != canon(exp["propose_schema"]):
    fails.append(("propose_device_changes schema", json.dumps(exp["propose_schema"], sort_keys=True), json.dumps(convert_to_openai_tool(a.propose_device_changes), sort_keys=True)))
if canon(convert_to_openai_tool(a.search_codebase)) != canon(exp["codebase_search_schema"]):
    fails.append(("search_codebase schema", json.dumps(exp["codebase_search_schema"], sort_keys=True), json.dumps(convert_to_openai_tool(a.search_codebase), sort_keys=True)))
if canon(convert_to_openai_tool(a.get_code_context)) != canon(exp["codebase_context_schema"]):
    fails.append(("get_code_context schema", json.dumps(exp["codebase_context_schema"], sort_keys=True), json.dumps(convert_to_openai_tool(a.get_code_context), sort_keys=True)))

# 4. The evaluator's tool schema: the FULL wire shape of what LangChain
#    sends (convert_to_openai_tool of the model_schema pydantic model) —
#    name, the empty function description, all three properties with their
#    verbatim field descriptions, and the three-field required list. A
#    partial pin (enum + one description only) went quiet while the Go
#    schema still diverged from the live wire; this is the whole shape.
eval_tool = convert_to_openai_tool(a.model_schema)
if canon(eval_tool) != canon(exp["evaluator_schema"]):
    fails.append(("evaluator tool schema", json.dumps(exp["evaluator_schema"], sort_keys=True), json.dumps(eval_tool, sort_keys=True)))

# 5. Prompt invariant (Phase 9, step 2): the Go SystemPrompt assembly must
#    EQUAL Python's _system_prompt EXACTLY — base + language line + camera
#    rules + command reference + CODEBASE_RULES, in that order. (Upgraded
#    from a prefix check: Go's SystemPrompt now carries the codebase rules
#    too, so the full string must match, not just a prefix.)
state = {"query": "how do I set up MQTT?", "language": "English language"}
full = a._system_prompt(state)
if full != exp["phase3_prompt_en"]:
    fails.append(("system prompt full equality", repr(exp["phase3_prompt_en"])[:400], repr(full)[:400]))

# 6. The evaluator's last-resort failure message: concatenate the string
#    literals of the raise RuntimeError(...) in evaluator_node's source.
src = inspect.getsource(a.evaluator_node)
m = re.search(r"raise RuntimeError\((.*?)\n\s*\)", src, re.S)  # closing paren on its own line (the literal itself contains '(' / ')')
if not m:
    fails.append(("evaluator failure message", "raise RuntimeError(...) not found in evaluator_node", src[-300:]))
else:
    joined = "".join(re.findall(r'"([^"]*)"', m.group(1)))
    if exp["evaluator_failure"] != joined:
        fails.append(("evaluator failure message", repr(exp["evaluator_failure"])[:400], repr(joined)[:400]))

# 7. Model-visible contract strings: each Go constant must appear verbatim
#    in the Python source that raises it (search/scrape tools + tool_node).
#    (The @tool decorator wraps the function in a StructuredTool — unwrap.)
def src_of(f):
    try:
        return inspect.getsource(f)
    except TypeError:
        return inspect.getsource(f.func)

tool_source = src_of(a.make_search_tool) + src_of(a.scrape_wiki_page) + src_of(a.tool_node) + src_of(a.propose_device_changes) + src_of(a.search_codebase) + src_of(a.get_code_context)
for s in exp["contract_strings"]:
    if s not in tool_source:
        fails.append(("contract string", repr(s), "not found in make_search_tool/scrape_wiki_page/tool_node/propose_device_changes/search_codebase/get_code_context source"))

if fails:
    for name, go, py in fails:
        print(f"DRIFT {name}:\n  go: {go}\n  py: {py}")
    sys.exit(1)
print("parity ok")
`
