import type { ReactNode } from "react";
import {openUrl} from "../agent";

/**
 * One chat bubble (user or assistant).
 *
 * The assistant answer is rendered as text (preserving the model's line
 * breaks) with wiki URLs made clickable. A click opens the URL in the
 * **system browser** through the Go `OpenURL` bound method — never inside
 * the webview (plan step 18, Rust track step 14 equivalent).
 */

// A URL plus any punctuation that follows it (", and" / "." etc.) — the
// punctuation is kept as plain text, the URL itself is the link target.
const URL_RE = /(https?:\/\/[^\s]+)[,.;:!?)\]}"]*/g;

function splitText(text: string): Array<{kind: "text" | "url"; value: string}> {
    const out: Array<{kind: "text" | "url"; value: string}> = [];
    let last = 0;
    for (const m of text.matchAll(URL_RE)) {
        const at = m.index ?? 0;
        if (at > last) {
            out.push({kind: "text", value: text.slice(last, at)});
        }
        out.push({kind: "url", value: m[1]});
        last = at + m[0].length;
    }
    if (last < text.length) {
        out.push({kind: "text", value: text.slice(last)});
    }
    return out;
}

function renderContent(text: string): ReactNode[] {
    return splitText(text).map((part, i) =>
        part.kind === "url" ? (
            <a
                key={i}
                className="bubble-link"
                href="#void"
                onClick={(e) => {
                    e.preventDefault(); // the link is a command, not a navigation
                    openUrl(part.value);
                }}
            >
                {part.value}
            </a>
        ) : (
            <span key={i}>{part.value}</span>
        ),
    );
}

export interface MessageBubbleProps {
    role: "user" | "assistant";
    content: string;
    /** True while tokens are still streaming in (cursor hint, keeps the layout honest). */
    streaming?: boolean;
}

export function MessageBubble({role, content, streaming}: MessageBubbleProps) {
    return (
        <div className={role === "user" ? "row-user" : undefined}>
            <div className="bubble">
                {renderContent(content)}
                {streaming && <span className="stream-caret">▍</span>}
            </div>
        </div>
    );
}
