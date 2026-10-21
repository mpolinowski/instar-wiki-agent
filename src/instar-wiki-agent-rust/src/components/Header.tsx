import { UI_CODES, langLabel, type Lang, type Strings } from "../i18n";

/**
 * Header (plan step 18): title + subtitle, the EN/DE *interface* toggle
 * (segmented) and New chat on one row, then the one-line note that the
 * toggle only affects menus — the answer language is the evaluator's call.
 */

interface HeaderProps {
  strings: Strings;
  lang: Lang;
  onLangChange: (lang: Lang) => void;
  onNewChat: () => void;
}

export function Header({ strings, lang, onLangChange, onNewChat }: HeaderProps) {
  return (
    <header className="header">
      <div>
        <h1 className="header-title">
          <span className="material-symbols-rounded" aria-hidden>
            videocam
          </span>
          {strings.title}
        </h1>
        <p className="header-subtitle">{strings.subtitle}</p>
      </div>

      <div className="header-controls">
        <span className="seg-label">
          <span className="material-symbols-rounded" aria-hidden>
            translate
          </span>
          {strings.interface_language}
        </span>
        <div className="segmented" role="radiogroup" aria-label={strings.interface_language}>
          {UI_CODES.map((code) => (
            <button
              key={code}
              type="button"
              role="radio"
              aria-checked={code === lang}
              className={code === lang ? "is-active" : undefined}
              onClick={() => onLangChange(code)}
            >
              {langLabel(code)}
            </button>
          ))}
        </div>
        <button type="button" className="btn" onClick={onNewChat}>
          <span className="material-symbols-rounded" aria-hidden>
            refresh
          </span>
          {strings.new_chat}
        </button>
      </div>

      <p className="header-note">{strings.language_note}</p>
    </header>
  );
}
