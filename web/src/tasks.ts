// Tasks: shared helpers for the overview, the sidebar and the palette.
import type { Session, Task } from "./types";

/** The project a path belongs to: a Claude Code worktree counts as its repository. */
export function projectOf(path: string) {
  const i = path.indexOf("/.claude/worktrees/");
  return i > 0 ? path.slice(0, i) : path;
}

/** The project of a session: its task's, else its folder's. */
export function sessionProject(s: Session, byName: Map<string, Task>) {
  return byName.get(s.name)?.dir ?? projectOf(s.path);
}

/** Live tasks by session name. */
export function liveTasks(tasks: Task[] | undefined) {
  const m = new Map<string, Task>();
  for (const t of tasks ?? []) if (t.state !== "ended") m.set(t.session, t);
  return m;
}

/** One task per paragraph: a blank line separates them. */
export function splitTasks(text: string) {
  return text
    .split(/\n[ \t]*\n/)
    .map((t) => t.trim())
    .filter(Boolean);
}

export const taskStateText: Record<Task["state"], string> = { starting: "启动中", working: "工作中", waiting: "等你确认", review: "待验收", ended: "已结束" };

/** "改了 N 个文件 · 领先 M 个提交" */
export function gitLine(t: Task) {
  const g = t.git;
  if (!g || !g.exists) return "";
  return `改了 ${g.dirty} 个文件 · 领先 ${g.ahead} 个提交`;
}

/** Why cleaning up isn't possible yet ("" when it is). */
export function notCleanWhy(t: Task) {
  const g = t.git;
  if (!t.worktreePath || t.removed || !g || !g.exists) return "";
  const why = [];
  if (g.dirty) why.push(`${g.dirty} 个文件没提交`);
  if (g.ahead) why.push(`${g.ahead} 个提交没合并进 ${g.base || "主分支"}`);
  return why.join("，");
}

export const MODELS = ["fable", "opus", "sonnet", "haiku"];
export const MAX_TASKS = 8;

// "看改动": a request for a session's inspector to open on a tab, picked up
// by its terminal when it mounts (or at once if it already has)
type InspectTab = "chat" | "git" | "files";
const wanted = new Map<string, InspectTab>();
const subs = new Set<(session: string) => void>();
export function requestInspect(session: string, tab: InspectTab) {
  wanted.set(session, tab);
  subs.forEach((f) => f(session));
}
export function takeInspect(session: string) {
  const t = wanted.get(session);
  wanted.delete(session);
  return t;
}
export function onInspect(f: (session: string) => void) {
  subs.add(f);
  return () => void subs.delete(f);
}
