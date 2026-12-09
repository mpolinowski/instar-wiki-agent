/**
 * The approval panel's plan renderer — a verbatim TS port of
 * `instar_wiki_agent.commands.format_change_lines` (the Python UI already
 * uses it for `st.code`), so a plan reads exactly the same in all three apps:
 *
 *   - mdattr/area=1: enable=1, s=85
 *   - coverattr/area=2: enable=0
 *   - odattr: enable=1
 *   - sdaction (no fields): (no fields)
 *
 * The only registry knowledge it needs is *which commands are group-scoped
 * and their key field* (a flat command never shows a key), taken from the
 * 5 entries with a non-nil `KeyField` in `core/commands.go` (itself ordered
 * like `commands.py::COMMANDS`). Field order is `sorted(params.items())` —
 * key order — exactly as Python.
 */

/** group-scoped command id → its key field (absent ⇒ flat command). */
const GROUP_KEY_FIELD: Record<string, string> = {
  sdaction: "type",
  ftpaction: "type",
  coverattr: "area",
  mdattr: "area",
  scheduleex: "ename",
};

/** Close enough to CPython `repr()` for a non-dict change (defensive path —
 *  the server-side `validate_changes` guarantees dicts, so this is the shape
 *  of "should never happen", rendered rather than crashed on). */
function pyRepr(value: unknown): string {
  if (value === null || value === undefined) return "None";
  if (typeof value === "boolean") return value ? "True" : "False";
  if (typeof value === "number") return String(value);
  if (typeof value === "string")
    return `'${value.replace(/\\/g, "\\\\").replace(/'/g, "\\'")}'`;
  if (Array.isArray(value)) return `[${value.map(pyRepr).join(", ")}]`;
  return String(value);
}

/** Render a pending plan as human-readable lines (see module doc for shape). */
export function formatChangeLines(changes: unknown[]): string[] {
  const lines: string[] = [];
  for (const change of changes ?? []) {
    if (typeof change !== "object" || change === null || Array.isArray(change)) {
      lines.push(`- ${pyRepr(change)}`);
      continue;
    }
    const c = change as Record<string, unknown>;
    const rawId = c["command_id"];
    const command_id = typeof rawId === "string" ? rawId : "?";
    const key = c["key"] ?? null; // Python `change.get("key")` → None when absent
    const keyName = GROUP_KEY_FIELD[command_id]; // undefined for flat commands
    const prefix =
      keyName && key !== null && key !== undefined
        ? `${command_id}/${keyName}=${key}`
        : command_id;
    const params = (c["params"] ?? {}) as Record<string, unknown>;
    const fields = Object.keys(params)
      .sort()
      .map((k) => `${k}=${params[k]}`)
      .join(", ");
    lines.push(fields ? `- ${prefix}: ${fields}` : `- ${prefix}: (no fields)`);
  }
  return lines;
}