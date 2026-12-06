import { useEffect, useState } from "react";
import type { Session } from "../types";

type Props = {
  /** The open choice; undefined when there is none. */
  prompt?: Session["prompt"];
  /** Sends the option's key, as pressing it in the terminal would. */
  onAnswer: (key: string) => void;
  className?: string;
};

/**
 * A numbered choice of Claude's (a permission request, a question) as
 * buttons. Hidden once answered until a new choice appears; keep it mounted
 * with `prompt` undefined so the very same question asked again later shows
 * again.
 */
export default function PromptCard({ prompt, onAnswer, className }: Props) {
  const [answered, setAnswered] = useState("");
  const promptKey = prompt ? JSON.stringify(prompt) : "";
  // once the prompt is gone, forget the answer
  useEffect(() => {
    if (!promptKey) setAnswered("");
  }, [promptKey]);
  if (!prompt || answered === promptKey) return null;
  return (
    <div className={`prompt-card ${className ?? ""}`}>
      <div className="prompt-q">{prompt.question}</div>
      {prompt.detail && prompt.detail.length > 0 && <pre className="prompt-detail">{prompt.detail.join("\n")}</pre>}
      <div className="prompt-opts">
        {prompt.options.map((o) => (
          <button
            key={o.key}
            className={o.key === "1" ? "primary" : ""}
            onPointerDown={(e) => e.preventDefault()}
            onClick={() => {
              onAnswer(o.key);
              setAnswered(promptKey);
            }}
          >
            <b>{o.key}</b> {o.label}
          </button>
        ))}
      </div>
    </div>
  );
}
