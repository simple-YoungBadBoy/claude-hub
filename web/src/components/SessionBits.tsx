// Small pieces shared by the session list and the overview page.
import type { Session } from "../types";

export const statusText: Record<string, string> = { working: "工作中", waiting: "等你确认", idle: "空闲", error: "出错", "": "" };

/** What a session is doing, in a few words; a free main conversation adds what its tasks do: "空闲 · 2 个任务在做". */
export function doingText(s: Session) {
  if (s.lead && s.status === "idle" && s.activity) return `${statusText.idle} · ${s.activity}`;
  return s.activity || statusText[s.status];
}

export function fmtK(n: number) {
  return n >= 1_000_000 ? `${(n / 1_000_000).toFixed(1)}M` : `${Math.round(n / 1000)}k`;
}

/** The hint for a context that is large in absolute terms (the server decides: tmux.LargeContext). */
export function largeContextText(c: NonNullable<Session["context"]>) {
  return `上下文 ${fmtK(c.tokens)}：每次请求都要重读，可以 /compact`;
}

export function ContextBar({ c }: { c: NonNullable<Session["context"]> }) {
  const level = c.pct >= 85 ? "high" : c.pct >= 70 ? "mid" : "low";
  const tip = `上下文 ${fmtK(c.tokens)} / ${fmtK(c.limit)}${c.large ? `\n${largeContextText(c)}` : c.pct >= 85 ? "，建议 /compact" : ""}`;
  return (
    <div className={`ctx ctx-${level} ${c.large ? "ctx-large" : ""}`} title={tip}>
      <div className="ctx-fill" style={{ width: `${Math.max(2, c.pct)}%` }} />
      <span>{Math.round(c.pct)}%</span>
    </div>
  );
}

export function shortPath(p: string) {
  const parts = p.split("/").filter(Boolean);
  return parts.length > 2 ? "…/" + parts.slice(-2).join("/") : p;
}

/** How long since a unix time, short: "3分", "2时", "5天". */
export function age(since: number) {
  const m = Math.max(0, Math.floor((Date.now() / 1000 - since) / 60));
  return m < 60 ? `${m}分` : m < 24 * 60 ? `${Math.floor(m / 60)}时` : `${Math.floor(m / 1440)}天`;
}

export function base(p: string) {
  return p.split("/").filter(Boolean).pop() || p || "/";
}

/**
 * Empties a text field through the editing pipeline, not `value = ""`: a
 * script write is invisible to iOS third-party keyboards (Sogou), which then
 * keep the sent text as context and delete the wrong characters next time.
 */
export function clearField(box: HTMLTextAreaElement) {
  box.focus();
  box.select();
  try {
    document.execCommand("delete");
  } catch {
    /* unsupported */
  }
  if (box.value) box.value = "";
}
