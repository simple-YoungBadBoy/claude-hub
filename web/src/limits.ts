// Subscription rate limits, as Claude Code's status line reports them.
import type { LimitState, LimitWindow } from "./types";

/** From this share of a window on, the reading turns to the warning colour. */
export const LIMIT_WARN = 80;

/** The window if it has not reset yet (the server forgets it too, a little later). */
export function live(w: LimitWindow | undefined, now = Date.now()): LimitWindow | undefined {
  return w && w.resetsAt * 1000 > now ? w : undefined;
}

export function hasLimits(l: LimitState | undefined) {
  return !!(live(l?.fiveHour) || live(l?.sevenDay));
}

const WEEKDAYS = ["周日", "周一", "周二", "周三", "周四", "周五", "周六"];

/** "2 小时 10 分后重置" within a day, "周四 09:00 重置" further out. */
export function resetText(resetsAt: number, now = Date.now()) {
  const ms = resetsAt * 1000 - now;
  if (ms < 60_000) return "马上重置";
  const m = Math.round(ms / 60_000);
  if (m < 60) return `${m} 分钟后重置`;
  if (m < 24 * 60) return m % 60 ? `${Math.floor(m / 60)} 小时 ${m % 60} 分后重置` : `${m / 60} 小时后重置`;
  const d = new Date(resetsAt * 1000);
  const hm = d.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false });
  return `${WEEKDAYS[d.getDay()]} ${hm} 重置`;
}

/** How old the data is: "刚刚", "3 分钟前", "2 小时前". */
export function agoText(at: number, now = Date.now()) {
  const m = Math.floor((now / 1000 - at) / 60);
  if (m < 1) return "刚刚";
  if (m < 60) return `${m} 分钟前`;
  if (m < 48 * 60) return `${Math.floor(m / 60)} 小时前`;
  return `${Math.floor(m / 1440)} 天前`;
}

export const pctText = (p: number) => `${p >= 10 || p === 0 ? Math.round(p) : p.toFixed(1)}%`;
