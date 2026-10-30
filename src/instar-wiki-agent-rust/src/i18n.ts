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
      "the official INSTAR Wiki and cited with their URLs.",
    placeholder:
      "Type your question here, e.g. 'How do I configure the INSTAR MQTT Broker?'",
    thinking: "Thinking",
    search: "Searching the wiki",
    executing: "Executing",
    rejecting: "Rejecting",
    thought: "Thought",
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
      "offiziellen INSTAR-Wiki geholt und mit ihren URLs zitiert.",
    placeholder:
      "Gib hier deine Frage ein, z. B. 'Wie konfiguriere ich den INSTAR MQTT Broker?'",
    thinking: "Denke nach",
    search: "Durchsuche das Wiki",
    executing: "Führe aus",
    rejecting: "Lehne ab",
    thought: "Nachgedacht",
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
