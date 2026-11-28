export class Unauthorized extends Error {}

// Called when the server stops accepting our cookie (token changed, cookie
// cleared): the app goes back to the login screen instead of retrying forever.
let unauthorized: () => void = () => {};
export function onUnauthorized(f: () => void) {
  unauthorized = f;
}

async function result<T>(res: Response, path: string): Promise<T> {
  const data = await res.json().catch(() => ({}));
  const msg = (data as { error?: string }).error;
  if (res.status === 401) {
    if (path !== "/api/login") unauthorized();
    throw new Unauthorized(msg && msg !== "unauthorized" ? msg : "登录已失效，请重新输入口令");
  }
  if (!res.ok) throw new Error(msg || res.statusText);
  return data as T;
}

export async function api<T = unknown>(path: string, body?: unknown, method?: string): Promise<T> {
  const init: RequestInit = { method: method ?? (body === undefined ? "GET" : "POST"), credentials: "same-origin" };
  if (init.method !== "GET") {
    init.headers = { "X-Hub": "1", "Content-Type": "application/json" };
    init.body = JSON.stringify(body ?? {});
  }
  // never hang forever (e.g. the server restarting mid-request)
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), init.method === "GET" ? 60000 : 15000); // GET /api/usage may scan a while
  init.signal = ctl.signal;
  let res: Response;
  try {
    res = await fetch(path, init);
  } catch (e) {
    throw new Error(ctl.signal.aborted ? "请求超时，服务器可能正在重启，稍后再试" : `连不上服务器（${(e as Error).message}），稍后再试`);
  } finally {
    clearTimeout(timer);
  }
  return result<T>(res, path);
}

export async function upload(session: string, files: File[]): Promise<string[]> {
  const fd = new FormData();
  for (const f of files) fd.append("file", f, f.name || "image.png");
  // like api(): a stalled upload must end in an error, not hang forever
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), 60000);
  let res: Response;
  try {
    res = await fetch(`/api/upload/${encodeURIComponent(session)}`, {
      method: "POST",
      headers: { "X-Hub": "1" },
      body: fd,
      credentials: "same-origin",
      signal: ctl.signal,
    });
  } catch (e) {
    throw new Error(ctl.signal.aborted ? "上传超时，服务器可能正在重启，稍后再试" : `连不上服务器（${(e as Error).message}），稍后再试`);
  } finally {
    clearTimeout(timer);
  }
  return (await result<{ paths: string[] }>(res, "/api/upload")).paths;
}

export function wsURL(path: string) {
  return `${location.protocol === "https:" ? "wss" : "ws"}://${location.host}${path}`;
}

type Handler = (type: string, data: any) => void;

/** Keeps /ws/events open, reconnecting with backoff. */
export function connectEvents(onMsg: Handler, onConn: (up: boolean) => void) {
  let ws: WebSocket | null = null;
  let stopped = false;
  let delay = 500;
  let fails = 0;
  let timer: number | undefined;
  const open = () => {
    ws = new WebSocket(wsURL("/ws/events"));
    ws.onopen = () => {
      delay = 500;
      fails = 0;
      onConn(true);
      looking();
    };
    ws.onmessage = (e) => {
      try {
        const m = JSON.parse(e.data);
        onMsg(m.type, m.data);
      } catch {
        /* ignore */
      }
    };
    ws.onclose = () => {
      onConn(false);
      if (stopped) return;
      // a websocket can't tell why it was refused: after a few failures ask
      // over HTTP, which calls onUnauthorized if we were logged out
      if (++fails % 3 === 0) api("/api/state").catch(() => {});
      timer = window.setTimeout(open, delay);
      delay = Math.min(delay * 2, 8000);
    };
  };
  // Tell the server someone is looking at this page, so it doesn't also
  // push the same event to the phone's lock screen.
  const looking = () => {
    if (ws?.readyState === WebSocket.OPEN && document.visibilityState === "visible" && document.hasFocus()) ws.send("looking");
  };
  const beat = window.setInterval(looking, 20000);
  window.addEventListener("focus", looking);
  document.addEventListener("visibilitychange", looking);
  open();
  return () => {
    stopped = true;
    clearTimeout(timer);
    clearInterval(beat);
    window.removeEventListener("focus", looking);
    document.removeEventListener("visibilitychange", looking);
    ws?.close();
  };
}
