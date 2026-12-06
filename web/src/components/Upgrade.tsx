import { useEffect, useState } from "react";
import { api } from "../api";
import type { UpgradeStatus } from "../types";
import { agoText } from "../limits";

const short = (h?: string) => (h ? h.slice(0, 7) : "");
const clock = (ms: number) => new Date(ms).toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit" });

/**
 * 版本与更新 at the bottom of 用量: the running version, a check for new
 * commits upstream, and 升级 (fast-forward + deploy/install.sh on the
 * server). The server decides everything; the page only asks.
 */
export default function Upgrade({ up, onToast }: { up?: UpgradeStatus | null; onToast: (m: string, err?: boolean) => void }) {
  const [busy, setBusy] = useState<"" | "check" | "upgrade">("");
  const [armed, setArmed] = useState(false);
  const [, tick] = useState(0); // "3 分钟前" moves on by itself
  useEffect(() => {
    const t = setInterval(() => tick((n) => n + 1), 30_000);
    return () => clearInterval(t);
  }, []);
  useEffect(() => {
    if (!armed) return;
    const t = setTimeout(() => setArmed(false), 15_000);
    return () => clearTimeout(t);
  }, [armed]);

  if (!up) return null;
  const job = up.job;
  const running = job?.state === "running";

  const check = async () => {
    setBusy("check");
    try {
      const r = await api<{ fetched: boolean; status: UpgradeStatus }>("/api/upgrade/check", {});
      if (!r.fetched) onToast("1 分钟内只联网检查一次，已重新读取服务器上的源码");
    } catch (e) {
      onToast((e as Error).message, true);
    } finally {
      setBusy("");
    }
  };
  const upgrade = async () => {
    if (!armed) return setArmed(true);
    setArmed(false);
    setBusy("upgrade");
    try {
      await api("/api/upgrade", {});
    } catch (e) {
      onToast((e as Error).message, true);
    } finally {
      setBusy("");
    }
  };
  const dismiss = () => void api("/api/upgrade/dismiss", {}).catch((e) => onToast((e as Error).message, true));

  return (
    <section className="usage-block upgrade" id="upgrade">
      <h4>版本与更新</h4>
      <div className="up-head">
        <span className="up-ver">
          当前版本 <code>{up.version}</code>
          {up.branch && <span className="muted small"> · {up.upstream ? `${up.branch} ← ${up.upstream}` : up.branch}</span>}
        </span>
        <span className="muted small up-checked">{up.checking ? "正在检查…" : up.checkedAt ? `${agoText(up.checkedAt / 1000)}检查过` : up.enabled ? "每天自动检查一次" : ""}</span>
        {up.enabled && (
          <button onClick={() => void check()} disabled={!!busy || up.checking || running}>
            {busy === "check" || up.checking ? "检查中…" : "检查更新"}
          </button>
        )}
      </div>

      {!up.enabled && <p className="muted small">{up.reason}</p>}
      {up.checkError && <p className="up-err small">检查失败：{up.checkError}</p>}

      {job && running && (
        <div className="up-job running">
          <div>
            ⏳ 正在升级到 <code>{job.toTag || short(job.to)}</code>（{clock(job.started)} 开始）。服务器在重新编译，完成后 hub 会重启：页面会断开一会儿再自动连回，会话照常运行。
          </div>
          <pre className="up-log">{job.log || "（还没有输出）"}</pre>
        </div>
      )}
      {job && job.state === "ok" && (
        <div className="up-job ok">
          <span>✅ {job.message}</span>
          <button className="ghost" onClick={dismiss}>
            知道了
          </button>
        </div>
      )}
      {job && job.state === "failed" && (
        <div className="up-job failed">
          <div className="up-job-head">
            <span>❌ {job.message}</span>
            <button className="ghost" onClick={dismiss}>
              知道了
            </button>
          </div>
          {job.log && <pre className="up-log">{job.log}</pre>}
        </div>
      )}

      {up.enabled && !running && (
        <>
          {up.behind > 0 ? (
            <div className="up-new">
              <div>
                上游有 <b>{up.behind}</b> 个新提交{up.tag && <>，最新标签 <code>{up.tag}</code></>}
              </div>
              <ul className="up-commits">
                {(up.commits ?? []).map((c) => (
                  <li key={c.hash}>
                    <code>{c.hash}</code> <span>{c.subject}</span>
                  </li>
                ))}
                {up.behind > (up.commits?.length ?? 0) && <li className="muted">… 还有 {up.behind - (up.commits?.length ?? 0)} 个</li>}
              </ul>
            </div>
          ) : up.undeployed ? (
            <p className="up-new">服务器上的源码（{short(up.head)}）和运行中的程序（{up.running}）不一样：拉取了但还没部署。升级会重新部署它。</p>
          ) : (
            !up.new && <p className="up-latest">已是最新{up.dirty ? "（源码有没提交的改动）" : ""}</p>
          )}
          {up.new &&
            (up.can ? (
              <div className="up-act">
                <button className={armed ? "armed" : "primary"} onClick={() => void upgrade()} disabled={!!busy}>
                  {busy === "upgrade" ? "开始中…" : armed ? "确认升级" : "升级"}
                </button>
                <span className="muted small">
                  {armed ? "再点一次开始。大约要几分钟：服务器重新编译并重启 hub，页面会断开一会儿再自动连回，会话照常运行。" : "快进到上游并重新部署（deploy/install.sh）"}
                </span>
              </div>
            ) : (
              <p className="up-refusal">{up.refusal}</p>
            ))}
          {up.manual && up.new && <pre className="up-log">{up.manual.join("\n")}</pre>}
        </>
      )}
    </section>
  );
}
