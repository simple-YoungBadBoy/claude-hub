import { useEffect, useState } from "react";
import { liveTasks, nestByParent, sessionProject } from "../tasks";
import type { HubState, Session, Task } from "../types";
import PushToggle from "./PushToggle";
import { age, base, ContextBar, doingText, shortPath } from "./SessionBits";

type Props = {
  sessions: Session[];
  tasks?: Task[];
  hooks: HubState["hooks"];
  active: string | null;
  onOpen: (name: string) => void;
  onNew: (dir?: string) => void;
  onKill: (name: string) => void;
  onRename: (name: string, to: string) => void;
  onToast: (msg: string, err?: boolean) => void;
};

const rank: Record<string, number> = { waiting: 0, error: 1, working: 2, idle: 3, "": 4 };

/**
 * Claude sessions grouped by project, the ones that need you first. A task's
 * session belongs to its project, and so does any session inside one of the
 * project's Claude Code worktrees (<repo>/.claude/worktrees/<name>).
 */
export function groupSessions(sessions: Session[], tasks?: Task[]) {
  const byName = liveTasks(tasks);
  const by = new Map<string, Session[]>();
  for (const s of sessions.filter((x) => x.claude)) {
    const p = sessionProject(s, byName);
    by.set(p, [...(by.get(p) ?? []), s]);
  }
  const order = (a: Session, b: Session) => rank[a.status] - rank[b.status] || b.created - a.created;
  const groups = [...by.entries()].map(([dir, list]) => {
    const sorted = list.sort(order);
    // the group's place is its most urgent session's; within it a main
    // conversation comes first, and a task sits under the session that
    // dispatched it
    const top = sorted[0];
    const nested = nestByParent([...sorted].sort((a, b) => Number(!!b.lead) - Number(!!a.lead)), byName);
    return { dir, top, list: nested.map((x) => x.s), depth: new Map(nested.map((x) => [x.s.name, x.depth])) };
  });
  return groups.sort((a, b) => order(a.top, b.top));
}

export default function Sidebar(p: Props) {
  const [editing, setEditing] = useState<string | null>(null);
  // closing asks for a second tap on the same button: window.confirm() is
  // silently "cancel" in the Mac app's webview, so it could never close
  const [arm, setArm] = useState<string | null>(null);
  useEffect(() => {
    if (!arm) return;
    const t = setTimeout(() => setArm(null), 4000);
    return () => clearTimeout(t);
  }, [arm]);
  const groups = groupSessions(p.sessions, p.tasks);
  const tasks = liveTasks(p.tasks);
  const others = p.sessions.filter((s) => !s.claude);
  const keyOf = new Map(groups.flatMap((g) => g.list).map((s, i) => [s.name, i + 1]));
  const row = (s: Session, depth = 0) => (
    <div
      key={s.name}
      className={`session ${p.active === s.name ? "active" : ""} ${depth ? "child" : ""}`}
      style={depth ? { marginLeft: depth * 14 } : undefined}
      onClick={() => p.onOpen(s.name)}
      title={`${s.path}\n${s.command}${s.attached ? `\n${s.attached} 个终端已连接` : ""}`}
    >
      <span className={`dot ${s.claude ? s.status : "other"}`} />
      <div className="session-main">
        {editing === s.name ? (
          <input
            autoFocus
            defaultValue={s.name}
            onClick={(e) => e.stopPropagation()}
            onBlur={() => setEditing(null)}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                const v = (e.target as HTMLInputElement).value.trim();
                if (v && v !== s.name) p.onRename(s.name, v);
                setEditing(null);
              } else if (e.key === "Escape") setEditing(null);
            }}
          />
        ) : (
          <div className="session-name" onDoubleClick={() => setEditing(s.name)}>
            {s.lead && (
              <span className="lead-mark" title="主对话：确认需求、派任务、验收、汇报">
                主对话
              </span>
            )}
            {s.name}
            {s.claude && s.unread && <span className="unread-dot" title="做完了，你还没看" />}
          </div>
        )}
        {s.claude && (tasks.get(s.name)?.title || s.summary?.title) && <div className="session-title">{tasks.get(s.name)?.title || s.summary?.title}</div>}
        {tasks.has(s.name) && (
          <div className="session-branch" title={tasks.get(s.name)?.worktreePath}>
            <span className="task-mark">任务</span>
            {tasks.get(s.name)?.branch && ` ⎇ ${tasks.get(s.name)?.git?.branch || tasks.get(s.name)?.branch}`}
          </div>
        )}
        {!tasks.get(s.name)?.branch && s.path.includes("/.claude/worktrees/") && <div className="session-branch">⎇ {s.path.split("/.claude/worktrees/")[1]}</div>}
        {s.claude && s.status === "idle" && s.summary?.last && (
          <div className="session-last" title={s.summary.last}>
            ↳ {s.summary.last}
          </div>
        )}
        <div className="session-sub" title={s.activity || undefined}>
          {s.claude ? (
            <>
              {doingText(s)} · ⏱ {age(s.created)}
              {(keyOf.get(s.name) ?? 99) <= 9 && <kbd className="desktop-only">⌘{keyOf.get(s.name)}</kbd>}
            </>
          ) : (
            <>
              {s.command} · {shortPath(s.path)}
            </>
          )}
        </div>
        {s.claude && s.context && <ContextBar c={s.context} />}
      </div>
      <button
        className={`icon kill ${arm === s.name ? "armed" : ""}`}
        title={arm === s.name ? `再点一次关闭：${s.claude ? "Claude" : "里面运行的程序"}会被结束，释放内存` : "关闭会话"}
        onClick={(e) => {
          e.stopPropagation();
          if (arm === s.name) {
            setArm(null);
            p.onKill(s.name);
          } else setArm(s.name);
        }}
      >
        {arm === s.name ? "确认关闭" : "×"}
      </button>
    </div>
  );
  return (
    <div className="sessions">
      <button className="primary new-btn" onClick={() => p.onNew()}>
        ＋ 新对话
      </button>
      <div className="session-list">
        {groups.length === 0 && <div className="empty">还没有 Claude 会话</div>}
        {groups.map((g) => (
          <div className="project" key={g.dir}>
            <div className="project-head" title={g.dir}>
              <span className="project-name">📁 {base(g.dir)}</span>
              <span className="project-count">{g.list.length}</span>
              <button className="icon" title={`在 ${g.dir} 里新开一个对话`} onClick={() => p.onNew(g.dir)}>
                ＋
              </button>
            </div>
            {g.list.map((s) => row(s, g.depth.get(s.name)))}
          </div>
        ))}
        {others.length > 0 && (
          <div className="session-group" title="服务器上直接开的 tmux 会话（没在运行 claude）">
            其他 tmux 会话（{others.length}）
          </div>
        )}
        {others.map((s) => row(s))}
      </div>
      {p.hooks.installed < p.hooks.total && p.sessions.some((s) => s.claude) && !p.sessions.some((s) => s.hooked) && (
        <div className="hooks-hint" title="在服务器上运行：~/claude-hub/bin/claude-hub hooks install（或让 Claude 用 hub skill 安装）">
          状态靠读屏识别 · 装上 hooks 更准，还能看上下文占用
        </div>
      )}
      <PushToggle onToast={p.onToast} />
    </div>
  );
}
