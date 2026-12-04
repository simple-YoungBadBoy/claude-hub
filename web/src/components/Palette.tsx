import { useEffect, useMemo, useRef, useState } from "react";

export type PaletteItem = {
  id: string;
  icon: string;
  label: string;
  sub?: string;
  hint?: string; // shortcut shown on the right
  group: string;
  run: () => void;
  keep?: boolean; // leave the palette open (e.g. font size steps)
};

/** Fuzzy score: every query character in order; earlier, tighter, word-start hits rank higher. */
export function fuzzy(q: string, text: string): number {
  if (!q) return 1;
  const t = text.toLowerCase();
  const direct = t.indexOf(q);
  if (direct >= 0) return 1000 - direct * 2 - (t.length - q.length) * 0.1;
  let score = 0;
  let at = -1;
  for (const ch of q) {
    const i = t.indexOf(ch, at + 1);
    if (i < 0) return 0;
    score += i === at + 1 ? 8 : /[\s/._-]/.test(t[i - 1] ?? " ") ? 6 : 1;
    at = i;
  }
  return score;
}

const coarse = typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches;

type Props = { items: PaletteItem[]; onClose: () => void; placeholder?: string };

export default function Palette({ items, onClose, placeholder }: Props) {
  const [q, setQ] = useState("");
  const [sel, setSel] = useState(0);
  const input = useRef<HTMLInputElement>(null);
  const list = useRef<HTMLDivElement>(null);
  const shown = useMemo(() => {
    const qq = q.trim().toLowerCase();
    if (!qq) return items;
    return items
      .map((it, i) => ({ it, i, s: Math.max(fuzzy(qq, it.label) * 2, fuzzy(qq, `${it.label} ${it.sub ?? ""} ${it.group}`)) }))
      .filter((x) => x.s > 0)
      .sort((a, b) => b.s - a.s || a.i - b.i)
      .map((x) => x.it);
  }, [q, items]);
  useEffect(() => setSel(0), [q]);
  useEffect(() => {
    list.current?.querySelector(".pal-item.on")?.scrollIntoView({ block: "nearest" });
  }, [sel, shown]);
  // Esc closes it wherever the focus is (and never reaches the terminal)
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape" || e.isComposing) return;
      e.preventDefault();
      e.stopPropagation();
      onClose();
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [onClose]);

  const run = (it: PaletteItem | undefined) => {
    if (!it) return;
    if (!it.keep) onClose();
    it.run();
  };

  let lastGroup = "";
  return (
    <div className="pal-bg" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div className="pal" role="dialog" aria-label="命令面板">
        <input
          ref={input}
          // not on phones: the keyboard would cover the list (tap to search)
          autoFocus={!coarse}
          className="pal-input"
          value={q}
          placeholder={placeholder ?? "搜会话、目录或操作…"}
          onChange={(e) => setQ(e.target.value)}
          onKeyDown={(e) => {
            if (e.nativeEvent.isComposing) return;
            const n = shown.length;
            if (e.key === "ArrowDown" || (e.key === "n" && e.ctrlKey)) {
              e.preventDefault();
              setSel((s) => (n ? (s + 1) % n : 0));
            } else if (e.key === "ArrowUp" || (e.key === "p" && e.ctrlKey)) {
              e.preventDefault();
              setSel((s) => (n ? (s - 1 + n) % n : 0));
            } else if (e.key === "Enter") {
              e.preventDefault();
              run(shown[sel]);
            }
          }}
        />
        <div className="pal-list" ref={list}>
          {shown.length === 0 && <div className="pal-empty">没有匹配的</div>}
          {shown.map((it, i) => {
            const head = !q.trim() && it.group !== lastGroup ? it.group : null; // a ranked list has no groups
            lastGroup = it.group;
            return (
              <div key={it.id}>
                {head && <div className="pal-group">{head}</div>}
                <button type="button" className={`pal-item ${i === sel ? "on" : ""}`} onMouseMove={() => i !== sel && setSel(i)} onClick={() => run(it)}>
                  <span className="pal-icon">{it.icon}</span>
                  <span className="pal-text">
                    <span className="pal-label">{it.label}</span>
                    {it.sub && <span className="pal-sub">{it.sub}</span>}
                  </span>
                  {it.hint && <kbd>{it.hint}</kbd>}
                </button>
              </div>
            );
          })}
        </div>
        <div className="pal-foot desktop-only">
          <span>↑↓ 选择</span>
          <span>⏎ 打开</span>
          <span>Esc 关闭</span>
        </div>
      </div>
    </div>
  );
}
