import { api } from "./api";
import type { Preview } from "./types";

// A preview is a dev server on the server (say 127.0.0.1:5173) that the hub
// proxies on a port of its own. The page never sends the hub's login to it:
// it asks the hub for a one-time ticket and opens the preview's URL with it;
// the preview trades the ticket for a cookie of its own.

function copyNow(text: string): boolean {
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.style.cssText = "position:fixed;top:-1000px;opacity:0";
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand("copy");
  } catch {
    ok = false;
  }
  ta.remove();
  return ok;
}

const ticket = (p: Preview) => api<{ url: string }>(`/api/previews/${p.port}/ticket`, {}).then((r) => r.url);

/** In the Mac app (Tauri) a page can't open windows or the system browser. */
const inApp = () => !!window.__TAURI__;

/**
 * Copies a fresh ticket URL. The clipboard is claimed in the click itself
 * (Safari refuses a write after an await); copied is false when nothing could
 * copy it, and the caller shows the URL instead.
 */
export async function copyPreviewLink(p: Preview): Promise<{ url: string; copied: boolean }> {
  const url = ticket(p);
  if (navigator.clipboard && "ClipboardItem" in window) {
    try {
      await navigator.clipboard.write([new ClipboardItem({ "text/plain": url.then((u) => new Blob([u], { type: "text/plain" })) })]);
      return { url: await url, copied: true };
    } catch {
      /* try the older ways below */
    }
  }
  const u = await url;
  return { url: u, copied: copyNow(u) };
}

/**
 * Opens the preview in a new tab or window. The window is opened in the
 * click itself (browsers block one opened after an await) and pointed at the
 * ticket once the hub answers. Where no window can be opened (the Mac app)
 * the link is copied instead.
 */
export function openPreview(p: Preview, say: (msg: string, err?: boolean) => void, showLink?: (url: string) => void) {
  let w: Window | null = null;
  if (!inApp()) {
    try {
      w = window.open("", "_blank");
    } catch {
      w = null;
    }
  }
  if (!w) {
    copyPreviewLink(p).then(
      ({ url, copied }) => {
        if (copied) say(`${inApp() ? "Mac App 里开不了新窗口" : "浏览器没让开新窗口"}：链接已复制，1 分钟内粘贴到浏览器里打开`);
        else {
          showLink?.(url);
          say("复制不了：把下面的链接粘贴到浏览器里（1 分钟内有效）", true);
        }
      },
      (e) => say(`打不开预览：${(e as Error).message}`, true),
    );
    return;
  }
  try {
    w.opener = null; // the previewed page can't reach back into the hub's window
    w.document.title = "正在打开预览…";
  } catch {
    /* ignore */
  }
  ticket(p).then(
    (url) => {
      w!.location.href = url;
    },
    (e) => {
      w!.close();
      say(`打不开预览：${(e as Error).message}`, true);
    },
  );
}
