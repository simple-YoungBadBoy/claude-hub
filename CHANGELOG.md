# Changelog

## Unreleased

- New 🗂️ 总览 page: every Claude session as a card with its status, title, last words and context. Answer a permission prompt or a question right on the card, or send a line, without opening the terminal (what you type there is the same draft as the terminal's input bar). A session that finished while you weren't looking is marked 未读 on its card, in the session list, in ⌘K and in the window title, on every device; opening it or 标为已读 clears it.

## v0.1.0 — 2026-12-05

- Faster and steadier as a remote client. The app opens instantly with the last session list while it connects (a bar says when the server can't be reached, with 立即重连). After the laptop wakes, the Wi-Fi changes or the window comes back to the front, terminals and the session list reconnect at once instead of waiting out a backoff, and a link that silently died is noticed within seconds (the terminal bar shows the round-trip time). The web bundle and bigger answers are gzipped and terminal output is compressed (the first load is about a third of the bytes); games, usage and the inspector load on first use.
- ⌘K (Ctrl+Shift+K elsewhere) opens a command palette: jump to any session by typing part of its name, title or folder (the ones waiting for you first, then the most recent), start a new conversation in a folder, switch pages, change theme. On the phone, tap the session name above the terminal.
- Text typed in the input bar but not sent is kept per session across switching, reloads and reconnects.
- ⌘= / ⌘- / ⌘0 change the terminal font size; ⌘B (Ctrl+Shift+B) hides the session list for a wider terminal. The terminal bar shows when Claude is working or waiting for you, and the window title counts sessions waiting for you.
- Big photos are shrunk to 2000 px on the device before they are sent (much faster from a phone; Claude scales them down anyway), and the 📎 button shows the upload progress.
- Fix: the ⌘K palette keeps the focus even when the terminal re-fits or an upload finishes right after it opens.
- Fix: an upload finishing no longer pulls the cursor back to the input bar while you're typing somewhere else.
- Fix: renaming a session sometimes closed its terminal (when the new session list and the rename's answer arrived at the same moment).

- ⌘V of a screenshot now sends it from anywhere on the page, not only with the cursor in the terminal or input bar. Pasting just an image file name (what a file copied in Finder gives) explains how to send it instead; tip: on the Mac, ⌃⌘⇧4 screenshots to the clipboard (or set ⌘⇧5 → Options → Save to Clipboard), then ⌘V.
- Fixes from a full code review. Sessions no longer stay "working" just because the phrase "esc to interrupt" is on screen (e.g. while Claude reads this project), and a permission prompt dismissed with Esc no longer stays "needs you". Picking several iPhone photos at once works (they were all named image.jpeg and clashed), and uploads older than 14 days are cleaned up. A server restart in the middle of a mahjong round or a poker hand gives the chips back instead of losing them; mahjong no longer awards 地胡 after one of your discards was won on, nor refunds transferred kong money twice. If you are logged out (token changed) the app shows the login screen instead of reconnecting forever. Also: terminals left open on a sleeping laptop are freed, lock-screen notifications arrive in order, your own hooks in `settings.json` keep all their fields, and the conversation panel keeps updating on a slow server.
- 🀄 Mahjong rebuilt the way dedicated mahjong apps play it. A square table: opponents' hands face down around a felt, each player's discards in rows in front of them, a compass showing whose turn it is and how many tiles are left. Rules: exchange three (换三张, random direction), void suit, robbing a kong (抢杠胡), kong-then-discard win with the kong money handed on (杠上炮 / 呼叫转移), a passed win blocks discard wins until your next draw (过手胡), 海底, 金钩钓, 将对, 清对, 清七对, 天胡 / 地胡, refunds of kong money for players not ready (退税), and the first winner deals next. Lifting a tile shows what it leaves you waiting on and how many are left (tiles marked 听); a settlement sheet lists every player's fan and every payment. Bots now play by tiles-from-ready and useful draws, lean towards one suit or seven pairs, and only pong or kong when it helps. Cap raised to 8 fan, each round holds 1000 chips.
- Closing a session from the sidebar works in the Mac app again: tap × and then 确认关闭 (the app silently cancelled the old confirmation dialog, so nothing was closed). Closing ends the session's tmux and its Claude process, freeing the memory. ⚡ /clear also asks for a second tap.
- Faster and easier to debug when Claude is busy: a burst of hook events triggers one status poll instead of many, slow transcript reads no longer block the session list or hook handling, and the 💬 conversation view only downloads the chat again when it changed (a failed refresh keeps what is shown). API errors are now written to the server log with status and latency, without the hook noise. Image uploads time out instead of hanging, and dead terminal or event connections are cleaned up.
- New 🀄 mahjong tab: Sichuan bloody-battle rules (void suit, pong and kong, play on after a win) against three bots, with spoken calls; each round holds 500 chips from the shared stack, so you never lose more than that.
- Poker has sound effects (deal, chips, check, fold, your turn, win/lose), synthesized in the browser, with a mute button on the table.
- 💬 conversation view: tap a tool call to see the start of its result (command output, error text); calls still running are marked, so a long subagent or command no longer looks stuck.
- The usage tab shows how loaded the server is: free memory, CPU load and how much memory each session's processes take; the new-session dialog tells you the memory left and warns when it is tight. Also fixes the usage tables being squashed on the phone.
- The inspector's ± changes tab also lists the branch's recent commits, marks the ones not pushed yet (and how far behind the upstream you are), and shows each commit's message and diff.
- New session lists the folder's earlier conversations (title, last reply, when): pick one to pick it up again (`--resume`), or fork it into a new conversation to try another approach.
- Input bar completion like Claude Code's own: type `@` to pick a file or folder of the session's project (respects .gitignore), `/` to pick a command, including your own custom commands and skills. ↑↓ to choose, Tab / Enter to take it; Enter on a command runs it.
- While playing poker or on the pet / usage tab, the terminal now docks on wide screens even if you haven't opened the session yet (it picks the one that needs you most). On narrow windows and the phone a slim strip shows what each Claude session is doing; tap it to jump to the terminal.
- 📖 查看 in the terminal bar opens a read-only side panel: the conversation as chat (Markdown rendered, tool calls folded), the git changes of the session's folder with a diff per file, and a file browser that renders Markdown. ⌘-click (or tap on the phone) a file path in the terminal to open it. It only reads inside the session's working folder.
- New look options: a light "paper" theme (☀️ / 🌙 in the top bar), sessions grouped by project folder with a ＋ to start another one there, sessions needing you sorted first, and how long each has been running.
- On wide screens the active terminal stays docked on the right while you play poker or check the pet / usage (▥ to hide it).
- Input bar ⚡: one tap for /compact, /clear, /model, /effort, /context, /usage, /resume, /init.
- ⌘1–9 (or Ctrl+1–9) jumps to a session.
- New session: "接着这个目录上次的对话" starts `claude --continue`.
- Fix: after renaming the open session the terminal no longer disappears.
- iPhone lock-screen notifications (Web Push): in the home-screen app opened over HTTPS, tap "🔔 开启锁屏通知" in the session list. You get "finished / needs you / error" with the session's title — not while you're looking at an open page. Payloads are end-to-end encrypted; only browser push services are allowed.
- Typing: an input bar is now on by default on Mac and phone — text appears instantly (no round trip to the server), the native IME works normally, Enter sends (Shift+Enter for a newline, Enter while picking IME candidates never sends), and with an empty bar ↑↓ / Tab / Enter go to Claude; Esc and Ctrl-C interrupt anytime. Toggle with "⌨ 输入栏".
- Sending is reliable: the server types the message, waits until it shows in Claude's input, then presses Enter; `/commands` still run, multi-line text keeps its newlines.
- Esc reacts at once: the hub lowers tmux's `escape-time` from the 500 ms default to 10 ms (runtime only, your own setting is respected; `-tmux-escape-time=-1` to opt out).
- Terminal upgraded to xterm.js 6.0 (fixes doubled characters with some IMEs).
- One-tap approval: when Claude asks for permission (or asks a numbered question), a card under the terminal shows the question, the command and the options — tap one instead of typing. Works with or without hooks.
- Session list shows what each conversation is about (Claude Code's own title) and, when idle, Claude's last words.
- ✎ text box: 🕘 recent messages to resend, a hint that the keyboard's dictation works, and no more iOS zoom when it gets focus.
- Fix (iPhone): with Sogou and other third-party keyboards, inserting text in the middle of the ✎ box after sending a message no longer deletes earlier characters.
- Fix (iPhone): Chinese input with third-party keyboards (Sogou, WeChat…) in the ✎ text box no longer gets wiped by background updates before it is committed.
- iPhone: the web UI is now an installable home-screen app (PWA) with a phone layout — bottom tab bar, session drawer, a key bar (Esc / Tab / ⇧Tab / arrows / Ctrl-C / ⇧⏎ / ⏎) and a text box for the phone keyboard. Works over `tailscale serve` HTTPS (websocket origin check accepts the proxied host); the hub skill now uses port 8443 so it doesn't clash with a web server already on 443.
- Fix: copying in Claude Code ("Copied to clipboard") now reaches the Mac/browser clipboard (OSC 52); if the browser refuses, a "点这里复制到本机" button appears.
- Fix: a new conversation shows in the sidebar immediately, even before `claude` has started; requests time out with a clear message instead of hanging.
- tmux sessions started directly on the server are always listed (under "其他 tmux 会话"), no checkbox needed.
- Lower memory risk: the hub caps open terminals, closes its `tmux attach` clients on restart, sets a Go memory limit, and starts a new tmux server in its own systemd scope instead of the hub's.
- New 📊 Usage tab: today's Claude Code tokens on the server (input / output / cache write / cache read, subagent share) by model and project, and the last 7 days.
- Fix: building from a fresh clone failed outside the maintainer's cloud (npm lockfiles pointed at a private mirror).
- Claude Code hooks (optional, `claude-hub hooks install`): exact status per session — thinking, running a tool, waiting for permission, error — instead of reading the screen; each conversation's context usage with a warning at 85%; the pet gets worried when a session waits for you. Without hooks everything falls back to screen reading.
- Fix: redeploying the server could kill every tmux session (including the Claude doing the deploy) when the hub had started the tmux server.
- Fix: the poker table could freeze when chips changed (e.g. a Claude task reward) while a bot was thinking.
- First public version: tmux session list / new / rename / close, xterm.js terminal, image upload pasted as Claude attachments, finish/ask notifications, Texas Hold'em vs 4 bots, pet that grows while Claude works.
- Mac app (Tauri) with a local forwarder so system proxies (Clash etc.) can't break it.
- Claude Code plugin `hub-for-claude-code` with an install/update/troubleshoot skill.
