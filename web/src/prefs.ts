// Small per-device preferences, kept in browser storage.

export function loadPref<T>(key: string, fallback: T): T {
  try {
    const v = localStorage.getItem(key);
    return v === null ? fallback : (JSON.parse(v) as T);
  } catch {
    return fallback;
  }
}

export function savePref(key: string, v: unknown) {
  try {
    if (v === null || v === undefined) localStorage.removeItem(key);
    else localStorage.setItem(key, JSON.stringify(v));
  } catch {
    /* storage unavailable or full */
  }
}

// ---- terminal font size (⌘= / ⌘- / ⌘0) ----
export const FONT_DEFAULT = 13;
export const FONT_MIN = 9;
export const FONT_MAX = 24;
const FONT_KEY = "hub.fontSize";
const fontSubs = new Set<(px: number) => void>();

export function getFontSize(): number {
  const v = Number(loadPref(FONT_KEY, FONT_DEFAULT));
  return Number.isFinite(v) ? Math.min(FONT_MAX, Math.max(FONT_MIN, Math.round(v))) : FONT_DEFAULT;
}

/** Sets the size (clamped) and returns it; step < 0 / > 0 nudges, 0 resets. */
export function stepFontSize(step: number): number {
  const px = step === 0 ? FONT_DEFAULT : Math.min(FONT_MAX, Math.max(FONT_MIN, getFontSize() + step));
  savePref(FONT_KEY, px);
  fontSubs.forEach((f) => f(px));
  return px;
}

export function onFontSize(f: (px: number) => void) {
  fontSubs.add(f);
  return () => void fontSubs.delete(f);
}

// ---- unsent text in the input bar, per session ----
const DRAFT_KEY = "hub.draft.";

export function loadDraft(session: string): string {
  try {
    return localStorage.getItem(DRAFT_KEY + session) ?? "";
  } catch {
    return "";
  }
}

export function saveDraft(session: string, text: string) {
  try {
    if (text.trim()) localStorage.setItem(DRAFT_KEY + session, text);
    else localStorage.removeItem(DRAFT_KEY + session);
  } catch {
    /* storage unavailable */
  }
}
