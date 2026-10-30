/**
 * Unit pins for `formatChangeLines` — the TS port of
 * `instar_wiki_agent.commands.format_change_lines`. The App-level tests
 * already render the group + flat rows through the panel; these lock the
 * remaining shapes: empty params, a missing command_id, non-dict entries.
 */
import { describe, expect, it } from "vitest";
import { formatChangeLines } from "./approvalFormat";

describe("formatChangeLines (port of format_change_lines)", () => {
  it("renders group rows `id/key=value` and flat rows `id`, fields in key order", () => {
    expect(
      formatChangeLines([
        { command_id: "mdattr", key: 1, params: { s: 85, enable: 1 } },
        { command_id: "odattr", params: { enable: "1" } },
      ]),
    ).toEqual(["- mdattr/area=1: enable=1, s=85", "- odattr: enable=1"]);
  });

  it("renders `(no fields)` for empty params and `?` for a missing command_id", () => {
    expect(
      formatChangeLines([{ command_id: "sdaction", key: "x", params: {} }]),
    ).toEqual(["- sdaction/type=x: (no fields)"]);
    expect(formatChangeLines([{ params: { a: 1 } }])).toEqual(["- ?: a=1"]);
  });

  it("renders non-dict entries as `- <repr>` instead of crashing", () => {
    expect(formatChangeLines([42, "oops"])).toEqual(["- 42", "- 'oops'"]);
  });
});
