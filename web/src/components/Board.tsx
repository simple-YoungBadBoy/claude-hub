import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { api } from "../api";
import { loadDraft, loadPref, onDraft, saveDraft, savePref } from "../prefs";
import { childrenLine, childTasks, gitLine, liveTasks, notCleanWhy, projectOf, requestInspect, sessionProject, taskStateText } from "../tasks";
import { openPreview } from "../preview";
import type { Preview, Session, Task } from "../types";
import PromptCard from "./PromptCard";
import { age, base, clearField, ContextBar, doingText, largeContextText, shortPath } from "./SessionBits";
import TaskComposer from "./TaskComposer";

// 总览: every Claude session as a card. Answer its question and send it a
// line without opening its terminal.

const coarse = typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches;

type Props = {
  sessions: Session[];
  tasks: Task[];
  previews: Preview[];
  dirs: string[];
  composeDir: string; // the project the composer starts on
  composeFocus: number; // changes when ⌘K asks for the composer
  onOpen: (name: string) => void;
  onNew: () => void;
  onToast: (msg: string, err?: boolean) => void;
};

// waiting for you, error, finished but unread, a task to review, working, idle
const rank = (s: Session, t?: Task) =>
  s.status === "waiting" ? 0 : s.status === "error" ? 1 : s.unread ? 2 : t?.state === "review" ? 3 : s.status === "working" ? 4 : 5;

export function boardOrder(sessions: Session[], tasks?: Task[]) {
  const by = liveTasks(tasks);
  return sessions
    .filter((s) => s.claude)
    .sort((a, b) => rank(a, by.get(a.name)) - rank(b, by.get(b.name)) || (b.doneAt || 0) - (a.doneAt || 0) || b.created - a.created);
}

const FILTER_KEY = "hub.boardProject";

function ago(since: number) {
  return Date.now() / 1000 - since < 60 ? "刚刚" : `${age(since)}前`;
}

function when(s: Session) {
  if (s.status === "working" || (s.status === "waiting" && s.busyAt)) return s.busyAt ? `已运行 ${age(s.busyAt)}` : "";
  return s.doneAt ? `${ago(s.doneAt)}完成` : "";
}

export default function Board({ sessions, tasks, previews, dirs, composeDir, composeFocus, onOpen, onNew, onToast }: Props) {
  const [, tick] = useState(0);
  useEffect(() => {
    const t = window.setInterval(() => tick((n) => n + 1), 30000); // keep "3分前" fresh
    return () => clearInterval(t);
  }, []);
  const [filter, setFilter] = useState<string>(() => loadPref(FILTER_KEY, ""));
  useEffect(() => savePref(FILTER_KEY, filter || null), [filter]);
  const byName = liveTasks(tasks);
  const all = boardOrder(sessions, tasks);
  // the projects with sessions, for the filter
  const counts = new Map<string, number>();
  for (const s of all) {
    const p = sessionProject(s, byName);
    counts.set(p, (counts.get(p) ?? 0) + 1);
  }
  const projects = [...counts.keys()].sort((a, b) => base(a).localeCompare(base(b)));
  const on = filter && counts.has(filter) ? filter : "";
  const list = on ? all.filter((s) => sessionProject(s, byName) === on) : all;
  const ended = tasks.filter((t) => t.state === "ended" && (!on || t.dir === on));
  // the composer's projects: known directories, live ones first
  const known: string[] = [];
  for (const d of [...projects, ...dirs.map(projectOf), ...tasks.map((t) => t.dir)]) if (d && !known.includes(d)) known.push(d);

  const waiting = list.filter((s) => s.status === "waiting").length;
  const unread = list.filter((s) => s.unread).length;
  const review = list.filter((s) => byName.get(s.name)?.state === "review").length;
  return (
    <div className="board">
      <TaskComposer projects={known} dir={composeFocus ? composeDir : on || composeDir || known[0] || ""} focus={composeFocus} onToast={onToast} onDispatched={() => on && setFilter(on)} />
      <div className="board-head">
        <h3>总览</h3>
        <span className="muted small">
          {list.length} 个会话{waiting > 0 && ` · ${waiting} 个等你确认`}
          {unread > 0 && ` · ${unread} 个未读`}
          {review > 0 && ` · ${review} 个待验收`}
        </span>
      </div>
      {projects.length > 1 && (
        <div className="board-filter">
          <button className={`chip ${on ? "" : "on"}`} onClick={() => setFilter("")}>
            全部 {all.length}
          </button>
          {projects.map((p) => (
            <button key={p} className={`chip ${on === p ? "on" : ""}`} title={p} onClick={() => setFilter(on === p ? "" : p)}>
              {base(p)} {counts.get(p)}
            </button>
          ))}
        </div>
      )}
      {list.length === 0 ? (
        <div className="board-empty">
          <p className="muted">还没有 Claude 会话</p>
          <button className="primary" onClick={onNew}>
            ＋ 新对话
          </button>
        </div>
      ) : (
        <div className="board-grid">
          {list.map((s) => (
            <Card key={s.name} s={s} task={byName.get(s.name)} kids={childrenLine(childTasks(tasks, s.name))} live={sessions} previews={previews.filter((p) => p.session === s.name)} onOpen={onOpen} onToast={onToast} />
          ))}
        </div>
      )}
      {ended.length > 0 && <History tasks={ended} onToast={onToast} />}
    </div>
  );
}

type CardProps = { s: Session; task?: Task; kids: string; live: Session[]; previews: Preview[]; onOpen: (name: string) => void; onToast: Props["onToast"] };

function Card({ s, task, kids, live, previews, onOpen, onToast }: CardProps) {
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

  const title = task?.title || s.summary?.title || s.name;
  const prompt = s.status === "waiting" ? s.prompt : undefined;
  const t = when(s);
  const state = task?.state === "review" || task?.state === "starting" ? taskStateText[task.state] : "";
  return (
    <div className={`board-card st-${s.status} ${s.unread ? "unread" : ""} ${task ? `is-task ts-${task.state}` : ""}`} data-session={s.name} data-task={task?.id}>
      <div className="board-card-head" onClick={() => onOpen(s.name)} title="打开这个会话的终端">
        <span className={`dot ${s.status}`} />
        {task && <span className="task-mark">任务</span>}
        {s.lead && <span className="lead-mark">主对话</span>}
        <span className="board-status">{state || doingText(s)}</span>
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
      <div className="board-title" onClick={() => onOpen(s.name)} title={task ? task.text : undefined}>
        {title}
      </div>
      {kids && (
        <div className="task-children small" title="用 claude-hub task 从这个会话派出的任务">
          {kids}
        </div>
      )}
      {task ? (
        <TaskInfo task={task} s={s} parentOpen={task.parent && live.some((x) => x.name === task.parent) ? () => onOpen(task.parent!) : undefined} />
      ) : (
        <div className="board-where muted small" title={s.path}>
          📁 {shortPath(s.path)}
          {s.summary?.title && <span> · {s.name}</span>}
        </div>
      )}
      {previews.length > 0 && (
        <div className="board-previews">
          {previews.map((p) => (
            <button key={p.port} className="ghost board-preview" title={`在新窗口打开预览（${p.origin}）`} onClick={() => openPreview(p, onToast)}>
              🌐 :{p.target}
            </button>
          ))}
        </div>
      )}
      {s.summary?.last && (
        <div className="board-last" title={s.summary.last}>
          {s.summary.last}
        </div>
      )}
      {s.context && <ContextBar c={s.context} />}
      {s.context?.large && (
        <div className="ctx-hint small">
          <span>{largeContextText(s.context)}</span>
          {s.status === "idle" && (
            <button
              className="ghost ctx-compact"
              title="把 /compact 发给这个会话：压缩上下文，之后每次请求更省"
              onClick={() =>
                void api(`${path}/send`, { text: "/compact" }).then(
                  () => onToast(`已发 /compact 给 ${s.name}`),
                  (e) => onToast(`发送失败：${(e as Error).message}`, true),
                )
              }
            >
              /compact
            </button>
          )}
        </div>
      )}
      {task?.state === "review" && <ReviewActions task={task} s={s} onOpen={onOpen} onToast={onToast} />}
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

const enc = encodeURIComponent;

// what a task card says about its task under the title
function TaskInfo({ task, s, parentOpen }: { task: Task; s: Session; parentOpen?: () => void }) {
  const [full, setFull] = useState(false);
  const g = gitLine(task);
  const more = task.text.trim() !== task.title;
  return (
    <>
      <div className="task-where muted small">
        {task.branch && (
          <span className="task-branch" title={task.worktreePath}>
            ⎇ {task.git?.branch || task.branch}
          </span>
        )}
        <span title={task.dir}>📁 {base(task.dir)}</span>
        {task.model && <span>· {task.model}</span>}
        <span title="tmux 会话">· {s.name}</span>
        {task.parent &&
          (parentOpen ? (
            <button className="ghost task-parent" title={`打开派出它的会话 ${task.parent}`} onClick={parentOpen}>
              ↖ 由 {task.parent} 派出
            </button>
          ) : (
            <span className="task-parent">· 由 {task.parent} 派出</span>
          ))}
        {more && (
          <button className="ghost task-full" onClick={() => setFull(!full)}>
            {full ? "收起" : "需求全文"}
          </button>
        )}
      </div>
      {full && <pre className="task-text">{task.text}</pre>}
      {g && <div className="task-git small">{g}</div>}
    </>
  );
}

// Ready-made requests for the worker. Sent only when the user taps them,
// as if typed; the hub adds nothing to a worker on its own.
const mergeText = (t: Task) =>
  `请把这个任务的改动都提交，然后合并进主工作区（${t.dir}）当前的 ${t.git?.base || "主"} 分支：在主工作区里做合并，有冲突就解决，按项目自己的说明来（比如 CLAUDE.md 里的检查和提交要求）。合并完告诉我结果。`;
const prText = (t: Task) =>
  `请把这个任务的改动都提交，推送分支 ${t.git?.branch || t.branch}，开一个合并到 ${t.git?.base || "主分支"} 的 PR，按项目自己的说明来（比如 CLAUDE.md 里的要求），然后把 PR 链接告诉我。`;

function useArm<T extends string>() {
  const [arm, setArm] = useState<T | "">("");
  useEffect(() => {
    if (!arm) return;
    const t = setTimeout(() => setArm(""), 5000);
    return () => clearTimeout(t);
  }, [arm]);
  return [arm, setArm] as const;
}

async function finishTask(t: Task, clean: boolean, onToast: Props["onToast"]) {
  try {
    const r = await api<{ notes: string[] }>(`/api/tasks/${enc(t.id)}/finish`, { clean });
    if (r.notes.length) onToast(r.notes.join("；"), true);
    else onToast(!clean ? "会话已关，worktree 留着" : t.worktreePath && !t.removed ? "已清理：会话、worktree 和分支" : "任务已结束");
  } catch (e) {
    onToast((e as Error).message, true);
  }
}

// 待验收: look at the changes, have it merged, clean up
function ReviewActions({ task, s, onOpen, onToast }: { task: Task; s: Session; onOpen: (name: string) => void; onToast: Props["onToast"] }) {
  const [arm, setArm] = useArm<"clean" | "close">();
  const why = notCleanWhy(task);
  const wt = !!task.worktreePath && !task.removed && task.git?.exists !== false;
  const send = (text: string) =>
    api(`/api/sessions/${enc(s.name)}/send`, { text }).then(
      () => onToast(`已发给 ${s.name}`),
      (e) => onToast(`发送失败：${(e as Error).message}`, true),
    );
  return (
    <div className="task-actions">
      <div className="task-btns">
        <button
          onClick={() => {
            requestInspect(s.name, "git");
            onOpen(s.name);
          }}
        >
          看改动
        </button>
        {wt && (
          <button title={mergeText(task)} onClick={() => void send(mergeText(task))}>
            让它合并
          </button>
        )}
        {wt && (
          <button className="ghost" title={prText(task)} onClick={() => void send(prText(task))}>
            开 PR
          </button>
        )}
        <span className="spacer" />
        <button
          className={`task-clean ${arm === "clean" ? "armed" : ""}`}
          disabled={!!why}
          title={why ? `还不能清理：${why}` : wt ? "关会话、删 worktree 和已合并的分支" : "关会话，任务进已完成"}
          onClick={() => {
            if (arm !== "clean") return setArm("clean");
            setArm("");
            void finishTask(task, true, onToast);
          }}
        >
          {arm === "clean" ? (wt ? "再点一次：关会话、删 worktree 和分支" : "再点一次结束") : wt ? "清理" : "结束"}
        </button>
      </div>
      {why && <div className="task-why small">还不能清理：{why}</div>}
      {wt && (
        <button
          className={`ghost task-close ${arm === "close" ? "armed" : ""}`}
          onClick={() => {
            if (arm !== "close") return setArm("close");
            setArm("");
            void finishTask(task, false, onToast);
          }}
        >
          {arm === "close" ? "再点一次：只关会话，worktree 和分支留着" : "只关会话，保留 worktree"}
        </button>
      )}
    </div>
  );
}

// 已完成: ended tasks, newest first
function History({ tasks, onToast }: { tasks: Task[]; onToast: Props["onToast"] }) {
  const [open, setOpen] = useState(() => loadPref("hub.historyOpen", false));
  useEffect(() => savePref("hub.historyOpen", open), [open]);
  const [arm, setArm] = useArm<string>();
  return (
    <section className="task-history">
      <button className="ghost th-toggle" onClick={() => setOpen(!open)}>
        {open ? "▾" : "▸"} 已完成的任务 {tasks.length}
      </button>
      {open &&
        tasks.map((t) => {
          const wtLeft = !!t.worktreePath && !t.removed && t.git?.exists !== false;
          const branchLeft = !!t.branch && !!t.removed && !t.branchGone;
          const why = notCleanWhy(t);
          const last = (t.last ?? "").split("\n").find((l) => l.trim()) ?? "";
          return (
            <div className="th-row" key={t.id} data-task={t.id}>
              <div className="th-main">
                <div className="th-title" title={t.text}>
                  {t.title}
                </div>
                <div className="muted small th-meta">
                  📁 {base(t.dir)} · {t.ended ? ago(t.ended) : ""}结束{t.branch && ` · ⎇ ${t.branch}`}
                  {wtLeft && " · worktree 还在"}
                  {branchLeft && " · 分支还在"}
                  {t.worktreePath && t.removed && !branchLeft && " · 已清理"}
                </div>
                {last && <div className="th-last">{last}</div>}
                {wtLeft && why && <div className="task-why small">{why}</div>}
              </div>
              <div className="th-actions">
                {(wtLeft || branchLeft) && (
                  <button disabled={wtLeft && !!why} title={why ? `还不能清理：${why}` : "git worktree remove + git branch -d（不强制）"} onClick={() => void finishTask(t, true, onToast)}>
                    {wtLeft ? "清理 worktree" : "删分支"}
                  </button>
                )}
                <button
                  className={`ghost th-del ${arm === t.id ? "armed" : ""}`}
                  title="只删这条记录，worktree 和分支不动"
                  onClick={() => {
                    if (arm !== t.id) return setArm(t.id);
                    setArm("");
                    void api(`/api/tasks/${enc(t.id)}`, {}, "DELETE").catch((e) => onToast((e as Error).message, true));
                  }}
                >
                  {arm === t.id ? "再点一次删除" : "删除记录"}
                </button>
              </div>
            </div>
          );
        })}
    </section>
  );
}
