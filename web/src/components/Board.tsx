import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { api } from "../api";
import { loadDraft, onDraft, saveDraft } from "../prefs";
import type { Session } from "../types";
import PromptCard from "./PromptCard";
import { age, clearField, ContextBar, shortPath, statusText } from "./SessionBits";

// 总览: every Claude session as a card. Answer its question and send it a
// line without opening its terminal.

const coarse = typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches;

type Props = {
  sessions: Session[];
  onOpen: (name: string) => void;
  onNew: () => void;
  onToast: (msg: string, err?: boolean) => void;
};

// waiting for you, error, finished but unread, working, idle
const rank = (s: Session) => (s.status === "waiting" ? 0 : s.status === "error" ? 1 : s.unread ? 2 : s.status === "working" ? 3 : 4);

export function boardOrder(sessions: Session[]) {
  return sessions.filter((s) => s.claude).sort((a, b) => rank(a) - rank(b) || (b.doneAt || 0) - (a.doneAt || 0) || b.created - a.created);
}

function ago(since: number) {
  return Date.now() / 1000 - since < 60 ? "刚刚" : `${age(since)}前`;
}

function when(s: Session) {
  if (s.status === "working" || (s.status === "waiting" && s.busyAt)) return s.busyAt ? `已运行 ${age(s.busyAt)}` : "";
  return s.doneAt ? `${ago(s.doneAt)}完成` : "";
}

export default function Board({ sessions, onOpen, onNew, onToast }: Props) {
  const [, tick] = useState(0);
  useEffect(() => {
    const t = window.setInterval(() => tick((n) => n + 1), 30000); // keep "3分前" fresh
    return () => clearInterval(t);
  }, []);
  const list = boardOrder(sessions);
  if (!list.length) {
    return (
      <div className="board board-empty">
        <p className="muted">还没有 Claude 会话</p>
        <button className="primary" onClick={onNew}>
          ＋ 新对话
        </button>
      </div>
    );
  }
  const waiting = list.filter((s) => s.status === "waiting").length;
  const unread = list.filter((s) => s.unread).length;
  return (
    <div className="board">
      <div className="board-head">
        <h3>总览</h3>
        <span className="muted small">
          {list.length} 个会话{waiting > 0 && ` · ${waiting} 个等你确认`}
          {unread > 0 && ` · ${unread} 个未读`}
        </span>
      </div>
      <div className="board-grid">
        {list.map((s) => (
          <Card key={s.name} s={s} onOpen={onOpen} onToast={onToast} />
        ))}
      </div>
    </div>
  );
}

function Card({ s, onOpen, onToast }: { s: Session; onOpen: (name: string) => void; onToast: Props["onToast"] }) {
  // Uncontrolled, like the terminal's input bar: a controlled value re-applied
  // by a hub push mid-composition wipes the pinyin of iOS keyboards.
  const box = useRef<HTMLTextAreaElement>(null);
  const [has, setHas] = useState(false);
  const composing = useRef(false);
  const compEnd = useRef(0);
  const queue = useRef<Promise<unknown>>(Promise.resolve());
  const path = `/api/sessions/${encodeURIComponent(s.name)}`;

  const fit = (el: HTMLTextAreaElement) => {
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight + 2, 120)}px`;
  };
  const show = (text: string) => {
    const el = box.current;
    if (!el) return;
    el.value = text;
    fit(el);
    setHas(text.trim() !== "");
  };
  // the same per-session draft as the terminal's input bar, both ways
  useEffect(() => {
    show(loadDraft(s.name));
    return onDraft((name, text, from) => {
      const el = box.current;
      if (name !== s.name || from === box || !el || document.activeElement === el || el.value === text) return;
      show(text);
    });
  }, [s.name]); // eslint-disable-line react-hooks/exhaustive-deps

  const send = () => {
    const el = box.current;
    const text = (el?.value ?? "").replace(/\s+$/, "");
    if (!el || !text) return;
    saveDraft(s.name, "", box);
    clearField(el);
    fit(el);
    setHas(false);
    // one after another: two quick sends never interleave
    queue.current = queue.current.then(() =>
      api(`${path}/send`, { text }).then(
        () => onToast(`已发给 ${s.name}`),
        (e) => {
          onToast(`发送失败：${(e as Error).message}`, true);
          if (box.current && !box.current.value) {
            show(text);
            saveDraft(s.name, text, box);
          }
        },
      ),
    );
  };
  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    // an IME is choosing characters: Enter belongs to it (Safari sends the
    // confirming Enter right after compositionend, hence the time check)
    if (e.nativeEvent.isComposing || e.keyCode === 229 || composing.current || performance.now() - compEnd.current < 80) return;
    // on touch screens Enter is a newline and the button sends, as in the input bar
    if (e.key === "Enter" && !e.shiftKey && !e.altKey && !e.metaKey && !coarse) {
      e.preventDefault();
      send();
    }
  };

  const title = s.summary?.title || s.name;
  const prompt = s.status === "waiting" ? s.prompt : undefined;
  const t = when(s);
  return (
    <div className={`board-card st-${s.status} ${s.unread ? "unread" : ""}`} data-session={s.name}>
      <div className="board-card-head" onClick={() => onOpen(s.name)} title="打开这个会话的终端">
        <span className={`dot ${s.status}`} />
        <span className="board-status">{s.activity || statusText[s.status]}</span>
        {s.unread && <span className="board-unread">未读</span>}
        <span className="spacer" />
        {t && <span className="muted small board-when">{t}</span>}
        {s.unread && (
          <button
            className="ghost board-read"
            title="不打开终端，直接标为已读"
            onClick={(e) => {
              e.stopPropagation();
              void api(`${path}/seen`, {}).catch((err) => onToast((err as Error).message, true));
            }}
          >
            标为已读
          </button>
        )}
      </div>
      <div className="board-title" onClick={() => onOpen(s.name)}>
        {title}
      </div>
      <div className="board-where muted small" title={s.path}>
        📁 {shortPath(s.path)}
        {s.summary?.title && <span> · {s.name}</span>}
      </div>
      {s.summary?.last && (
        <div className="board-last" title={s.summary.last}>
          {s.summary.last}
        </div>
      )}
      {s.context && <ContextBar c={s.context} />}
      <PromptCard
        className="board-prompt"
        prompt={prompt}
        onAnswer={(key) => void api(`${path}/answer`, { key }).catch((e) => onToast(`回答失败：${(e as Error).message}`, true))}
      />
      <form
        className="board-reply"
        onSubmit={(e) => {
          e.preventDefault();
          send();
        }}
      >
        <textarea
          rows={1}
          ref={box}
          enterKeyHint={coarse ? "enter" : "send"}
          placeholder={coarse ? "回一句" : "回一句 · 回车发送，Shift+回车换行"}
          onInput={(e) => {
            setHas(e.currentTarget.value.trim() !== "");
            saveDraft(s.name, e.currentTarget.value, box);
            fit(e.currentTarget);
          }}
          onKeyDown={onKey}
          onCompositionStart={() => (composing.current = true)}
          onCompositionEnd={() => {
            composing.current = false;
            compEnd.current = performance.now();
          }}
        />
        <button className="primary" disabled={!has} onPointerDown={(e) => e.preventDefault()}>
          发送
        </button>
      </form>
    </div>
  );
}
