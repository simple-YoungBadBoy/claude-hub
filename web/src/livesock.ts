// A websocket that notices when it has silently died and comes straight back.
//
// After a laptop sleeps or the network changes, a socket can still look open
// while nothing gets through: typing does nothing until TCP gives up minutes
// later. So while the page is visible we ping now and then (and at once when
// the page wakes up, regains focus or the network returns); no answer within a
// few seconds means the link is dead and we reconnect immediately. Waking up
// also skips whatever backoff a failed reconnect was waiting out.

export type LiveSocketOpts = {
  url: () => string;
  binary?: boolean;
  ping: string; // what to send as a ping
  isPong: (data: unknown) => boolean; // answers to it (not passed to onMessage)
  onOpen?: (ws: WebSocket) => void;
  onMessage: (e: MessageEvent) => void;
  onState?: (up: boolean) => void;
  onRtt?: (ms: number) => void;
  /** false: don't connect yet (e.g. a hidden terminal); asked again in a second */
  canConnect?: () => boolean;
  /** called after each failed attempt with the failure count */
  onFail?: (fails: number) => void;
};

export const PING_EVERY = 15000;
export const PONG_WAIT = 5000;
const MIN_DELAY = 500;
const MAX_DELAY = 10000;

export type LiveSocket = { send: (data: string) => boolean; retry: () => void; close: () => void };

export function liveSocket(o: LiveSocketOpts): LiveSocket {
  let ws: WebSocket | null = null;
  let up = false;
  let stopped = false;
  let delay = MIN_DELAY;
  let fails = 0;
  let timer: number | undefined;
  let pingAt = 0; // when the unanswered ping went out (0: none)
  let pongTimer: number | undefined;

  const setUp = (v: boolean) => {
    if (up === v) return;
    up = v;
    o.onState?.(v);
  };

  const drop = () => {
    // forget the old socket entirely: its late events must not touch us
    clearTimeout(pongTimer);
    pingAt = 0;
    if (!ws) return;
    const old = ws;
    ws = null;
    old.onopen = old.onmessage = old.onclose = old.onerror = null;
    try {
      old.close();
    } catch {
      /* already closed */
    }
  };

  const schedule = (ms: number) => {
    clearTimeout(timer);
    timer = window.setTimeout(connect, ms);
  };

  function connect() {
    clearTimeout(timer);
    if (stopped) return;
    if (o.canConnect && !o.canConnect()) return schedule(1000);
    drop();
    const sock = new WebSocket(o.url());
    if (o.binary) sock.binaryType = "arraybuffer";
    ws = sock;
    sock.onopen = () => {
      delay = MIN_DELAY;
      fails = 0;
      setUp(true);
      o.onOpen?.(sock);
      ping(); // measure latency right away
    };
    sock.onmessage = (e) => {
      if (typeof e.data === "string" && pingAt && o.isPong(e.data)) {
        clearTimeout(pongTimer);
        o.onRtt?.(Math.round(performance.now() - pingAt));
        pingAt = 0;
        setUp(true); // an "offline" blip the socket survived
        return;
      }
      o.onMessage(e);
    };
    sock.onclose = () => {
      if (ws !== sock) return;
      drop();
      setUp(false);
      if (stopped) return;
      o.onFail?.(++fails);
      schedule(delay);
      delay = Math.min(delay * 2, MAX_DELAY);
    };
  }

  function ping() {
    if (!ws || ws.readyState !== WebSocket.OPEN || pingAt) return;
    pingAt = performance.now();
    try {
      ws.send(o.ping);
    } catch {
      /* closing; onclose follows */
    }
    pongTimer = window.setTimeout(() => {
      // no answer: the link is dead even if the socket says otherwise
      drop();
      setUp(false);
      delay = MIN_DELAY;
      connect();
    }, PONG_WAIT);
  }

  const visible = () => document.visibilityState === "visible";
  // the page came back (wake from sleep, tab shown, network back): check now
  const wake = () => {
    if (stopped || !visible()) return;
    if (ws && ws.readyState === WebSocket.OPEN) ping();
    else if (!ws || ws.readyState !== WebSocket.CONNECTING) {
      delay = MIN_DELAY;
      connect();
    }
  };
  const beat = window.setInterval(() => visible() && ping(), PING_EVERY);
  const offline = () => setUp(false);
  window.addEventListener("online", wake);
  window.addEventListener("offline", offline);
  window.addEventListener("focus", wake);
  window.addEventListener("pageshow", wake);
  document.addEventListener("visibilitychange", wake);
  connect();

  return {
    send(data) {
      if (!ws || ws.readyState !== WebSocket.OPEN) return false;
      ws.send(data);
      return true;
    },
    retry() {
      delay = MIN_DELAY;
      connect();
    },
    close() {
      stopped = true;
      clearTimeout(timer);
      clearInterval(beat);
      window.removeEventListener("online", wake);
      window.removeEventListener("offline", offline);
      window.removeEventListener("focus", wake);
      window.removeEventListener("pageshow", wake);
      document.removeEventListener("visibilitychange", wake);
      drop();
    },
  };
}
