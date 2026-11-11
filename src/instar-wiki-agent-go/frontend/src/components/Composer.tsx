import {useEffect, useRef} from "react";

/**
 * Bottom-pinned composer (plan step 18):
 *  - Enter submits, Shift+Enter inserts a newline
 *  - disabled (input *and* send) while a reply is streaming — Streamlit's
 *    `submit_mode="disable"` equivalent, so an in-flight stream is never
 *    interrupted
 */

interface ComposerProps {
  placeholder: string;
  value: string;
  onChange: (value: string) => void;
  onSubmit: () => void;
  disabled: boolean;
}

export function Composer({
  placeholder,
  value,
  onChange,
  onSubmit,
  disabled,
}: ComposerProps) {
  const ref = useRef<HTMLTextAreaElement>(null);

  // Auto-grow up to the CSS cap (mirrors the growing chat_input feel).
  useEffect(() => {
    const el = ref.current;
    if (!el) {
      return;
    }
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight, 160)}px`;
  }, [value]);

  function submit() {
    if (!disabled && value.trim()) {
      onSubmit();
    }
  }

  return (
    <form
      className="composer"
      onSubmit={(e) => {
        e.preventDefault();
        submit();
      }}
    >
      <textarea
        ref={ref}
        rows={1}
        placeholder={placeholder}
        value={value}
        disabled={disabled}
        onChange={(e) => onChange(e.currentTarget.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
            e.preventDefault();
            submit();
          }
        }}
      />
      <button
        type="submit"
        className="btn"
        disabled={disabled || !value.trim()}
        aria-label={placeholder} // no invented copy — the copy tables are authoritative
      >
        <span className="icon" aria-hidden>
          ➤
        </span>
      </button>
    </form>
  );
}
