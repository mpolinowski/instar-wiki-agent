/**
 * Suggestion pills — shown only while the thread is empty (plan step 18 /
 * §3.2). One click becomes the prompt exactly like Streamlit's
 * `st.pills` selection.
 */

interface SuggestionPillsProps {
  title: string;
  suggestions: readonly string[];
  onPick: (suggestion: string) => void;
}

export function SuggestionPills({ title, suggestions, onPick }: SuggestionPillsProps) {
  return (
    <div className="pills">
      <p className="pills-title">{title}</p>
      <div className="pills-row">
        {suggestions.map((s) => (
          <button key={s} type="button" className="pill" onClick={() => onPick(s)}>
            {s}
          </button>
        ))}
      </div>
    </div>
  );
}
