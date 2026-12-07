import { taskStateText } from "../tasks";
import type { Task } from "../types";

// Above a main conversation's terminal: the tasks it has out, so the user
// sees what is being done without leaving it; a tap opens that worker.

const dot: Record<Task["state"], string> = { starting: "working", working: "working", waiting: "waiting", review: "idle", ended: "other" };
const urgency: Record<Task["state"], number> = { waiting: 0, review: 1, working: 2, starting: 3, ended: 4 };

export default function LeadStrip({ tasks, onOpen }: { tasks: Task[]; onOpen: (session: string) => void }) {
  const list = [...tasks].sort((a, b) => urgency[a.state] - urgency[b.state] || b.created - a.created);
  return (
    <div className="lead-strip">
      <span className="lead-strip-head">{list.length ? `派出的任务 ${list.length}` : "还没有派出的任务"}</span>
      {list.map((t) => (
        <button key={t.id} className={`lead-task ts-${t.state}`} data-task={t.id} onClick={() => onOpen(t.session)} title={`${taskStateText[t.state]} · ${t.title}\n打开这个任务的会话`}>
          <span className={`dot ${dot[t.state]}`} />
          <span className="lead-task-title">{t.title}</span>
          <span className="lead-task-state">{taskStateText[t.state]}</span>
        </button>
      ))}
    </div>
  );
}
