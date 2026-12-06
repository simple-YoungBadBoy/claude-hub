import { Fragment, useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { api } from "../api";
import { buildMessage, loadReview, MAX_MESSAGE, MAX_NOTES, noteKey, parseDiff, saveReview, type Review, type ReviewNote } from "../review";
import Markdown from "./Markdown";

// Read-only views beside the terminal: the conversation as chat, the git
// changes of the session's directory, and its files.

export type InspectTab = "chat" | "git" | "files";

type ChatTool = { name: string; input?: string; error?: boolean; output?: string; running?: boolean };
type ChatMsg = { role: "user" | "assistant"; text?: string; tools?: ChatTool[]; at?: string };
type Chat = { messages: ChatMsg[]; truncated?: boolean };
type Change = { path: string; from?: string; status: string };
type Git = { repo: boolean; root?: string; branch?: string; changes: Change[]; truncated?: boolean };
type Commit = { sha: string; short: string; subject: string; author: string; at: number; pushed: boolean };
type Log = { upstream?: string; ahead: number; behind: number; commits: Commit[] };
type Diff = { path: string; text: string; binary?: boolean; truncated?: boolean };
type Entry = { name: string; dir: boolean; size: number };
type FileView = { path: string; dir: boolean; text?: string; binary?: boolean; size: number; truncated?: boolean; entries?: Entry[]; media?: string; mod?: number };

type Props = {
  session: string;
  status: string;
  active: boolean; // its terminal is on screen
  tab: InspectTab;
  file?: { path: string; n: number }; // a path to open in the files tab
  onTab: (t: InspectTab) => void;
  onClose: () => void;
  onToast: Toast;
};

type Toast = (msg: string, err?: boolean) => void;

const enc = encodeURIComponent;

export default function Inspector({ session, status, active, tab, file, onTab, onClose, onToast }: Props) {
  // while its terminal is hidden, status changes don't trigger reloads; the
  // latest one is picked up when it shows again
  const seen = useRef(status);
  if (active) seen.current = status;
  const st = seen.current;
  return (
    <div className="inspector">
      <div className="insp-tabs">
        {(
          [
            ["chat", "💬 对话"],
            ["git", "± 改动"],
            ["files", "📁 文件"],
          ] as const
        ).map(([t, label]) => (
          <button key={t} className={`ghost ${tab === t ? "on" : ""}`} onClick={() => onTab(t)}>
            {label}
          </button>
        ))}
        <span className="spacer" />
        <button className="icon insp-close" title="关闭" onClick={onClose}>
          ✕
        </button>
      </div>
      <div className="insp-body">
        {tab === "chat" && <ChatView session={session} status={st} active={active} />}
        {tab === "git" && <GitView session={session} status={st} onToast={onToast} />}
        {tab === "files" && <FilesView session={session} file={file} />}
      </div>
    </div>
  );
}

function useLoad<T>(url: string | null, deps: unknown[]) {
  const [data, setData] = useState<T | null>(null);
  const [err, setErr] = useState("");
  const [loading, setLoading] = useState(false);
  const seq = useRef(0);
  const load = useCallback(() => {
    if (!url) return;
    const n = ++seq.current;
    setLoading(true);
    api<T>(url)
      .then((d) => {
        if (n !== seq.current) return;
        setData(d);
        setErr("");
      })
      .catch((e) => n === seq.current && setErr((e as Error).message))
      .finally(() => n === seq.current && setLoading(false));
  }, [url]);
  useEffect(load, [load, ...deps]); // eslint-disable-line react-hooks/exhaustive-deps
  return { data, err, loading, reload: load, setData };
}

function ChatView({ session, status, active }: { session: string; status: string; active: boolean }) {
  const [data, setData] = useState<Chat | null>(null);
  const [err, setErr] = useState("");
  const key = useRef("");
  const seq = useRef(0);
  const busy = useRef(false); // a request is in flight
  const box = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  // only download the conversation again when the transcript changed
  const reload = useCallback(() => {
    const n = ++seq.current;
    const since = key.current ? `?since=${enc(key.current)}` : "";
    busy.current = true;
    api<Chat & { unchanged?: boolean; key?: string }>(`/api/sessions/${enc(session)}/chat${since}`)
      .then((d) => {
        if (n !== seq.current) return;
        setErr("");
        if (d.unchanged) return;
        key.current = d.key ?? "";
        setData(d);
      })
      .catch((e) => n === seq.current && setErr((e as Error).message))
      .finally(() => n === seq.current && (busy.current = false));
  }, [session]);
  useEffect(() => {
    key.current = "";
    setData(null);
  }, [session]);
  useEffect(reload, [reload, status]);
  // refresh while Claude works; follow the bottom unless the reader scrolled up
  useEffect(() => {
    // a slow server must not pile up requests (each newer one would discard
    // the older answers, freezing the view); nobody watches a hidden one
    if (status !== "working" || !active) return;
    const t = setInterval(() => !busy.current && !document.hidden && reload(), 4000);
    return () => clearInterval(t);
  }, [status, active, reload]);
  useEffect(() => {
    const el = box.current;
    if (el && stick.current) el.scrollTop = el.scrollHeight;
  }, [data]);
  // a failed background refresh keeps what is already shown
  if (!data) return err ? <div className="insp-empty error">{err}</div> : <div className="insp-empty">读取中…</div>;
  if (!data.messages.length) return <div className="insp-empty">还没有对话记录</div>;
  return (
    <div
      className="chat"
      ref={box}
      onScroll={(e) => {
        const el = e.currentTarget;
        stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
      }}
    >
      {err && <div className="chat-more error">刷新失败：{err}</div>}
      {data.truncated && <div className="chat-more muted">更早的消息没有显示</div>}
      {data.messages.map((m, i) => (
        <div key={i} className={`chat-msg ${m.role}`}>
          {m.text && (m.role === "user" ? <div className="chat-user">{m.text}</div> : <Markdown text={m.text} />)}
          {m.tools && m.tools.length > 0 && <ToolCalls tools={m.tools} live={status === "working"} />}
        </div>
      ))}
    </div>
  );
}

// a message's tool calls, folded; each opens to the start of its result
function ToolCalls({ tools, live }: { tools: ChatTool[]; live: boolean }) {
  const running = live ? tools.filter((t) => t.running).length : 0;
  const [open, setOpen] = useState<number | null>(null);
  return (
    <details className="chat-tools" open={running > 0 || undefined}>
      <summary>
        🔧 {tools.length} 个工具调用
        {running > 0 && <span className="chat-run"> · {running} 个进行中</span>}
        {tools.some((t) => t.error) && <span className="chat-err"> · 有出错</span>}
        <span className="muted"> · {[...new Set(tools.map((t) => t.name))].slice(0, 5).join("、")}</span>
      </summary>
      {tools.map((t, j) => (
        <div key={j} className={`chat-tool ${t.error ? "err" : ""} ${live && t.running ? "run" : ""}`}>
          <button className="chat-tool-head" disabled={!t.output} onClick={() => setOpen(open === j ? null : j)} title={t.output ? "看结果" : undefined}>
            {live && t.running ? <span className="spin">⏳</span> : t.output ? <span className="muted">{open === j ? "▾" : "▸"}</span> : null}
            <b>{t.name}</b> <span className="muted">{t.input}</span>
          </button>
          {open === j && t.output && <pre className="chat-out">{t.output}</pre>}
        </div>
      ))}
    </details>
  );
}

const statusLabel = (s: string) => {
  if (s === "??") return ["新", "add"];
  const c = s.trim()[0];
  if (c === "A") return ["新", "add"];
  if (c === "D") return ["删", "del"];
  if (c === "R") return ["移", "mod"];
  if (c === "U") return ["冲突", "del"];
  return ["改", "mod"];
};

// notes on diff lines, kept per session on this device (see review.ts)
type Notes = {
  review: Review;
  save: (n: Omit<ReviewNote, "id">) => string; // "" or why it can't be saved
  remove: (id: string) => void;
};

function useNotes(session: string) {
  const [review, setState] = useState(() => loadReview(session));
  const cur = useRef(session);
  useEffect(() => {
    if (cur.current === session) return;
    cur.current = session;
    setState(loadReview(session));
  }, [session]);
  const set = useCallback(
    (f: (r: Review) => Review) =>
      setState((prev) => {
        const r = f(prev);
        saveReview(session, r);
        return r;
      }),
    [session],
  );
  const notes: Notes = {
    review,
    save: (n) => {
      const k = noteKey(n);
      const old = review.notes.find((x) => noteKey(x) === k);
      if (!old && review.notes.length >= MAX_NOTES) return `最多 ${MAX_NOTES} 条批注，先把这些发给 Claude 再写`;
      set((r) => ({
        ...r,
        notes: old ? r.notes.map((x) => (noteKey(x) === k ? { ...x, text: n.text } : x)) : [...r.notes, { ...n, id: `${Date.now().toString(36)}${Math.random().toString(36).slice(2, 6)}` }],
      }));
      return "";
    },
    remove: (id) => set((r) => ({ ...r, notes: r.notes.filter((x) => x.id !== id) })),
  };
  return { notes, set };
}

function GitView({ session, status, onToast }: { session: string; status: string; onToast: Toast }) {
  const { data, err, loading, reload } = useLoad<Git>(`/api/sessions/${enc(session)}/git`, [status]);
  const [open, setOpen] = useState<string | null>(null);
  const [openSha, setOpenSha] = useState<string | null>(null);
  const [focus, setFocus] = useState<string | null>(null); // a note to scroll to once its diff shows
  const { notes, set } = useNotes(session);
  if (err) return <div className="insp-empty error">{err}</div>;
  if (!data) return <div className="insp-empty">读取中…</div>;
  if (!data.repo) return <div className="insp-empty">这个会话的目录不是 git 仓库</div>;
  const goto = (n: ReviewNote) => {
    if (n.sha) setOpenSha(n.sha);
    else setOpen(n.path);
    setFocus(noteKey(n));
  };
  const diffProps = { notes, focus, onFocused: () => setFocus(null) };
  return (
    <div className="git">
      <div className="git-head">
        <span>
          ⎇ <b>{data.branch}</b> · {data.changes.length} 个文件有改动{data.truncated ? "（只显示前 500 个）" : ""}
        </span>
        <span className="spacer" />
        <button className="ghost" onClick={reload} disabled={loading}>
          {loading ? "…" : "刷新"}
        </button>
      </div>
      <Tray session={session} status={status} review={notes.review} set={set} onOpen={goto} onToast={onToast} />
      {!data.changes.length && <div className="insp-empty">工作区是干净的，没有未提交的改动</div>}
      {data.changes.map((c) => {
        const [label, cls] = statusLabel(c.status);
        return (
          <div key={c.path} className="git-file">
            <button className={`git-row ${open === c.path ? "on" : ""}`} onClick={() => setOpen(open === c.path ? null : c.path)}>
              <span className={`git-st ${cls}`}>{label}</span>
              <span className="git-path">
                {c.from && <span className="muted">{c.from} → </span>}
                {c.path}
              </span>
              {notes.review.notes.some((n) => !n.sha && n.path === c.path) && <span className="note-mark" title="有批注">✎</span>}
            </button>
            {open === c.path && <DiffView url={`/api/sessions/${enc(session)}/diff?path=${enc(c.path)}`} path={c.path} {...diffProps} />}
          </div>
        );
      })}
      <CommitList session={session} status={status} open={openSha} setOpen={setOpenSha} diffProps={diffProps} />
    </div>
  );
}

// the notes waiting to be sent, an optional overall remark, and sending them as one message
function Tray({ session, status, review, set, onOpen, onToast }: { session: string; status: string; review: Review; set: (f: (r: Review) => Review) => void; onOpen: (n: ReviewNote) => void; onToast: Toast }) {
  const [arm, setArm] = useState(false); // clearing asks for a second tap (window.confirm doesn't work in the Mac app)
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    if (!arm) return;
    const t = setTimeout(() => setArm(false), 4000);
    return () => clearTimeout(t);
  }, [arm]);
  const n = review.notes.length;
  if (!n) return null;
  const msg = buildMessage(review);
  const why =
    status === "waiting"
      ? "Claude 正在等你回答一个问题，现在发会被当成回答。先在终端里回答，再发批注。"
      : msg.length > MAX_MESSAGE
        ? `批注一共 ${msg.length} 字，一次最多发 ${MAX_MESSAGE} 字。删短一些或删掉几条再发。`
        : "";
  const send = () => {
    if (busy || why) return;
    setBusy(true);
    api(`/api/sessions/${enc(session)}/send`, { text: msg })
      .then(
        () => {
          set(() => ({ notes: [], summary: "" }));
          onToast(`已把 ${n} 条批注发给 Claude`);
        },
        (e) => onToast(`发送失败，批注还在：${(e as Error).message}`, true),
      )
      .finally(() => setBusy(false));
  };
  return (
    <div className="tray">
      <div className="tray-head">
        <b>✎ {n} 条批注</b>
        <span className="muted">{n >= MAX_NOTES ? `（已到上限 ${MAX_NOTES} 条）` : "· 点代码行可以继续加"}</span>
      </div>
      <div className="tray-list">
        {review.notes.map((x) => (
          <button key={x.id} className="tray-note" onClick={() => onOpen(x)} title="打开这一处">
            <code>
              {x.path}:{x.line}
              {x.side === "old" ? "（删）" : ""}
              {x.short ? ` @${x.short}` : ""}
            </code>
            <span>{x.text}</span>
          </button>
        ))}
      </div>
      <textarea
        key={session}
        className="tray-summary"
        rows={2}
        placeholder="总的意见（可选）"
        defaultValue={review.summary}
        onInput={(e) => {
          const v = e.currentTarget.value;
          set((r) => ({ ...r, summary: v }));
        }}
      />
      {why && <div className="tray-why">{why}</div>}
      <div className="tray-actions">
        <button className="primary" disabled={!!why || busy} onClick={send}>
          {busy ? "发送中…" : "发给 Claude"}
        </button>
        <span className="spacer" />
        <button
          className={`ghost ${arm ? "armed" : ""}`}
          onClick={() => {
            if (!arm) return setArm(true);
            setArm(false);
            set(() => ({ notes: [], summary: "" }));
          }}
        >
          {arm ? `再点一次清空 ${n} 条` : "清空"}
        </button>
      </div>
    </div>
  );
}

const ago = (at: number) => {
  const s = Date.now() / 1000 - at;
  if (s < 3600) return `${Math.max(1, Math.floor(s / 60))} 分钟前`;
  if (s < 86400) return `${Math.floor(s / 3600)} 小时前`;
  if (s < 86400 * 30) return `${Math.floor(s / 86400)} 天前`;
  return new Date(at * 1000).toLocaleDateString();
};

type DiffNotes = { notes: Notes; focus: string | null; onFocused: () => void };

// the branch's recent commits: what Claude already committed, and whether it is pushed
function CommitList({ session, status, open, setOpen, diffProps }: { session: string; status: string; open: string | null; setOpen: (s: string | null) => void; diffProps: DiffNotes }) {
  const { data } = useLoad<Log>(`/api/sessions/${enc(session)}/commits`, [status]);
  if (!data?.commits.length) return null;
  return (
    <div className="commits">
      <div className="git-head commits-head">
        <span>
          提交
          {data.upstream ? (
            <span className="muted">
              {" "}
              · 相对 {data.upstream}
              {data.ahead > 0 && <b className="unpushed"> {data.ahead} 个没推送</b>}
              {data.behind > 0 && <span> · 落后 {data.behind} 个</span>}
              {!data.ahead && !data.behind && " 已同步"}
            </span>
          ) : (
            <span className="muted"> · 没有上游分支</span>
          )}
        </span>
      </div>
      {data.commits.map((c) => (
        <div key={c.sha} className="git-file">
          <button className={`git-row commit-row ${open === c.sha ? "on" : ""}`} onClick={() => setOpen(open === c.sha ? null : c.sha)} title={`${c.author} · ${new Date(c.at * 1000).toLocaleString()}`}>
            <code className="muted">{c.short}</code>
            <span className="git-path">{c.subject}</span>
            {diffProps.notes.review.notes.some((n) => n.sha === c.sha) && <span className="note-mark" title="有批注">✎</span>}
            {data.upstream && !c.pushed && <span className="git-st add">未推送</span>}
            <span className="muted commit-at">{ago(c.at)}</span>
          </button>
          {open === c.sha && <DiffView url={`/api/sessions/${enc(session)}/commit?sha=${enc(c.sha)}`} sha={c.sha} short={c.short} {...diffProps} />}
        </div>
      ))}
    </div>
  );
}

// a diff whose content lines take notes: tap a line to write one under it
function DiffView({ url, path, sha, short, notes, focus, onFocused }: { url: string; path?: string; sha?: string; short?: string } & DiffNotes) {
  const { data, err } = useLoad<Diff>(url, []);
  const lines = useMemo(() => (data && !data.binary ? parseDiff(data.text, path) : []), [data, path]);
  const [edit, setEdit] = useState<string | null>(null); // key of the line being annotated
  const pre = useRef<HTMLPreElement>(null);
  const byKey = useMemo(() => new Map(notes.review.notes.filter((n) => (n.sha ?? "") === (sha ?? "")).map((n) => [noteKey(n), n])), [notes.review, sha]);
  // note boxes span the visible width of the (horizontally scrolling) diff
  const shown = lines.length > 0;
  useEffect(() => {
    const el = pre.current;
    if (!el || typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(() => el.style.setProperty("--diff-w", `${el.clientWidth}px`));
    ro.observe(el);
    return () => ro.disconnect();
  }, [shown]);
  useEffect(() => {
    if (!focus || !shown) return;
    const el = pre.current?.querySelector(`[data-key="${CSS.escape(focus)}"]`);
    if (el) {
      el.scrollIntoView({ block: "center" });
      el.classList.add("flash");
      setTimeout(() => el.classList.remove("flash"), 1200);
      onFocused();
    }
  }, [focus, shown]); // eslint-disable-line react-hooks/exhaustive-deps
  if (err) return <div className="insp-empty error">{err}</div>;
  if (!data) return <div className="insp-empty">读取中…</div>;
  if (data.binary) return <div className="insp-empty">二进制文件，不显示内容</div>;
  if (!data.text.trim()) return <div className="insp-empty">没有内容上的差别（可能只是权限变了）</div>;
  return (
    <pre className="diff" ref={pre}>
      {lines.map((d, i) => {
        if (d.line === undefined || !d.path) {
          return (
            <div key={i} className={d.kind}>
              <span className="ln" />
              {d.text || " "}
            </div>
          );
        }
        const at = { path: d.path, line: d.line, side: d.side!, sha };
        const key = noteKey(at);
        const note = byKey.get(key);
        const where = `${d.path}:${d.line}${d.side === "old" ? "（已删除的行）" : ""}`;
        return (
          <Fragment key={i}>
            <div
              className={`${d.kind === "ctx" ? "" : d.kind} tap ${note ? "noted" : ""}`}
              data-key={key}
              title="点一下写批注"
              onClick={() => {
                if (window.getSelection()?.toString()) return; // selecting text, not tapping
                setEdit(edit === key ? null : key);
              }}
            >
              <span className="ln">{d.line}</span>
              {d.text || " "}
            </div>
            {edit === key ? (
              <NoteEditor
                where={where}
                initial={note?.text ?? ""}
                onCancel={() => setEdit(null)}
                onDelete={note ? () => (notes.remove(note.id), setEdit(null)) : undefined}
                onSave={(text) => {
                  const why = notes.save({ ...at, code: d.text.slice(1), text, short });
                  if (!why) setEdit(null);
                  return why;
                }}
              />
            ) : (
              note && (
                <div className="note">
                  <div className="note-head">
                    <code>{where}</code>
                    <span className="spacer" />
                    <button className="ghost" onClick={() => setEdit(key)}>
                      编辑
                    </button>
                    <button className="ghost" onClick={() => notes.remove(note.id)}>
                      删除
                    </button>
                  </div>
                  <div className="note-text">{note.text}</div>
                </div>
              )
            )}
          </Fragment>
        );
      })}
      {data.truncated && <div className="meta">…太长，只显示了开头</div>}
    </pre>
  );
}

const coarse = typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches;

// writing one note: Enter saves on desktop (never while an IME is composing),
// Shift+Enter is a newline; on touch screens the buttons save and cancel
function NoteEditor({ where, initial, onSave, onCancel, onDelete }: { where: string; initial: string; onSave: (text: string) => string; onCancel: () => void; onDelete?: () => void }) {
  const box = useRef<HTMLTextAreaElement>(null);
  const composing = useRef(false);
  const compEnd = useRef(0);
  const [why, setWhy] = useState("");
  useEffect(() => {
    const el = box.current;
    if (!el) return;
    el.focus({ preventScroll: true });
    el.setSelectionRange(el.value.length, el.value.length);
    el.scrollIntoView({ block: "nearest" });
  }, []);
  const save = () => {
    const text = (box.current?.value ?? "").trim();
    if (!text) return onDelete ? onDelete() : onCancel();
    setWhy(onSave(text));
  };
  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    // an IME is choosing characters: Enter belongs to it (Safari sends the
    // confirming Enter right after compositionend, hence the time check)
    if (e.nativeEvent.isComposing || e.keyCode === 229 || composing.current || performance.now() - compEnd.current < 80) return;
    if (e.key === "Escape") {
      e.preventDefault();
      onCancel();
    } else if (e.key === "Enter" && !e.shiftKey && !e.altKey && !e.metaKey && !coarse) {
      e.preventDefault();
      save();
    }
  };
  return (
    <div className="note editing">
      <div className="note-head">
        <code>{where}</code>
      </div>
      <textarea
        ref={box}
        rows={2}
        defaultValue={initial}
        enterKeyHint={coarse ? "enter" : "done"}
        placeholder={coarse ? "写批注" : "写批注 · 回车保存，Shift+回车换行，Esc 取消"}
        onKeyDown={onKey}
        onCompositionStart={() => (composing.current = true)}
        onCompositionEnd={() => {
          composing.current = false;
          compEnd.current = performance.now();
        }}
      />
      {why && <div className="tray-why">{why}</div>}
      <div className="note-actions">
        <button className="primary" onPointerDown={(e) => e.preventDefault()} onClick={save}>
          保存
        </button>
        <button className="ghost" onClick={onCancel}>
          取消
        </button>
        {onDelete && (
          <button className="ghost" onClick={onDelete}>
            删除
          </button>
        )}
      </div>
    </div>
  );
}

const size = (n: number) => (n < 1024 ? `${n} B` : n < 1 << 20 ? `${(n / 1024).toFixed(1)} KB` : `${(n / (1 << 20)).toFixed(1)} MB`);

function FilesView({ session, file }: { session: string; file?: { path: string; n: number } }) {
  const [path, setPath] = useState(file?.path ?? "");
  useEffect(() => {
    if (file) setPath(file.path);
  }, [file]);
  const { data, err, loading } = useLoad<FileView>(`/api/sessions/${enc(session)}/file?path=${enc(path)}`, []);
  const [raw, setRaw] = useState(false);
  const shown = data?.path ?? path;
  const crumbs = shown ? shown.split("/") : [];
  const up = (n: number) => setPath(crumbs.slice(0, n).join("/"));
  const isMd = !!data && !data.dir && !data.media && /\.(md|markdown|mdx)$/i.test(data.path);
  // the file's bytes; the server decides by content what may show inline
  const rawUrl = data && !data.dir ? `/api/sessions/${enc(session)}/raw?path=${enc(data.path)}&v=${data.mod ?? 0}` : "";
  return (
    <div className="files">
      <div className="crumbs">
        <button className="ghost" onClick={() => up(0)}>
          📁 工作目录
        </button>
        {crumbs.map((c, i) => (
          <span key={i}>
            <span className="muted"> / </span>
            <button className="ghost" onClick={() => up(i + 1)}>
              {c}
            </button>
          </span>
        ))}
        <span className="spacer" />
        {loading && <span className="muted">…</span>}
        {isMd && (
          <button className="ghost" onClick={() => setRaw(!raw)}>
            {raw ? "预览" : "源码"}
          </button>
        )}
        {rawUrl && (
          <a className="btn ghost" href={`${rawUrl}&download=1`} download={crumbs[crumbs.length - 1] || "file"}>
            下载
          </a>
        )}
      </div>
      {err && <div className="insp-empty error">{err}</div>}
      {data?.dir && (
        <div className="dir">
          {!data.entries?.length && <div className="insp-empty">空目录</div>}
          {data.entries?.map((e) => (
            <button key={e.name} className="dir-row" onClick={() => setPath(data.path ? `${data.path}/${e.name}` : e.name)}>
              <span>{e.dir ? "📁" : "📄"}</span>
              <span className="dir-name">{e.name}</span>
              {!e.dir && <span className="muted">{size(e.size)}</span>}
            </button>
          ))}
          {data.truncated && <div className="insp-empty">只显示前 500 项</div>}
        </div>
      )}
      {data && !data.dir && (
        <div className="file">
          {data.media?.startsWith("image/") ? (
            <ImagePreview key={rawUrl} src={rawUrl} name={shown} bytes={data.size} />
          ) : data.media === "application/pdf" ? (
            <div className="file-pdf">
              <div className="file-meta muted">
                PDF · {size(data.size)} ·{" "}
                <a href={rawUrl} target="_blank" rel="noopener">
                  在新窗口打开
                </a>
              </div>
              <iframe src={rawUrl} title={shown} />
            </div>
          ) : data.binary ? (
            <div className="insp-empty">
              二进制文件（{size(data.size)}），不能预览
              <div>
                <a className="btn" href={`${rawUrl}&download=1`} download={crumbs[crumbs.length - 1] || "file"}>
                  下载
                </a>
              </div>
            </div>
          ) : isMd && !raw ? (
            <div className="file-md">
              <Markdown text={data.text ?? ""} />
            </div>
          ) : (
            <pre className="file-text">
              {(data.text ?? "").replace(/\n$/, "").split("\n").map((l, i) => (
                <div key={i}>
                  <span className="ln">{i + 1}</span>
                  {l || " "}
                </div>
              ))}
            </pre>
          )}
          {data.truncated && !data.media && <div className="insp-empty">文件太大，只显示了前 512 KB</div>}
        </div>
      )}
    </div>
  );
}

// a picture from the session's folder, fitted to the panel
function ImagePreview({ src, name, bytes }: { src: string; name: string; bytes: number }) {
  const [dim, setDim] = useState("");
  const [failed, setFailed] = useState(false);
  return (
    <div className="file-img">
      <div className="file-meta muted">
        {dim && `${dim} · `}
        {size(bytes)}
        {failed && " · 读不出这张图片"}
      </div>
      <img
        src={src}
        alt={name}
        onLoad={(e) => setDim(`${e.currentTarget.naturalWidth} × ${e.currentTarget.naturalHeight}`)}
        onError={() => setFailed(true)}
      />
    </div>
  );
}
