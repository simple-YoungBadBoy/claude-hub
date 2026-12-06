import { useCallback, useEffect, useRef, useState } from "react";
import ServerLoad from "./ServerLoad";
import Upgrade from "./Upgrade";
import { api } from "../api";
import type { HubState, LimitState, UpgradeStatus, LimitWindow, UsageConv, UsageCounts, UsageReport } from "../types";
import { agoText, hasLimits, LIMIT_WARN, live, pctText, resetText } from "../limits";

export function fmtTokens(n: number) {
  if (n >= 1e9) return `${(n / 1e9).toFixed(2)}B`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(n >= 1e8 ? 0 : 1)}M`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(n >= 1e5 ? 0 : 1)}k`;
  return String(n);
}

const total = (c: UsageCounts) => c.input + c.output + c.cacheRead + c.cacheWrite;

function shortPath(p: string) {
  const parts = p.split("/").filter(Boolean);
  return parts.length > 2 ? "…/" + parts.slice(-2).join("/") : p;
}

function Breakdown({ title, rows, path }: { title: string; rows: UsageReport["models"]; path?: boolean }) {
  return (
    <section className="usage-block">
      <h4>{title}</h4>
      {rows.length === 0 ? (
        <div className="muted small">今天还没有记录</div>
      ) : (
        <table className="usage-table">
          <thead>
            <tr>
              <th></th>
              <th>请求</th>
              <th>输入</th>
              <th>输出</th>
              <th>缓存写入</th>
              <th>缓存读取</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.name}>
                <td className="usage-name" title={r.name}>
                  {path ? shortPath(r.name) : r.name}
                </td>
                <td>{r.messages.toLocaleString()}</td>
                <td>{fmtTokens(r.input)}</td>
                <td>{fmtTokens(r.output)}</td>
                <td>{fmtTokens(r.cacheWrite)}</td>
                <td>{fmtTokens(r.cacheRead)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}

function LimitRow({ name, w }: { name: string; w: LimitWindow }) {
  const level = w.pct >= 95 ? "high" : w.pct >= LIMIT_WARN ? "mid" : "low";
  return (
    <div className={`limit-row limit-${level}`}>
      <span className="limit-name">{name}</span>
      <div className="limit-bar">
        <div className="limit-fill" style={{ width: `${Math.max(1, Math.min(100, w.pct))}%` }} />
      </div>
      <b className="limit-pct">{pctText(w.pct)}</b>
      <span className="limit-reset muted small">{resetText(w.resetsAt)}</span>
    </div>
  );
}

/** How much of the subscription's 5-hour and weekly limits is used. */
function Limits({ limits, ours }: { limits?: LimitState; ours: boolean }) {
  const [, tick] = useState(0); // "2 小时 10 分后重置" moves on by itself
  useEffect(() => {
    const t = setInterval(() => tick((n) => n + 1), 30_000);
    return () => clearInterval(t);
  }, []);
  const five = live(limits?.fiveHour);
  const seven = live(limits?.sevenDay);
  return (
    <section className="usage-block limits">
      <h4>额度</h4>
      {hasLimits(limits) ? (
        <>
          {five && <LimitRow name="5 小时" w={five} />}
          {seven && <LimitRow name="每周" w={seven} />}
          <div className="muted small limit-note">
            来自 Claude Code 状态栏 · {limits?.at ? `更新于${agoText(limits.at)}` : ""}
            {!ours && " · 状态栏已经换成别的命令，不再更新（再运行一次 claude-hub hooks install）"}
          </div>
        </>
      ) : (
        <div className="muted small limit-empty">
          {ours ? (
            <p>已接入 Claude Code 状态栏，还没收到额度。</p>
          ) : (
            <p>
              在服务器上运行一次 <code>~/claude-hub/bin/claude-hub hooks install</code>，这里就会显示 5 小时和每周额度（原来的状态栏照常显示）。
            </p>
          )}
          <p>只有订阅账号（Pro / Max）有额度；每个会话收到第一次回复后才有数据。</p>
        </div>
      )}
    </section>
  );
}

const kinds = (c: UsageCounts) => `输出 ${fmtTokens(c.output)} · 输入 ${fmtTokens(c.input)} · 缓存写入 ${fmtTokens(c.cacheWrite)} · 缓存读取 ${fmtTokens(c.cacheRead)}`;

/** Today's conversations that cost the most, by estimated price. */
function Costly({ convs, onOpen }: { convs: UsageConv[]; onOpen: (name: string) => void }) {
  return (
    <section className="usage-block costly">
      <h4>今天最费的对话</h4>
      {convs.length === 0 ? (
        <div className="muted small">今天还没有记录</div>
      ) : (
        <>
          <div className="conv-list">
            {convs.map((c) => {
              const title = c.title || c.id.slice(0, 8);
              return (
                <div key={c.id} className={`conv-row ${c.session ? "live" : ""}`}>
                  <div className="conv-main">
                    {c.session ? (
                      <button className="conv-title link" title={`打开会话 ${c.session}`} onClick={() => onOpen(c.session!)}>
                        {title}
                      </button>
                    ) : (
                      <span className="conv-title" title={c.id}>
                        {title}
                      </span>
                    )}
                    <span className="conv-where muted small" title={c.project}>
                      {c.session && <span className="conv-session">▸ {c.session} · </span>}
                      {shortPath(c.project)} · {c.model}
                    </span>
                    <span className="conv-kinds muted small">{kinds(c)}</span>
                  </div>
                  <div className="conv-share" title={`约占今天估算费用的 ${(c.share * 100).toFixed(1)}%`}>
                    <b>{Math.round(c.share * 100)}%</b>
                    <div className="conv-share-bar">
                      <div style={{ width: `${Math.max(2, c.share * 100)}%` }} />
                    </div>
                  </div>
                </div>
              );
            })}
          </div>
          <p className="muted small conv-note">按估算费用排序，不是按 token 数：输出和缓存写入比缓存读取贵得多。</p>
        </>
      )}
    </section>
  );
}

type Props = {
  onToast: (m: string, err?: boolean) => void;
  limits?: LimitState;
  hooks: HubState["hooks"];
  onOpen: (name: string) => void;
  upgrade?: UpgradeStatus | null;
};

export default function Usage({ onToast, limits, hooks, onOpen, upgrade }: Props) {
  const [r, setR] = useState<UsageReport | null>(null);
  const [busy, setBusy] = useState(false);
  const [metric, setMetric] = useState<"total" | "output">("total");

  const lastErr = useRef("");
  const load = useCallback(async () => {
    setBusy(true);
    try {
      setR(await api<UsageReport>("/api/usage"));
      lastErr.current = "";
    } catch (e) {
      // say it once, not every 30 s while the server is away
      const msg = (e as Error).message;
      if (msg !== lastErr.current) onToast(`读取用量失败：${msg}`, true);
      lastErr.current = msg;
    } finally {
      setBusy(false);
    }
  }, [onToast]);

  useEffect(() => {
    void load();
    const t = setInterval(() => !document.hidden && void load(), 30_000);
    return () => clearInterval(t);
  }, [load]);

  if (!r)
    return (
      <div className="usage-page">
        <div className="placeholder usage-wait">{busy ? "正在统计（第一次要读一会儿）…" : "没有数据"}</div>
        <Upgrade up={upgrade} onToast={onToast} />
      </div>
    );

  const t = r.today;
  const value = (c: UsageCounts) => (metric === "total" ? total(c) : c.output);
  const max = Math.max(1, ...r.days.map(value));
  const updated = new Date(r.scannedAt * 1000).toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit" });
  const cards: [string, number, string][] = [
    ["输出", t.output, "Claude 写出的内容"],
    ["输入", t.input, "未命中缓存的输入"],
    ["缓存写入", t.cacheWrite, "新写入提示缓存"],
    ["缓存读取", t.cacheRead, "命中缓存的上下文，最便宜"],
  ];

  return (
    <div className="usage-page">
      <div className="usage-head">
        <h3>今日用量</h3>
        <span className="muted small">
          {r.days[r.days.length - 1]?.day} · 更新于 {updated} · 来自服务器上所有 Claude Code 对话
        </span>
        <span className="spacer" />
        <button onClick={() => void load()} disabled={busy}>
          {busy ? "统计中…" : "刷新"}
        </button>
      </div>

      <Limits limits={limits} ours={r.statusLine ?? !!hooks.statusLine} />

      <ServerLoad />

      <div className="usage-cards">
        <div className="usage-card big">
          <span className="muted">总 token</span>
          <b>{fmtTokens(total(t))}</b>
          <span className="muted small">
            {t.messages.toLocaleString()} 次请求
            {r.todaySub.messages > 0 && ` · 子代理 ${fmtTokens(total(r.todaySub))}`}
          </span>
        </div>
        {cards.map(([k, v, hint]) => (
          <div key={k} className="usage-card" title={hint}>
            <span className="muted">{k}</span>
            <b>{fmtTokens(v)}</b>
          </div>
        ))}
      </div>

      <Costly convs={r.convs ?? []} onOpen={onOpen} />

      <section className="usage-block">
        <h4 className="usage-days-head">
          最近 {r.days.length} 天
          <span className="seg">
            <button className={metric === "total" ? "on" : ""} onClick={() => setMetric("total")}>
              总 token
            </button>
            <button className={metric === "output" ? "on" : ""} onClick={() => setMetric("output")}>
              输出
            </button>
          </span>
        </h4>
        <div className="usage-days">
          {r.days.map((d, i) => {
            const v = value(d);
            const today = i === r.days.length - 1;
            return (
              <div
                key={d.day}
                className={`usage-day ${today ? "today" : ""}`}
                title={`${d.day}\n总 ${total(d).toLocaleString()}\n输出 ${d.output.toLocaleString()} · 输入 ${d.input.toLocaleString()}\n缓存写入 ${d.cacheWrite.toLocaleString()} · 缓存读取 ${d.cacheRead.toLocaleString()}\n${d.messages} 次请求`}
              >
                <span className="usage-day-val">{v ? fmtTokens(v) : ""}</span>
                <div className="usage-bar" style={{ height: `${v ? Math.max(3, (v / max) * 100) : 0}%` }} />
                <span className="usage-day-label">{today ? "今天" : d.day.slice(5)}</span>
              </div>
            );
          })}
        </div>
      </section>

      <div className="usage-grid">
        <Breakdown title="按模型" rows={r.models} />
        <Breakdown title="按项目" rows={r.projects} path />
      </div>
      <p className="muted small">只统计 token；「最费的对话」按公开价格的比例估算，不是账单。数据来自服务器上的 ~/.claude/projects。</p>

      <Upgrade up={upgrade} onToast={onToast} />
    </div>
  );
}
