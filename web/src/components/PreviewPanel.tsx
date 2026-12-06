import { useEffect, useRef, useState } from "react";
import { api } from "../api";
import { copyPreviewLink, openPreview } from "../preview";
import type { ListenPort, Preview } from "../types";

// 🌐 预览: open a dev server running in this session (say on 5173) in the
// browser, through a proxy of its own on another port.

type Props = {
  session: string;
  previews: Preview[];
  onClose: () => void;
  onToast: (msg: string, err?: boolean) => void;
};

export default function PreviewPanel({ session, previews, onClose, onToast }: Props) {
  const [ports, setPorts] = useState<ListenPort[] | null>(null);
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [link, setLink] = useState<string | null>(null);
  const box = useRef<HTMLDivElement>(null);
  const mine = previews.filter((p) => p.session === session);
  const other = previews.filter((p) => p.session !== session);

  const scan = () => {
    setPorts(null);
    api<{ ports: ListenPort[] }>(`/api/sessions/${encodeURIComponent(session)}/ports`).then(
      (r) => setPorts(r.ports),
      (e) => {
        setPorts([]);
        onToast((e as Error).message, true);
      },
    );
  };
  // asked when the panel opens, not on every poll
  useEffect(scan, [session]);

  useEffect(() => {
    const key = (e: globalThis.KeyboardEvent) => e.key === "Escape" && onClose();
    const click = (e: MouseEvent) => {
      if (box.current && !box.current.contains(e.target as Node) && !(e.target as Element).closest?.(".preview-toggle")) onClose();
    };
    document.addEventListener("keydown", key);
    document.addEventListener("mousedown", click);
    return () => {
      document.removeEventListener("keydown", key);
      document.removeEventListener("mousedown", click);
    };
  }, [onClose]);

  const start = async (port: number) => {
    if (!(port >= 1024 && port <= 65535)) {
      onToast("端口要在 1024–65535 之间", true);
      return;
    }
    setBusy(true);
    try {
      await api<Preview>("/api/previews", { session, port });
      setTyped("");
    } catch (e) {
      onToast(`开不了预览：${(e as Error).message}`, true);
    } finally {
      setBusy(false);
    }
  };

  const open = (p: Preview) => openPreview(p, onToast, setLink);
  const copy = (p: Preview) =>
    copyPreviewLink(p).then(
      ({ url, copied }) => {
        if (copied) {
          setLink(null);
          onToast("链接已复制，1 分钟内有效，只能打开一次");
        } else {
          setLink(url);
          onToast("复制不了：手动复制下面的链接（1 分钟内有效）", true);
        }
      },
      (e) => onToast(`拿不到链接：${(e as Error).message}`, true),
    );
  const close = (p: Preview) => api(`/api/previews/${p.port}`, {}, "DELETE").catch((e) => onToast((e as Error).message, true));

  const previewed = new Set(previews.map((p) => p.target));
  const row = (p: Preview) => (
    <div className="pv-row" key={p.port} data-port={p.target}>
      <span className="pv-port">:{p.target}</span>
      <span className="pv-via muted small" title={`经 ${p.origin} 转发`}>
        {p.session !== session ? `${p.session} · ` : ""}
        {p.origin.replace(/^http:\/\//, "")}
      </span>
      <span className="spacer" />
      <button className="primary pv-open" onClick={() => open(p)}>
        打开
      </button>
      <button className="ghost pv-copy" onClick={() => void copy(p)}>
        复制链接
      </button>
      <button className="ghost pv-close" onClick={() => void close(p)}>
        关闭
      </button>
    </div>
  );

  return (
    <div className="preview-panel" ref={box} role="dialog" aria-label="端口预览">
      <div className="pv-head">
        <b>🌐 预览</b>
        <span className="muted small">在浏览器里打开这个会话起的网页服务</span>
        <span className="spacer" />
        <button className="ghost pv-x" onClick={onClose} title="收起（Esc）">
          ✕
        </button>
      </div>
      {mine.length > 0 && <div className="pv-list">{mine.map(row)}</div>}
      <div className="pv-sub muted small">
        这个会话在监听的端口
        <button className="ghost pv-rescan" onClick={scan} title="重新查一遍">
          ↻
        </button>
      </div>
      <div className="pv-ports">
        {ports === null ? (
          <span className="muted small">查找中…</span>
        ) : ports.filter((x) => !previewed.has(x.port)).length === 0 ? (
          <span className="muted small">{ports.length ? "都已经在预览了" : "没找到：让 Claude 先把开发服务器跑起来，或在下面填端口"}</span>
        ) : (
          ports
            .filter((x) => !previewed.has(x.port))
            .map((x) => (
              <button key={x.port} className="pv-found" disabled={busy} onClick={() => void start(x.port)} title={`预览 127.0.0.1:${x.port}`}>
                :{x.port} <span className="muted small">{x.proc}</span>
              </button>
            ))
        )}
      </div>
      <form
        className="pv-form"
        onSubmit={(e) => {
          e.preventDefault();
          void start(Number(typed));
        }}
      >
        <input inputMode="numeric" pattern="[0-9]*" placeholder="端口，比如 5173" value={typed} onChange={(e) => setTyped(e.target.value.replace(/\D/g, "").slice(0, 5))} />
        <button className="ghost" disabled={busy || !typed}>
          预览
        </button>
      </form>
      {link && (
        <input
          className="pv-link"
          readOnly
          value={link}
          onFocus={(e) => e.target.select()}
          ref={(el) => el?.select()}
        />
      )}
      {other.length > 0 && (
        <>
          <div className="pv-sub muted small">其他会话的预览</div>
          <div className="pv-list">{other.map(row)}</div>
        </>
      )}
      <p className="pv-note muted small">
        预览只在你的 tailnet 里能打开，链接 1 分钟内有效、只能用一次。Mac 上开着 Clash 之类的系统代理时，浏览器要在代理里加绕过规则 <code>100.64.0.0/10,*.ts.net</code>，否则打不开。两小时没人访问、会话关闭或 hub 重启后会自动关掉。
      </p>
    </div>
  );
}
