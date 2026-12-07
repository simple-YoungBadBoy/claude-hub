import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api, connectEvents, onUnauthorized, Unauthorized } from "./api";
import type { HubState, LimitState, MahjongView, PetState, PokerView, Preview, Session, Task, UpgradeStatus } from "./types";
import { LIMIT_WARN, live, pctText, resetText } from "./limits";
import { childTasks, liveTasks, projectOf, sessionProject } from "./tasks";
import { chime, notify } from "./notify";
import Login from "./components/Login";
import Sidebar, { groupSessions } from "./components/Sidebar";
import { getTheme, setTheme as applyThemeChoice, type Theme } from "./theme";
import NewSession from "./components/NewSession";
import Terminal from "./components/Terminal";
import Pet, { MiniPet } from "./components/Pet";
import LiveStrip from "./components/LiveStrip";
import Palette, { type PaletteItem } from "./components/Palette";
import { loadPref, savePref, stepFontSize } from "./prefs";

// The games and the usage page load on first use: a smaller first download
// over the remote link. They are fetched in the background once idle.
const loadPoker = () => import("./components/Poker");
const loadMahjong = () => import("./components/Mahjong");
const loadUsage = () => import("./components/Usage");
const loadBoard = () => import("./components/Board");
const Poker = lazy(loadPoker);
const Mahjong = lazy(loadMahjong);
const Usage = lazy(loadUsage);
const Board = lazy(loadBoard);

// The last state seen, shown at once on the next launch while connecting.
const STATE_KEY = "hub.state";
const RECENT_KEY = "hub.recent";
const isMac = /Mac|iPhone|iPad/.test(navigator.platform);
const MOD = isMac ? "⌘" : "Ctrl+";
const TAB_NAMES: Record<Tab, string> = { board: "总览", chat: "对话", poker: "德州", mahjong: "麻将", pet: "宠物", usage: "用量" };
const statusWord: Record<string, string> = { working: "工作中", waiting: "等你确认", idle: "空闲", error: "出错" };

type Tab = "board" | "chat" | "poker" | "mahjong" | "pet" | "usage";
type Toast = { id: number; msg: string; err?: boolean };

const load = <T,>(k: string, d: T): T => {
  try {
    const v = localStorage.getItem(k);
    return v ? (JSON.parse(v) as T) : d;
  } catch {
    return d;
  }
};
const save = (k: string, v: unknown) => {
  try {
    localStorage.setItem(k, JSON.stringify(v));
  } catch {
    /* ignore */
  }
};

export default function App() {
  const [auth, setAuth] = useState<"checking" | "need" | "ok">("checking");
  const [st, setSt] = useState<HubState | null>(() => loadPref<HubState | null>(STATE_KEY, null));
  const [showOffline, setShowOffline] = useState(false);
  const [pal, setPal] = useState(false);
  const [sideHidden, setSideHidden] = useState<boolean>(() => load("sideHidden", false));
  const [recent, setRecent] = useState<string[]>(() => loadPref<string[]>(RECENT_KEY, []));
  const retryEvents = useRef<() => void>(() => {});
  const [online, setOnline] = useState(false);
  const [tab, setTab] = useState<Tab>(() => load("tab", "chat"));
  const [active, setActive] = useState<string | null>(() => load("active", null));
  const [opened, setOpened] = useState<string[]>(() => (load<string | null>("active", null) ? [load("active", "")] : []));
  const fresh = useRef<{ name: string; at: number } | null>(null);
  const [newOpen, setNewOpen] = useState<false | { dir?: string }>(false);
  const [compose, setCompose] = useState<{ dir: string; n: number }>({ dir: "", n: 0 }); // ⌘K "给 X 派任务"
  const [theme, setThemeState] = useState<Theme>(getTheme);
  const [dock, setDock] = useState<boolean>(() => load("dock", true)); // terminal beside other tabs on wide screens
  const [wide, setWide] = useState(() => matchMedia("(min-width: 1200px)").matches);
  const [drawer, setDrawer] = useState(false); // phone: session list slides in
  const [toasts, setToasts] = useState<Toast[]>([]);
  const viewRef = useRef({ tab, active });
  // the build of the server this page was loaded from: when another build
  // answers (after an upgrade), this page's code is stale
  const bootBuild = useRef("");
  const [stale, setStale] = useState("");
  const seeBuild = useCallback((u?: UpgradeStatus | null) => {
    if (!u?.build) return;
    if (!bootBuild.current) bootBuild.current = u.build;
    else if (u.build !== bootBuild.current) setStale(u.version);
  }, []);
  const ctxAlerted = useRef<Record<string, boolean>>({});
  viewRef.current = { tab, active };

  const toast = useCallback((msg: string, err?: boolean) => {
    const id = Date.now() + Math.random();
    setToasts((t) => [...t.slice(-3), { id, msg, err }]);
    setTimeout(() => setToasts((t) => t.filter((x) => x.id !== id)), err ? 5000 : 3000);
  }, []);

  useEffect(() => save("tab", tab), [tab]);
  useEffect(() => save("dock", dock), [dock]);
  useEffect(() => {
    const mq = matchMedia("(min-width: 1200px)");
    const on = () => setWide(mq.matches);
    mq.addEventListener("change", on);
    return () => mq.removeEventListener("change", on);
  }, []);
  useEffect(() => save("active", active), [active]);
  useEffect(() => save("sideHidden", sideHidden), [sideHidden]);
  useEffect(() => savePref(RECENT_KEY, recent), [recent]);

  // remember the latest state for an instant next launch (not on every push)
  useEffect(() => {
    if (!st || auth !== "ok") return;
    const t = window.setTimeout(() => savePref(STATE_KEY, st), 2000);
    return () => clearTimeout(t);
  }, [st, auth]);
  useEffect(() => {
    if (auth === "need") {
      savePref(STATE_KEY, null);
      setSt(null);
    }
  }, [auth]);

  // a disconnect shorter than a moment isn't worth a banner
  useEffect(() => {
    if (online) return setShowOffline(false);
    const t = window.setTimeout(() => setShowOffline(true), 1500);
    return () => clearTimeout(t);
  }, [online]);

  // fetch the lazily loaded pages once the app is idle, so opening them is instant
  useEffect(() => {
    if (auth !== "ok") return;
    const t = window.setTimeout(() => {
      void loadPoker().catch(() => {});
      void loadMahjong().catch(() => {});
      void loadUsage().catch(() => {});
      void loadBoard().catch(() => {});
    }, 4000);
    return () => clearTimeout(t);
  }, [auth]);

  // logged out while open (token changed, cookie gone): check again, which
  // shows the login screen
  useEffect(() => onUnauthorized(() => setAuth((a) => (a === "ok" ? "checking" : a))), []);

  // auth check
  useEffect(() => {
    if (auth !== "checking") return;
    api<HubState>("/api/state")
      .then((s) => {
        seeBuild(s.upgrade);
        setSt(s);
        setAuth("ok");
      })
      .catch((e) => setAuth(e instanceof Unauthorized ? "need" : "ok"));
  }, [auth]);

  // live events
  useEffect(() => {
    if (auth !== "ok") return;
    const ev = connectEvents((type, data) => {
      switch (type) {
        case "state":
          seeBuild((data as HubState).upgrade);
          setSt(data as HubState);
          break;
        case "upgrade":
          seeBuild(data as UpgradeStatus);
          setSt((s) => (s ? { ...s, upgrade: data as UpgradeStatus } : s));
          break;
        case "sessions": {
          const list = data as Session[];
          // warn once when a conversation's context crosses 85%
          for (const x of list) {
            const pct = x.context?.pct ?? 0;
            if (pct >= 85 && !ctxAlerted.current[x.name]) {
              ctxAlerted.current[x.name] = true;
              void notify("⚠️ 上下文快满了", `${x.name} 已用 ${Math.round(pct)}%，建议 /compact`);
            } else if (pct < 70) ctxAlerted.current[x.name] = false;
          }
          setSt((s) => (s ? { ...s, sessions: list } : s));
          break;
        }
        case "poker":
          setSt((s) => (s ? { ...s, poker: data as PokerView } : s));
          break;
        case "mahjong":
          setSt((s) => (s ? { ...s, mahjong: data as MahjongView } : s));
          break;
        case "pet":
          setSt((s) => (s ? { ...s, pet: data as PetState } : s));
          break;
        case "tasks":
          setSt((s) => (s ? { ...s, tasks: data as Task[] } : s));
          break;
        case "limits":
          setSt((s) => (s ? { ...s, limits: data as LimitState } : s));
          break;
        case "previews":
          setSt((s) => (s ? { ...s, previews: data as Preview[] } : s));
          break;
        case "limitAlert": {
          // the server pushes it to phones when nobody is looking; here it is said once by this page
          const { title, body } = data as { title: string; body: string };
          chime("ask");
          void notify(title, body);
          toast(`${title}，${body}`, true);
          break;
        }
        case "status": {
          const { name, from, to } = data as { name: string; from: string; to: string };
          const looking = document.visibilityState === "visible" && document.hasFocus() && viewRef.current.tab === "chat" && viewRef.current.active === name;
          if (from === "working" && to === "idle") {
            chime("done");
            if (!looking) void notify("✅ Claude 完成了", name);
          } else if (to === "waiting") {
            chime("ask");
            if (!looking) void notify("❓ Claude 需要你确认", name);
          } else if (to === "error") {
            chime("ask");
            if (!looking) void notify("❌ Claude 出错了", name);
          }
          break;
        }
      }
    }, setOnline);
    retryEvents.current = ev.retry;
    return ev.close;
  }, [auth]);

  // a tapped notification opens its session (?s=… on launch, or a message
  // from the service worker when the app is already open)
  useEffect(() => {
    if (!st) return;
    const want = new URLSearchParams(location.search).get("s");
    if (want && st.sessions.some((x) => x.name === want)) {
      open(want);
      history.replaceState(null, "", "/");
    }
    const onMsg = (e: MessageEvent) => {
      const name = (e.data as { open?: string })?.open;
      if (name) open(name);
    };
    navigator.serviceWorker?.addEventListener("message", onMsg);
    return () => navigator.serviceWorker?.removeEventListener("message", onMsg);
  }, [!!st]);

  // drop terminals for sessions that no longer exist
  useEffect(() => {
    if (!st) return;
    // A session just created or renamed may be missing from a list that was
    // sent a moment earlier: keep it for a few seconds.
    const names = new Set(st.sessions.map((s) => s.name));
    const f = fresh.current;
    if (f && Date.now() - f.at < 10000) names.add(f.name);
    setOpened((o) => o.filter((n) => names.has(n)));
    // functional: a rename answered in the same moment has already set the
    // new name, which this render's `active` doesn't know yet
    setActive((a) => (a && !names.has(a) ? null : a));
  }, [st?.sessions]);

  // The docked terminal shows the current session, or the one that needs
  // you most, without having to open it in the 对话 tab first.
  const dockWanted = wide && dock && tab !== "chat";
  const dockName = !st ? null : active && st.sessions.some((s) => s.name === active) ? active : (groupSessions(st.sessions, st.tasks)[0]?.list[0]?.name ?? null);
  useEffect(() => {
    if (!dockWanted || !dockName) return;
    if (active !== dockName) setActive(dockName);
    setOpened((o) => (o.includes(dockName) ? o : [...o.slice(-7), dockName]));
  }, [dockWanted, dockName]); // eslint-disable-line react-hooks/exhaustive-deps

  // Unread ends when the session's terminal is in front of the user: shown in
  // 对话 or docked, with the page visible and focused (a window left open
  // behind another app is not being read). Asked only while it is unread, and
  // again when a turn finishes while you are looking at it.
  const [pageVisible, setPageVisible] = useState(() => document.visibilityState === "visible" && document.hasFocus());
  useEffect(() => {
    const on = () => setPageVisible(document.visibilityState === "visible" && document.hasFocus());
    document.addEventListener("visibilitychange", on);
    window.addEventListener("focus", on);
    window.addEventListener("blur", on);
    return () => {
      document.removeEventListener("visibilitychange", on);
      window.removeEventListener("focus", on);
      window.removeEventListener("blur", on);
    };
  }, []);
  const shownName = active && opened.includes(active) && (tab === "chat" || dockWanted) ? active : null;
  const shownUnread = !!shownName && !!st?.sessions.some((s) => s.name === shownName && s.unread);
  const seenAsked = useRef(new Set<string>());
  useEffect(() => {
    if (!shownName || !shownUnread || !pageVisible || seenAsked.current.has(shownName)) return;
    const n = shownName;
    seenAsked.current.add(n);
    api(`/api/sessions/${encodeURIComponent(n)}/seen`, {})
      .catch(() => {})
      .finally(() => seenAsked.current.delete(n));
  }, [shownName, shownUnread, pageVisible]);

  const open = (name: string) => {
    fresh.current = { name, at: Date.now() };
    setRecent((r) => [name, ...r.filter((x) => x !== name)].slice(0, 30));
    setOpened((o) => (o.includes(name) ? o : [...o.slice(-7), name]));
    setActive(name);
    setTab("chat");
    setDrawer(false);
  };

  // 用量 → 版本与更新
  const showUpgrade = () => {
    setTab("usage");
    setDrawer(false);
    let n = 0;
    const find = () => {
      const el = document.getElementById("upgrade");
      if (el) el.scrollIntoView({ block: "start", behavior: "smooth" });
      else if (++n < 30) setTimeout(find, 100);
    };
    setTimeout(find, 50);
  };

  const toggleTheme = () => {
    const t = theme === "light" ? "dark" : "light";
    applyThemeChoice(t);
    setThemeState(t);
  };
  const fontStep = (n: number) => {
    const px = stepFontSize(n);
    toast(`终端字号 ${px}px`);
  };

  // keyboard: ⌘K palette, ⌘B sidebar, ⌘1–9 sessions, ⌘= ⌘- ⌘0 terminal font.
  // Captured before the terminal sees them. On other systems Ctrl+K and
  // Ctrl+B stay with the terminal (they edit Claude's input line), so the
  // palette is Ctrl+Shift+K and the sidebar Ctrl+Shift+B there.
  useEffect(() => {
    if (!st) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.altKey) return;
      // ⌘1–9 / Ctrl+1–9 on any system, as before
      if ((e.metaKey || e.ctrlKey) && !e.shiftKey && /^[1-9]$/.test(e.key)) {
        const s = groupSessions(st.sessions, st.tasks).flatMap((g) => g.list)[Number(e.key) - 1];
        if (!s) return;
        e.preventDefault();
        open(s.name);
        return;
      }
      const mod = isMac ? e.metaKey && !e.ctrlKey : e.ctrlKey && !e.metaKey;
      if (!mod) return;
      const k = e.key.toLowerCase();
      const shiftOk = isMac ? !e.shiftKey : e.shiftKey;
      if (k === "k" && shiftOk) {
        e.preventDefault();
        e.stopPropagation();
        setPal((p) => !p);
      } else if (k === "b" && shiftOk) {
        e.preventDefault();
        e.stopPropagation();
        setSideHidden((h) => !h);
      } else if ((e.key === "=" || e.key === "+" || e.key === "-" || e.key === "0") && (viewRef.current.tab === "chat" || dockWanted)) {
        e.preventDefault();
        e.stopPropagation();
        fontStep(e.key === "-" ? -1 : e.key === "0" ? 0 : 1);
      }
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  });

  // the window title says when a session needs you (seen in the Dock, tabs)
  const waitingNames = st ? st.sessions.filter((s) => s.claude && s.status === "waiting").map((s) => s.name) : [];
  const unreadNames = st ? st.sessions.filter((s) => s.claude && s.unread).map((s) => s.name) : [];
  useEffect(() => {
    const w = waitingNames.length;
    const u = unreadNames.length;
    document.title = w ? `(${w}) 等你确认${u ? ` · ${u} 未读` : ""} · Claude Hub` : u ? `(${u}) 未读 · Claude Hub` : "Claude Hub";
  }, [waitingNames.join("\n"), unreadNames.join("\n")]);

  const paletteItems = useMemo<PaletteItem[]>(() => {
    if (!st || !pal) return [];
    const items: PaletteItem[] = [];
    const ordered = groupSessions(st.sessions, st.tasks).flatMap((g) => g.list);
    const keyOf = new Map(ordered.map((s, i) => [s.name, i + 1]));
    // the ones that need you first, then the unread ones, then most recently used
    const urgent = (s: Session) => (s.status === "waiting" || s.status === "error" ? 0 : s.claude && s.unread ? 1 : 2);
    const rec = (n: string) => {
      const i = recent.indexOf(n);
      return i < 0 ? 999 : i;
    };
    const up = st.upgrade;
    if (up?.new && up.job?.state !== "running") {
      items.push({
        id: "upgrade",
        group: "更新",
        icon: "⬆️",
        label: up.behind > 0 ? `有 ${up.behind} 个新提交，去升级` : "源码已更新，去重新部署",
        sub: `当前 ${up.version}${up.tag ? ` · 最新标签 ${up.tag}` : ""}`,
        run: showUpgrade,
      });
    }
    const sessions = [...st.sessions].sort((a, b) => urgent(a) - urgent(b) || rec(a.name) - rec(b.name) || Number(!a.claude) - Number(!b.claude) || b.created - a.created);
    for (const s of sessions) {
      const k = keyOf.get(s.name);
      const dir = s.path.split("/").filter(Boolean).pop() || s.path;
      items.push({
        id: "s:" + s.name,
        group: "会话",
        icon: !s.claude ? "▫️" : s.status === "waiting" ? "❓" : s.status === "error" ? "❌" : s.status === "working" ? "⚙️" : s.unread ? "🔵" : "💬",
        label: s.name,
        sub: [s.claude ? statusWord[s.status] : s.command, s.claude && s.unread ? "未读" : "", s.summary?.title, "📁 " + dir].filter(Boolean).join(" · "),
        hint: k && k <= 9 ? `${MOD}${k}` : undefined,
        run: () => open(s.name),
      });
    }
    items.push({ id: "new", group: "新建", icon: "＋", label: "新对话", sub: "选目录、新开一个 Claude", run: () => setNewOpen({}) });
    for (const d of st.dirs.slice(0, 12)) {
      items.push({ id: "new:" + d, group: "新建", icon: "📁", label: `在 ${d.split("/").filter(Boolean).pop() || d} 里新开对话`, sub: d, run: () => setNewOpen({ dir: d }) });
    }
    const projects: string[] = [];
    for (const d of [...st.sessions.filter((x) => x.claude).map((x) => sessionProject(x, liveTasks(st.tasks))), ...st.dirs.map(projectOf)]) if (!projects.includes(d)) projects.push(d);
    for (const d of projects.slice(0, 12)) {
      items.push({
        id: "task:" + d,
        group: "派任务",
        icon: "🧩",
        label: `给 ${d.split("/").filter(Boolean).pop() || d} 派任务`,
        sub: `${d} · 一段一个需求，各开一个 Claude`,
        run: () => {
          setTab("board");
          setDrawer(false);
          setCompose({ dir: d, n: Date.now() });
        },
      });
    }
    (Object.keys(TAB_NAMES) as Tab[]).forEach((t) => items.push({ id: "tab:" + t, group: "页面", icon: { board: "🗂️", chat: "💬", poker: "🃏", mahjong: "🀄", pet: "🐾", usage: "📊" }[t], label: `打开${t === "pet" ? st.pet.name : TAB_NAMES[t]}`, run: () => setTab(t) }));
    items.push(
      { id: "theme", group: "设置", icon: theme === "light" ? "🌙" : "☀️", label: theme === "light" ? "换成深色" : "换成浅色（纸张）", run: toggleTheme },
      { id: "side", group: "设置", icon: "◧", label: sideHidden ? "显示会话列表" : "收起会话列表", sub: "终端更宽", hint: isMac ? "⌘B" : "Ctrl+Shift+B", run: () => setSideHidden((h) => !h) },
      { id: "font+", group: "设置", icon: "🔍", label: "终端字号放大", hint: `${MOD}=`, keep: true, run: () => fontStep(1) },
      { id: "font-", group: "设置", icon: "🔍", label: "终端字号缩小", hint: `${MOD}-`, keep: true, run: () => fontStep(-1) },
      { id: "font0", group: "设置", icon: "🔍", label: "终端字号还原", hint: `${MOD}0`, run: () => fontStep(0) },
    );
    if (wide) items.push({ id: "dock", group: "设置", icon: "▥", label: dock ? "玩的时候不显示右侧终端" : "玩的时候在右侧显示终端", run: () => setDock((d) => !d) });
    items.push({ id: "reload", group: "设置", icon: "↻", label: "重新加载页面", run: () => location.reload() });
    if (up && !up.new) items.push({ id: "version", group: "设置", icon: "⬆️", label: "版本与检查更新", sub: `当前 ${up.version}`, run: showUpgrade });
    return items;
  }, [st, pal, recent, theme, sideHidden, wide, dock]); // eslint-disable-line react-hooks/exhaustive-deps

  if (auth === "need") return <Login onDone={() => setAuth("checking")} />;
  if (!st) return <div className="splash">{auth === "checking" ? "连接中…" : online ? "加载中…" : "连不上服务器，重试中…"}</div>;

  // the project of the session last looked at: where a new task most likely goes
  const lastSeen = recent.map((n) => st.sessions.find((x) => x.name === n && x.claude)).find(Boolean);
  const lastProject = lastSeen ? sessionProject(lastSeen, liveTasks(st.tasks)) : "";
  const anyWorking = st.sessions.some((s) => s.status === "working");
  const petSignals = { working: anyWorking, waiting: st.sessions.some((s) => s.status === "waiting"), error: st.sessions.some((s) => s.status === "error") };
  const docked = dockWanted && !!active && opened.includes(active);
  const five = live(st.limits?.fiveHour);
  const counts = {
    working: st.sessions.filter((s) => s.status === "working").length,
    waiting: st.sessions.filter((s) => s.status === "waiting").length,
    unread: unreadNames.length,
  };

  return (
    <div className={`app ${sideHidden ? "side-hidden" : ""}`}>
      {drawer && <div className="drawer-bg" onClick={() => setDrawer(false)} />}
      <aside className={`sidebar ${drawer ? "open" : ""}`}>
        <div className="brand">
          <img src="/icon.svg" alt="" />
          <span>Claude Hub</span>
          <span className={`online ${online ? "on" : ""}`} title={online ? "已连接" : "断开，重连中"} />
          <button className="icon side-btn desktop-only" title={`收起会话列表（${isMac ? "⌘B" : "Ctrl+Shift+B"}）`} onClick={() => setSideHidden(true)}>
            «
          </button>
        </div>
        <button className="pal-open" onClick={() => setPal(true)} title="搜会话、切换、操作">
          <span>🔍 搜索 / 跳转</span>
          <kbd>{isMac ? "⌘K" : "Ctrl+Shift+K"}</kbd>
        </button>
        <Sidebar
          sessions={st.sessions}
          tasks={st.tasks}
          hooks={st.hooks}
          onToast={toast}
          active={tab === "chat" ? active : null}
          onOpen={open}
          onNew={(dir) => {
            setDrawer(false);
            setNewOpen({ dir });
          }}
          onKill={async (n) => {
            try {
              await api(`/api/sessions/${encodeURIComponent(n)}`, {}, "DELETE");
            } catch (e) {
              toast((e as Error).message, true);
            }
          }}
          onRename={async (n, to) => {
            try {
              const r = await api<{ name: string }>(`/api/sessions/${encodeURIComponent(n)}/rename`, { name: to });
              fresh.current = { name: r.name, at: Date.now() };
              setOpened((o) => [...o.filter((x) => x !== n && x !== r.name), r.name]);
              if (active === n) setActive(r.name);
            } catch (e) {
              toast((e as Error).message, true);
            }
          }}
        />
        <MiniPet
          pet={st.pet}
          hats={st.hats}
          signals={petSignals}
          onClick={() => {
            setTab("pet");
            setDrawer(false);
          }}
        />
      </aside>

      <main className="main">
        {showOffline && (
          <div className="offline-bar">
            <span>⚠️ 与服务器断开了，正在重连…{auth === "checking" ? "（先显示上次的内容）" : ""}</span>
            <button onClick={() => retryEvents.current()}>立即重连</button>
          </div>
        )}
        {stale ? (
          <div className="upgrade-bar ok">
            <span>✅ 服务器已升级到 {stale}，这个页面还是旧的</span>
            <button onClick={() => location.reload()}>刷新页面</button>
          </div>
        ) : st.upgrade?.job?.state === "running" ? (
          <div className="upgrade-bar">
            <span>⏳ 正在升级 hub：页面会断开一会儿再自动连回，会话照常运行</span>
            {tab !== "usage" && <button onClick={showUpgrade}>查看</button>}
          </div>
        ) : st.upgrade?.job && !st.upgrade.job.seen ? (
          <div className={`upgrade-bar ${st.upgrade.job.state === "ok" ? "ok" : "failed"}`}>
            <span>{st.upgrade.job.state === "ok" ? `✅ ${st.upgrade.job.message}` : "❌ 升级失败"}</span>
            {tab !== "usage" && <button onClick={showUpgrade}>查看</button>}
          </div>
        ) : null}
        <nav className="tabs">
          {sideHidden && (
            <button className="side-show desktop-only" title={`显示会话列表（${isMac ? "⌘B" : "Ctrl+Shift+B"}）`} onClick={() => setSideHidden(false)}>
              »{counts.waiting > 0 && <span className="badge waiting">{counts.waiting}</span>}
            </button>
          )}
          <button className="menu-btn" onClick={() => setDrawer(true)} aria-label="会话列表">
            <i>☰</i>
            <span className="tl">会话</span>
            {counts.waiting > 0 && <span className="badge waiting">{counts.waiting}</span>}
          </button>
          <button className={tab === "board" ? "on" : ""} onClick={() => setTab("board")}>
            <i>🗂️</i>
            <span className="tl">总览</span>
            {counts.unread > 0 && <span className="badge unread">{counts.unread}</span>}
          </button>
          <button className={tab === "chat" ? "on" : ""} onClick={() => setTab("chat")}>
            <i>💬</i>
            <span className="tl">对话</span>
            {counts.working > 0 && <span className="badge working">{counts.working}</span>}
            {counts.waiting > 0 && <span className="badge waiting">{counts.waiting}</span>}
          </button>
          <button className={tab === "poker" ? "on" : ""} onClick={() => setTab("poker")}>
            <i>🃏</i>
            <span className="tl">德州</span>
            {st.poker.toAct === 0 && st.poker.street !== "showdown" && <span className="badge waiting">!</span>}
          </button>
          <button className={tab === "mahjong" ? "on" : ""} onClick={() => setTab("mahjong")}>
            <i>🀄</i>
            <span className="tl">麻将</span>
            {st.mahjong.options && <span className="badge waiting">!</span>}
          </button>
          <button className={tab === "pet" ? "on" : ""} onClick={() => setTab("pet")}>
            <i>🐾</i>
            <span className="tl">{st.pet.name}</span>
          </button>
          <button className={tab === "usage" ? "on" : ""} onClick={() => setTab("usage")}>
            <i>📊</i>
            <span className="tl">用量</span>
            {(st.upgrade?.new || (st.upgrade?.job && !st.upgrade.job.seen)) && <span className="up-dot" title="有新版本或升级结果" />}
          </button>
          <span className="spacer" />
          {five && (
            <button
              className={`limit-chip desktop-only ${five.pct >= LIMIT_WARN ? "warn" : ""}`}
              title={`5 小时额度已用 ${pctText(five.pct)}，${resetText(five.resetsAt)}（点开看用量）`}
              onClick={() => setTab("usage")}
            >
              5h {pctText(five.pct)}
            </button>
          )}
          {wide && tab !== "chat" && (
            <button className={`ghost dock-btn ${dock ? "on" : ""}`} title={dock ? "收起右侧终端" : "在右侧显示终端，边玩边看"} onClick={() => setDock(!dock)}>
              ▥
            </button>
          )}
          <button className="ghost theme-btn" title={theme === "light" ? "换成深色" : "换成浅色（纸张）"} onClick={toggleTheme}>
            {theme === "light" ? "🌙" : "☀️"}
          </button>
          <span className="chips" title="筹码：德州、麻将和宠物商店通用">
            🪙 {st.poker.stats.chips.toLocaleString()}
          </span>
        </nav>
        {tab !== "chat" && tab !== "board" && !docked && <LiveStrip sessions={st.sessions} onOpen={open} />}

        <div className={`content ${docked ? "with-dock" : ""}`}>
          <div className={`terms ${docked ? "docked" : ""}`} style={{ display: tab === "chat" || docked ? "flex" : "none" }}>
            {opened.map((n) => (
              <Terminal
                key={n}
                session={n}
                info={st.sessions.find((x) => x.name === n)}
                kids={childTasks(st.tasks, n)}
                onOpen={open}
                previews={st.previews ?? []}
                visible={(tab === "chat" || docked) && active === n}
                docked={docked}
                onToast={toast}
                onPalette={() => setPal(true)}
              />
            ))}
            {(!active || !opened.includes(active)) && (
              <div className="placeholder">
                <p className="desktop-only">从左边选一个会话，或者</p>
                <p className="phone-only">点下方「☰ 会话」选一个，或者</p>
                <button className="primary" onClick={() => setNewOpen({})}>
                  ＋ 新对话
                </button>
                <p className="muted small">图片：拖进终端、⌘V 粘贴截图，或点终端右上角 📎。Mac 截图默认存成桌面文件，用 ⌃⌘⇧4 截到剪贴板就能直接 ⌘V</p>
              </div>
            )}
          </div>
          <Suspense fallback={<div className="splash page-loading">加载中…</div>}>
            {tab === "board" && (
              <Board
                sessions={st.sessions}
                tasks={st.tasks ?? []}
                previews={st.previews ?? []}
                dirs={st.dirs}
                composeDir={compose.n ? compose.dir : lastProject}
                composeFocus={compose.n}
                onOpen={open}
                onNew={() => setNewOpen({})}
                onToast={toast}
              />
            )}
            {tab === "usage" && <Usage onToast={toast} limits={st.limits} hooks={st.hooks} onOpen={open} upgrade={st.upgrade} />}
            {tab === "poker" && <Poker v={st.poker} onToast={toast} />}
            {tab === "mahjong" && <Mahjong v={st.mahjong} onToast={toast} />}
          </Suspense>
          {tab === "pet" && <Pet pet={st.pet} foods={st.foods} hats={st.hats} chips={st.poker.stats.chips} signals={petSignals} onToast={toast} />}
        </div>
      </main>

      {newOpen && (
        <NewSession
          dirs={newOpen.dir ? [newOpen.dir, ...st.dirs.filter((d) => d !== newOpen.dir)] : st.dirs}
          onClose={() => setNewOpen(false)}
          onCreate={async (name, dir, opts) => {
            const r = await api<{ name: string }>("/api/sessions", { name, dir, ...opts });
            setNewOpen(false);
            open(r.name);
          }}
        />
      )}

      {pal && <Palette items={paletteItems} onClose={() => setPal(false)} />}

      <div className="toasts">
        {toasts.map((t) => (
          <div key={t.id} className={`toast ${t.err ? "err" : ""}`}>
            {t.msg}
          </div>
        ))}
      </div>
    </div>
  );
}
