import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { api } from "../api";
import { loadPref, savePref } from "../prefs";
import { MAX_TASKS, MODELS, splitTasks } from "../tasks";
import type { Task } from "../types";
import { fmtBytes, memTight, useSysInfo } from "./ServerLoad";
import { base, clearField } from "./SessionBits";

// 派任务: requirements for one project, one Claude session each (in its own
// worktree by default). The text stays on this device until dispatched.

const DRAFT_KEY = "hub.taskDraft";
const PER_WORKER = 300 << 20;
type Project = { dir: string; repo: boolean; from?: string };

type Props = {
  projects: string[];
  dir: string; // preselected project
  focus: number; // changes when ⌘K asks for the composer
  onToast: (msg: string, err?: boolean) => void;
  onDispatched: (tasks: Task[]) => void;
};

export default function TaskComposer({ projects, dir: want, focus, onToast, onDispatched }: Props) {
  const [dir, setDir] = useState(want);
  const box = useRef<HTMLTextAreaElement>(null);
  const root = useRef<HTMLDivElement>(null);
  const [count, setCount] = useState(0);
  const [wt, setWt] = useState(() => loadPref("hub.taskWorktree", true));
  const [model, setModel] = useState("");
  const [proj, setProj] = useState<Project | null>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [focused, setFocused] = useState(false);
  const composing = useRef(false);
  const compEnd = useRef(0);
  const sys = useSysInfo(15000);

  // ⌘K "给 X 派任务": switch to that project and type
  useEffect(() => {
    if (!focus) return;
    setDir(want);
    root.current?.scrollIntoView({ block: "nearest" });
    box.current?.focus();
  }, [focus]); // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => {
    if (!dir && want) setDir(want);
  }, [want]); // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => savePref("hub.taskWorktree", wt), [wt]);

  // is it a git repository, and where would branches start
  useEffect(() => {
    if (!dir) return;
    let live = true;
    setProj(null);
    api<Project>(`/api/tasks/project?dir=${encodeURIComponent(dir)}`)
      .then((p) => live && setProj(p))
      .catch(() => {});
    return () => {
      live = false;
    };
  }, [dir]);

  const fit = (el: HTMLTextAreaElement) => {
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight + 2, 260)}px`;
  };
  // uncontrolled, like the other inputs: a re-render from a hub push must
  // not overwrite text an IME hasn't reported yet
  useEffect(() => {
    const el = box.current;
    if (!el) return;
    el.value = loadPref(DRAFT_KEY, "");
    fit(el);
    setCount(splitTasks(el.value).length);
  }, []);

  const useWorktree = wt && proj?.repo !== false;
  const n = count;
  const tight = !!sys?.available && sys.memAvail - n * PER_WORKER < Math.max(sys.memTotal * 0.15, 500 << 20);

  const dispatch = async () => {
    const el = box.current;
    if (!el || busy) return;
    const texts = splitTasks(el.value);
    if (!texts.length) return setErr("先写需求");
    if (texts.length > MAX_TASKS) return setErr(`一次最多派 ${MAX_TASKS} 个任务`);
    setBusy(true);
    setErr("");
    try {
      const r = await api<{ tasks: Task[] }>("/api/tasks", { dir, texts, worktree: useWorktree, model });
      savePref(DRAFT_KEY, null);
      clearField(el);
      el.blur();
      fit(el);
      setCount(0);
      onToast(`派出了 ${r.tasks.length} 个任务`);
      onDispatched(r.tasks);
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.nativeEvent.isComposing || e.keyCode === 229 || composing.current || performance.now() - compEnd.current < 80) return;
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      void dispatch();
    }
  };

  const options = projects.includes(dir) || !dir ? projects : [dir, ...projects];
  return (
    <div
      className={`task-compose ${focused || count > 0 || err ? "active" : ""}`}
      ref={root}
      onFocus={() => setFocused(true)}
      onBlur={(e) => !e.currentTarget.contains(e.relatedTarget as Node | null) && setFocused(false)}
    >
      <div className="tc-head">
        <b>派任务</b>
        <select className="tc-proj" value={dir} onChange={(e) => setDir(e.target.value)} title={dir}>
          {options.map((d) => (
            <option key={d} value={d}>
              📁 {base(d)}
            </option>
          ))}
        </select>
        <span className="muted small tc-path" title={dir}>
          {dir}
        </span>
      </div>
      <textarea
        ref={box}
        rows={3}
        placeholder={"写需求：一段一个任务，空一行分开（⌘/Ctrl + 回车派发）\n\n例如：登录页加「记住我」\n\n例如：导出按钮支持 CSV"}
        onInput={(e) => {
          const el = e.currentTarget;
          savePref(DRAFT_KEY, el.value.trim() ? el.value : null);
          setCount(splitTasks(el.value).length);
          setErr("");
          fit(el);
        }}
        onKeyDown={onKey}
        onCompositionStart={() => (composing.current = true)}
        onCompositionEnd={() => {
          composing.current = false;
          compEnd.current = performance.now();
        }}
      />
      <div className="tc-opts">
        <label className="check tc-wt">
          <input type="checkbox" checked={useWorktree} disabled={proj?.repo === false} onChange={(e) => setWt(e.target.checked)} />
          独立 worktree
        </label>
        <select className="tc-model" value={model} onChange={(e) => setModel(e.target.value)} title="这批任务用的模型">
          <option value="">默认模型</option>
          {MODELS.map((m) => (
            <option key={m} value={m}>
              {m}
            </option>
          ))}
        </select>
        <span className="spacer" />
        <span className="muted small tc-count">{n > 0 ? `${n} 个任务` : ""}</span>
        <button className="primary tc-go" disabled={busy || n === 0 || n > MAX_TASKS} onClick={() => void dispatch()} title="Ctrl/⌘ + 回车">
          {busy ? "派发中…" : n > MAX_TASKS ? `最多 ${MAX_TASKS} 个` : n > 1 ? `派 ${n} 个任务` : "派任务"}
        </button>
      </div>
      <div className="muted small tc-hint">
        {proj?.repo === false
          ? "不是 git 仓库：任务直接在这个目录里做，几个任务会改同一份文件。"
          : useWorktree
            ? `每个任务一个新分支和目录（.claude/worktrees/），互不干扰。新分支从 ${proj?.from ?? "远端默认分支"} 开出，本地没推送的提交不在里面；被 git 忽略的文件（依赖、.env）不会复制，除非写进 .worktreeinclude。`
            : "不用 worktree：任务直接在主目录里做，几个任务会改同一份文件。"}
        {sys?.available && (
          <span className={tight || memTight(sys) ? "error" : ""}>
            {" "}
            服务器还剩 {fmtBytes(sys.memAvail)} 内存，每个 Claude 约 300 MB{tight ? "，不够了，先关掉一些会话" : ""}。
          </span>
        )}
      </div>
      {err && <div className="error tc-err">{err}</div>}
    </div>
  );
}
