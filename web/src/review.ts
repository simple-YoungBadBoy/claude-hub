// Review notes on diff lines: where each diff line sits in its file, the
// notes kept per session on this device, and the message they become.

import { loadPref, savePref } from "./prefs";

export type Side = "new" | "old"; // added/context lines count in the new file, removed ones in the old

export type DiffLine = {
  text: string;
  kind: "add" | "del" | "ctx" | "hunk" | "meta" | "";
  path?: string; // content lines only
  line?: number;
  side?: Side;
};

export type ReviewNote = {
  id: string;
  path: string;
  line: number;
  side: Side;
  code: string; // the line it is about, without the +/- marker
  text: string;
  sha?: string; // full sha when written on a commit's diff
  short?: string;
};

export type Review = { notes: ReviewNote[]; summary: string };

export const MAX_NOTES = 30;
export const MAX_MESSAGE = 12000; // characters; pasted into Claude Code's input in one go
const MAX_QUOTE = 160;

// git quotes unusual paths C-style: "b/caf\303\251.txt"
function unquote(p: string): string {
  if (!p.startsWith('"') || !p.endsWith('"')) return p;
  const bytes: number[] = [];
  const s = p.slice(1, -1);
  const esc: Record<string, number> = { n: 10, t: 9, r: 13, '"': 34, "\\": 92, a: 7, b: 8, f: 12, v: 11 };
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (c === "\\" && i + 1 < s.length) {
      const o = s.slice(i + 1, i + 4);
      if (/^[0-7]{3}$/.test(o)) {
        bytes.push(parseInt(o, 8));
        i += 3;
        continue;
      }
      const e = esc[s[i + 1]];
      if (e !== undefined) {
        bytes.push(e);
        i++;
        continue;
      }
    }
    bytes.push(...new TextEncoder().encode(c));
  }
  return new TextDecoder().decode(new Uint8Array(bytes));
}

const side = (p: string, prefix: string) => {
  const u = unquote(p.trim());
  return u.startsWith(prefix) ? u.slice(prefix.length) : u;
};

/**
 * Splits a patch into lines and gives each content line (added, removed or
 * context, inside a hunk) its file and line number. Works for a single file's
 * diff and for `git show` output (message, stat and several files); fallback
 * is the path when the patch names none.
 */
export function parseDiff(text: string, fallback = ""): DiffLine[] {
  const out: DiffLine[] = [];
  let path = fallback;
  let oldPath = "";
  let oldN = 0;
  let newN = 0;
  let oldLeft = 0;
  let newLeft = 0;
  for (const l of text.split("\n")) {
    const inHunk = oldLeft > 0 || newLeft > 0;
    if (inHunk && (l[0] === "+" || l[0] === "-" || l[0] === " " || l === "")) {
      if (l[0] === "+") {
        out.push({ text: l, kind: "add", path, line: newN++, side: "new" });
        newLeft--;
      } else if (l[0] === "-") {
        out.push({ text: l, kind: "del", path: path || oldPath, line: oldN++, side: "old" });
        oldLeft--;
      } else {
        out.push({ text: l, kind: "ctx", path, line: newN++, side: "new" });
        oldN++;
        oldLeft--;
        newLeft--;
      }
      continue;
    }
    if (inHunk && l.startsWith("\\")) {
      out.push({ text: l, kind: "meta" }); // "\ No newline at end of file"
      continue;
    }
    const m = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@/.exec(l);
    if (m) {
      oldN = +m[1];
      oldLeft = m[2] === undefined ? 1 : +m[2];
      newN = +m[3];
      newLeft = m[4] === undefined ? 1 : +m[4];
      out.push({ text: l, kind: "hunk" });
      continue;
    }
    oldLeft = newLeft = 0;
    if (l.startsWith("diff --git ")) {
      // "diff --git a/x b/x"; the ---/+++ lines below are more exact
      const i = l.lastIndexOf(" b/");
      if (i > 0) path = oldPath = l.slice(i + 3);
      out.push({ text: l, kind: "meta" });
    } else if (l.startsWith("--- ")) {
      const p = l.slice(4);
      if (p.trim() !== "/dev/null") oldPath = side(p, "a/");
      out.push({ text: l, kind: "meta" });
    } else if (l.startsWith("+++ ")) {
      const p = l.slice(4);
      path = p.trim() === "/dev/null" ? oldPath : side(p, "b/");
      out.push({ text: l, kind: "meta" });
    } else if (l.startsWith("index ") || /^(new|deleted) file mode|^(old|new) mode|^similarity index|^rename (from|to)|^Binary files/.test(l)) {
      out.push({ text: l, kind: "meta" });
    } else {
      out.push({ text: l, kind: "" });
    }
  }
  return out;
}

export const noteKey = (n: { path: string; line: number; side: Side; sha?: string }) => `${n.sha ?? ""}|${n.path}|${n.side}|${n.line}`;

const KEY = "hub.review.";

export function loadReview(session: string): Review {
  const r = loadPref<Review | null>(KEY + session, null);
  return { notes: Array.isArray(r?.notes) ? r!.notes : [], summary: typeof r?.summary === "string" ? r.summary : "" };
}

export function saveReview(session: string, r: Review) {
  savePref(KEY + session, r.notes.length || r.summary.trim() ? r : null);
}

// control characters (an Esc could end the bracketed paste early) go
const clean = (s: string) => s.replace(/[\u0000-\u0008\u000b-\u001f\u007f]/g, "");

const clip = (s: string, n: number) => {
  const a = [...s];
  return a.length > n ? a.slice(0, n).join("") + "…" : s;
};

/** The plain-text message for Claude: summary first, then each note with the line it is about. */
export function buildMessage(r: Review): string {
  const parts = ["请按下面的批注修改（我在审阅改动时写的）："];
  const summary = clean(r.summary).trim();
  if (summary) parts.push(`整体：${summary}`);
  r.notes.forEach((n, i) => {
    const where = [n.side === "old" ? "已删除的行" : "", n.short ? `提交 ${n.short}` : ""].filter(Boolean).join("，");
    const head = `${i + 1}. ${n.path}:${n.line}${where ? `（${where}）` : ""}`;
    const code = clip(clean(n.code.replace(/\t/g, "  ")).trim(), MAX_QUOTE);
    const body = clean(n.text)
      .trim()
      .split("\n")
      .map((l) => `   ${l}`)
      .join("\n");
    parts.push([head, code ? `   > ${code}` : "   > （空行）", body].join("\n"));
  });
  return parts.join("\n\n");
}
