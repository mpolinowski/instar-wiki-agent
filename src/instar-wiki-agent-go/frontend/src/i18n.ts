/**
 * Localized interface strings — a verbatim port of the authoritative
 * `STRINGS` table in `src/instar_wiki_agent/main.py` (plan step 17).
 *
 * Cosmetic only: which language the *answer* is written in is decided
 * independently by the agent's evaluator node from the language of the
 * question.
 */

export type Lang = "en" | "de";

export const UI_CODES: readonly Lang[] = ["en", "de"];

export interface Strings {
  title: string;
  subtitle: string;
  placeholder: string;
  thinking: string;
  search: string;
  executing: string;
  rejecting: string;
  thought: string;
  approval_title: string;
  approval_hint: string;
  approval_ready: string;
  approve: string;
  reject: string;
  expires: string;
  interface_language: string;
  language_note: string;
  error_prefix: string;
  no_response: string;
  new_chat: string;
  try_asking: string;
  suggestions: readonly [string, string, string];
}

export const STRINGS: Record<Lang, Strings> = {
  en: {
    title: "INSTAR Wiki",
    subtitle:
      "Ask anything about INSTAR cameras. Answers are pulled live from " +
      "the official INSTAR Wiki and cited with their URLs. You can also " +
      "inspect or change settings on your own camera — every change " +
      "needs your approval first.",
    placeholder:
      "Type your question here, e.g. 'How do I configure the INSTAR MQTT Broker?'" +
      " or 'Turn on motion area 1'",
    thinking: "Thinking",
    search: "Searching the wiki",
    // `main.py` uses these same two strings for the resume status cue AND the
    // in-panel caption — verbatim, full sentences (Step 5 owns the wording).
    executing: "Applying the approved changes...",
    rejecting: "Cancelling the plan. No changes will be made.",
    thought: "Thought",
    approval_title: "Approve these camera changes?",
    approval_hint: "Nothing has been written to the camera yet.",
    approval_ready: "Plan ready for your approval",
    approve: "Approve & apply",
    reject: "Reject",
    expires: "This approval expires in {seconds} seconds.",
    interface_language: "Interface language",
    language_note:
      "Menus only — the answer always follows the language of your question.",
    error_prefix: "Something went wrong: ",
    no_response: "The agent returned no answer.",
    new_chat: "New chat",
    try_asking: "Try asking:",
    suggestions: [
      "How do I configure the INSTAR MQTT Broker?",
      "Which ONVIF profile do INSTAR cameras support?",
      "What PoE power do INSTAR cameras draw?",
    ],
  },
  de: {
    title: "INSTAR Wiki",
    subtitle:
      "Stelle alles rund um INSTAR Kameras. Antworten werden live aus dem " +
      "offiziellen INSTAR-Wiki geholt und mit ihren URLs zitiert. Du kannst " +
      "auch Einstellungen deiner eigenen Kamera prüfen oder ändern — jede " +
      "Änderung braucht erst deine Genehmigung.",
    placeholder:
      "Gib hier deine Frage ein, z. B. 'Wie konfiguriere ich den INSTAR MQTT " +
      "Broker?' oder 'Schalte Bewegungsfläche 1 ein'",
    thinking: "Denke nach",
    search: "Durchsuche das Wiki",
    executing: "Genehmigte Änderungen werden angewendet...",
    rejecting: "Plan wird verworfen. Es werden keine Änderungen vorgenommen.",
    thought: "Nachgedacht",
    approval_title: "Diese Kameraveränderungen genehmigen?",
    approval_hint: "Es wurde noch nichts auf die Kamera geschrieben.",
    approval_ready: "Plan bereit zur Genehmigung",
    approve: "Genehmigen & anwenden",
    reject: "Ablehnen",
    expires: "Diese Genehmigung läuft in {seconds} Sekunden ab.",
    interface_language: "Oberflächensprache",
    language_note:
      "Betrifft nur die Menüs — die Antwort richtet sich immer nach der " +
      "Sprache deiner Frage.",
    error_prefix: "Etwas ist schiefgelaufen: ",
    no_response: "Der Agent hat keine Antwort zurückgegeben.",
    new_chat: "Neuer Chat",
    try_asking: "Probiere:",
    suggestions: [
      "Wie konfiguriere ich den INSTAR MQTT Broker?",
      "Welches ONVIF-Profil unterstützen INSTAR Kameras?",
      "Welche PoE-Leistung ziehen INSTAR Kameras?",
    ],
  },
};

/** Localized label for a UI language code (segmented control options). */
export function langLabel(code: Lang): string {
  return code === "en" ? "English" : "German";
}

/** Lookup with the same fallback Python's `STRINGS.get(lang, STRINGS["en"])` had. */
export function t(lang: Lang): Strings {
  return STRINGS[lang] ?? STRINGS.en;
}
