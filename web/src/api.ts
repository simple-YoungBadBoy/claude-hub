import { liveSocket } from "./livesock";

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

/**
 * Uploads files with progress (0–1). Gives up when nothing moves for 30 s,
 * not after a fixed time: a big photo on a slow link may take minutes.
 */
export function upload(session: string, files: File[], onProgress?: (p: number) => void): Promise<string[]> {
  const fd = new FormData();
  for (const f of files) fd.append("file", f, f.name || "image.png");
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    let stall: number | undefined;
    const kick = () => {
      clearTimeout(stall);
      stall = window.setTimeout(() => xhr.abort(), 30000);
    };
    xhr.open("POST", `/api/upload/${encodeURIComponent(session)}`);
    xhr.setRequestHeader("X-Hub", "1");
    xhr.withCredentials = true;
    xhr.upload.onprogress = (e) => {
      kick();
      if (e.lengthComputable && e.total > 0) onProgress?.(e.loaded / e.total);
    };
    xhr.onabort = () => {
      clearTimeout(stall);
      reject(new Error("上传卡住了，网络可能断了，稍后再试"));
    };
    xhr.onerror = () => {
      clearTimeout(stall);
      reject(new Error("连不上服务器，稍后再试"));
    };
    xhr.onload = () => {
      clearTimeout(stall);
      const res = new Response(xhr.responseText, { status: xhr.status, headers: { "Content-Type": "application/json" } });
      result<{ paths: string[] }>(res, "/api/upload").then((r) => resolve(r.paths), reject);
    };
    kick();
    xhr.send(fd);
  });
}

export function wsURL(path: string) {
  return `${location.protocol === "https:" ? "wss" : "ws"}://${location.host}${path}`;
}

type Handler = (type: string, data: any) => void;

/** Keeps /ws/events open: reconnects at once on wake, notices a dead link. */
export function connectEvents(onMsg: Handler, onConn: (up: boolean) => void, onRtt?: (ms: number) => void) {
  // Tell the server someone is looking at this page, so it doesn't also
  // push the same event to the phone's lock screen.
  const looking = () => {
    if (document.visibilityState === "visible" && document.hasFocus()) sock.send("looking");
  };
  const sock = liveSocket({
    url: () => wsURL("/ws/events"),
    ping: "ping",
    isPong: (d) => d === '{"type":"pong"}',
    onOpen: () => looking(),
    onMessage: (e) => {
      try {
        const m = JSON.parse(e.data);
        onMsg(m.type, m.data);
      } catch {
        /* ignore */
      }
    },
    onState: onConn,
    onRtt,
    // a websocket can't tell why it was refused: after a few failures ask
    // over HTTP, which calls onUnauthorized if we were logged out
    onFail: (n) => {
      if (n % 3 === 0) api("/api/state").catch(() => {});
    },
  });
  const beat = window.setInterval(looking, 20000);
  window.addEventListener("focus", looking);
  document.addEventListener("visibilitychange", looking);
  return {
    retry: sock.retry,
    close: () => {
      clearInterval(beat);
      window.removeEventListener("focus", looking);
      document.removeEventListener("visibilitychange", looking);
      sock.close();
    },
  };
}
