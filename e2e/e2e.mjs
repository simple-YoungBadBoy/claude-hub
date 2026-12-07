// End-to-end test: starts the real server binary against a private tmux
// server and a fake `claude`, then drives the UI in headless Chromium.
//
//   node e2e/e2e.mjs            (expects bin/claude-hub to be built)
//   E2E_HEADED=1 node e2e/e2e.mjs
//
// Screenshots land in e2e/out/ — look at them when the UI changed.
import { spawn, spawnSync, execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, mkdirSync, writeFileSync, appendFileSync, existsSync, rmSync, readdirSync, realpathSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const bin = join(root, "bin", "claude-hub");
const out = join(root, "e2e", "out");
mkdirSync(out, { recursive: true });
if (!existsSync(bin)) throw new Error("build first: ./build.sh");

const data = mkdtempSync(join(tmpdir(), "claude-hub-e2e-"));
const socket = `claude-hub-e2e-${process.pid}`;
const port = 20000 + (process.pid % 20000);
const base = `http://127.0.0.1:${port}`;
// named `claude` so tmux reports it as the pane command, like the real thing
const fake = join(root, "e2e", "bin", "claude");

const tmux = (...args) => execFileSync("tmux", ["-L", socket, ...args], { encoding: "utf8" });
const screen = (name) => tmux("capture-pane", "-p", "-t", `=${name}:`);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

let step = "";
const t0 = Date.now();
function log(msg) {
  step = msg;
  console.log(`[${((Date.now() - t0) / 1000).toFixed(1)}s] ${msg}`);
}
function assert(cond, msg) {
  if (!cond) throw new Error(`assertion failed: ${msg}`);
}
async function until(fn, msg, timeout = 15000) {
  const end = Date.now() + timeout;
  let last;
  while (Date.now() < end) {
    try {
      last = await fn();
      if (last) return last;
    } catch (e) {
      last = e;
    }
    await sleep(200);
  }
  throw new Error(`timed out: ${msg} (last: ${last})`);
}

// a throwaway Claude config dir: hooks install must never touch the real one
const claudeConfig = mkdtempSync(join(tmpdir(), "claude-hub-e2e-config-"));
const env = {
  ...process.env,
  CLAUDE_CONFIG_DIR: claudeConfig,
  CLAUDE_HUB_URL: base,
  CLAUDE_HUB_DATA: data,
  CLAUDE_HUB_BIN: bin,
};
delete env.TMUX;

// 一键升级 must never act on this checkout: every server the e2e starts gets
// -upgrade-repo pointing at a throwaway clone (its path has a space and a
// quote), whose deploy/install.sh only leaves a marker, and the test runner.
const upRoot = join(data, "up");
const upGitEnv = { ...env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1", GIT_AUTHOR_NAME: "e2e", GIT_AUTHOR_EMAIL: "e2e@example.com", GIT_COMMITTER_NAME: "e2e", GIT_COMMITTER_EMAIL: "e2e@example.com" };
const ugit = (cwd, ...args) => execFileSync("git", args, { cwd, encoding: "utf8", env: upGitEnv }).trim();
const upOrigin = join(upRoot, "origin.git");
const upSeed = join(upRoot, "seed");
const upClone = join(upRoot, "hub clone's");
const upMarker = join(upRoot, "upgrade-marker");
const upGo = join(upRoot, "upgrade-go");
mkdirSync(join(upSeed, "deploy"), { recursive: true });
ugit(upRoot, "init", "-q", "--bare", "-b", "main", upOrigin);
ugit(upSeed, "init", "-q", "-b", "main");
// runs in the clone: marks that it ran, then waits (up to a minute) for the
// e2e to restart the hub as the "new build" before it ends
writeFileSync(
  join(upSeed, "deploy", "install.sh"),
  `#!/bin/sh
echo "fake install.sh: building in $(pwd)"
echo done > ../upgrade-marker
i=0
while [ ! -e ../upgrade-go ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done
echo "fake install.sh: done"
`,
  { mode: 0o755 },
);
ugit(upSeed, "add", ".");
ugit(upSeed, "commit", "-qm", "first");
ugit(upSeed, "push", "-q", upOrigin, "main");
ugit(upRoot, "clone", "-q", upOrigin, upClone);
let upCommit = ugit(upClone, "rev-parse", "HEAD"); // the "running build" the server pretends to be

let serverLog = "";
const startServer = () => {
  const upArgs = ["-upgrade-repo", upClone, "-upgrade-runner", "direct", "-upgrade-commit", upCommit];
  const p = spawn(bin, ["-addr", `127.0.0.1:${port}`, "-data", data, "-tmux-socket", socket, "-cmd", fake, "-mahjong-bot-ms", "40", "-task-git-ms", "700", "-usage-rescan-ms", "300", ...upArgs], {
    stdio: ["ignore", "pipe", "pipe"],
    env,
  });
  p.stdout.on("data", (d) => (serverLog += d));
  p.stderr.on("data", (d) => (serverLog += d));
  return p;
};
let server = startServer();

let browser;
let page;
try {
  log("server starts");
  await until(async () => (await fetch(`${base}/api/version`)).ok, "server up");
  const token = readFileSync(join(data, "token"), "utf8").trim();
  const api = async (path, body) => {
    const r = await fetch(base + path, {
      method: body ? "POST" : "GET",
      headers: { Authorization: `Bearer ${token}`, "X-Hub": "1", "Content-Type": "application/json" },
      body: body ? JSON.stringify(body) : undefined,
    });
    return r.json();
  };

  log("auth: API rejects requests without token / without X-Hub");
  assert((await fetch(`${base}/api/state`)).status === 401, "no token → 401");
  const noHeader = await fetch(`${base}/api/poker/start`, { method: "POST", headers: { Authorization: `Bearer ${token}` } });
  assert(noHeader.status === 403, "no X-Hub → 403");

  // E2E_CHROME: use an installed Chrome/Chromium instead of Playwright's download (CI)
  browser = await chromium.launch({ headless: !process.env.E2E_HEADED, executablePath: process.env.E2E_CHROME || undefined });
  page = await browser.newPage({ viewport: { width: 1280, height: 800 }, permissions: ["clipboard-read", "clipboard-write"] });
  const pageErrors = [];
  page.on("pageerror", (e) => pageErrors.push(String(e)));

  log("login");
  await page.goto(base);
  await page.fill("input[type=password]", "wrong");
  await page.click("button.primary");
  await page.waitForSelector(".error");
  await page.fill("input[type=password]", token);
  await page.click("button.primary");
  await page.waitForSelector(".new-btn");

  log("new conversation opens a tmux session running claude");
  await page.click(".new-btn");
  await page.fill(".modal input >> nth=0", "e2e 测试");
  await page.fill(".modal input >> nth=1", data);
  await page.click(".modal button.primary");
  const name = "cc-e2e-测试";
  await until(() => tmux("ls").includes(name), "tmux session created");
  await page.waitForSelector(`.session.active >> text=${name}`);
  await until(() => screen(name).includes("fake claude ready"), "fake claude started");
  await until(async () => (await page.locator(".conn-open").count()) > 0, "terminal websocket open");

  log("typing in the terminal reaches the session");
  await page.click(".term-box");
  await page.keyboard.type("hello hub");
  await page.keyboard.press("Enter");
  await until(() => screen(name).includes("got: hello hub"), "input echoed");

  log("input bar: Enter sends, an IME's Enter doesn't, Shift+Enter is a newline, slash commands stay typed");
  const bar = page.locator(".composer textarea");
  await bar.click();
  await page.keyboard.type("bar 你好");
  await bar.evaluate((el) => el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true }))); // choosing characters
  await page.keyboard.press("Enter");
  assert((await bar.inputValue()).startsWith("bar 你好"), "Enter during IME composition is the IME's");
  await bar.evaluate((el) => el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })));
  await page.waitForTimeout(150);
  await bar.fill("bar 你好");
  await page.keyboard.press("Enter");
  await until(() => screen(name).includes("got: bar 你好"), "input bar sent the line");
  assert((await bar.inputValue()) === "", "input bar cleared after send");
  await page.keyboard.type("/compact now");
  await page.keyboard.press("Enter");
  await until(() => screen(name).includes("got: /compact now"), "slash command typed, not pasted");
  await page.keyboard.type("first line");
  await page.keyboard.press("Shift+Enter");
  await page.keyboard.type("second line");
  assert((await bar.inputValue()) === "first line\nsecond line", "Shift+Enter adds a newline");
  await page.keyboard.press("Enter");
  await until(() => screen(name).includes("got: second line"), "multi-line message delivered");
  await page.click(".term-box");

  log("copy in Claude (tmux load-buffer -w → OSC 52) reaches the local clipboard");
  await page.keyboard.type("copy");
  await page.keyboard.press("Enter");
  await until(() => screen(name).includes("Copied to clipboard"), "fake claude copied");
  await page.waitForSelector('.toast:has-text("已复制"), .copy-later', { timeout: 10000 });
  if (await page.locator(".copy-later").count()) await page.click(".copy-later"); // browser refused the async write
  await until(async () => (await page.evaluate(() => navigator.clipboard.readText())) === "hub copy 复制测试", "clipboard has the copied text");
  await page.click(".term-box");

  log("a tmux session started on the server itself shows up under 其他 tmux 会话");
  tmux("new-session", "-d", "-s", "server-side", "-c", data, "sleep 300");
  await page.waitForSelector('.session-group:has-text("其他 tmux 会话（1）")');
  await page.waitForSelector('.session:has-text("server-side") .dot.other');
  tmux("kill-session", "-t", "=server-side");
  await page.waitForSelector(".session-group", { state: "detached" });

  log("image upload is pasted into the session");
  const png = Buffer.from(
    "89504e470d0a1a0a0000000d4948445200000001000000010806000000" + "1f15c4890000000d49444154789c6360f8cfc0f01f0005000201" + "e5274fd50000000049454e44ae426082",
    "hex",
  );
  // two photos with the same name at once, as the iPhone sends them
  await page.setInputFiles(".term-bar input[type=file]", [
    { name: "image.png", mimeType: "image/png", buffer: png },
    { name: "image.png", mimeType: "image/png", buffer: png },
  ]);
  await page.waitForSelector(".toast >> text=已插入");
  const uploads = join(data, "uploads", name);
  await until(() => screen(name).replace(/\s+/g, "").includes(uploads.replace(/\s+/g, "")), "upload path pasted");
  assert(readdirSync(uploads).length === 2, `both photos stored: ${readdirSync(uploads)}`);

  log("⌘V of a screenshot uploads it even with nothing focused; a bare file name explains why it can't");
  const pasteOnBody = (kind) =>
    page.evaluate(
      ([kind, hex]) => {
        document.activeElement?.blur?.();
        const dt = new DataTransfer();
        if (kind === "image") dt.items.add(new File([new Uint8Array(hex.match(/../g).map((h) => parseInt(h, 16)))], "image.png", { type: "image/png" }));
        else dt.setData("text/plain", "截屏2026-12-03 10.12.33.png");
        document.body.dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }));
      },
      [kind, png.toString("hex")],
    );
  await page.locator(".toast").first().waitFor({ state: "detached", timeout: 10000 }).catch(() => {});
  await pasteOnBody("image");
  await until(() => readdirSync(uploads).length === 3, "pasted screenshot stored");
  await pasteOnBody("name");
  await page.waitForSelector(".toast >> text=只有文件名");

  log("a big photo is shrunk to 2000px before it is uploaded");
  await page.evaluate(async () => {
    document.activeElement?.blur?.();
    const c = document.createElement("canvas");
    c.width = 3200;
    c.height = 1600;
    const g = c.getContext("2d");
    for (let i = 0; i < 6000; i++) {
      g.fillStyle = `hsl(${(i * 37) % 360} 70% ${30 + (i % 40)}%)`;
      g.fillRect((i * 53) % 3200, (i * 97) % 1600, 40, 30);
    }
    const blob = await new Promise((r) => c.toBlob(r, "image/jpeg", 0.98));
    if (blob.size < 400 * 1024) throw new Error(`test photo too small: ${blob.size}`);
    const dt = new DataTransfer();
    dt.items.add(new File([blob], "photo.jpg", { type: "image/jpeg" }));
    document.body.dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }));
  });
  await until(() => readdirSync(uploads).length === 4, "shrunk photo stored");
  await page.waitForSelector('.term-bar button:has-text("📎 图片")'); // upload finished
  const jpgWidth = (b) => {
    for (let i = 2; i < b.length - 9; ) {
      if (b[i] !== 0xff) return 0;
      const m = b[i + 1];
      if (m >= 0xc0 && m <= 0xc3) return [b.readUInt16BE(i + 7), b.readUInt16BE(i + 5)];
      i += 2 + b.readUInt16BE(i + 2);
    }
    return 0;
  };
  const photo = readdirSync(uploads).find((f) => f.endsWith(".jpg"));
  assert(photo, `photo stored as .jpg: ${readdirSync(uploads)}`);
  const dims = jpgWidth(readFileSync(join(uploads, photo)));
  assert(dims && dims[0] === 2000 && dims[1] === 1000, `photo shrunk to 2000×1000: ${dims}`);
  await bar.focus();
  await page.keyboard.press("Enter");

  log("remote speed: bundles and big answers are gzipped; the terminal shows its latency");
  const html = await (await fetch(base + "/")).text();
  const js = html.match(/\/assets\/index-[^"]+\.js/)[0];
  const jsRes = await fetch(base + js, { headers: { "Accept-Encoding": "gzip" } });
  assert(jsRes.headers.get("content-encoding") === "gzip", `bundle gzipped: ${jsRes.headers.get("content-encoding")}`);
  assert(/immutable/.test(jsRes.headers.get("cache-control")), "bundle cached for good");
  const etag = (await fetch(base + "/")).headers.get("etag");
  assert((await fetch(base + "/", { headers: { "If-None-Match": etag } })).status === 304, "index.html revalidates with 304");
  const stRes = await fetch(base + "/api/state", { headers: { Authorization: `Bearer ${token}`, "Accept-Encoding": "gzip" } });
  assert(stRes.headers.get("content-encoding") === "gzip", "state JSON gzipped");
  await page.waitForSelector(".term-bar .rtt", { timeout: 10000 });
  assert(/^\d+ms$/.test(await page.locator(".term-bar .rtt").first().innerText()), "latency in ms");

  const isMac = await page.evaluate(() => /Mac|iPhone|iPad/.test(navigator.platform));
  const mod = isMac ? "Meta" : "Control";
  log("⌘K palette: jump to a page, then back to a session by typing part of its name");
  await page.keyboard.press(isMac ? "Meta+k" : "Control+Shift+K");
  await page.waitForSelector(".pal-input:focus");
  await page.waitForSelector(`.pal-item.on:has-text("${name}")`); // sessions first
  await page.keyboard.type("用量");
  await page.waitForSelector('.pal-item.on:has-text("打开用量")');
  await page.keyboard.press("Enter");
  await page.waitForSelector(".pal", { state: "detached" });
  await page.waitForSelector(".tabs button.on:has-text('用量')");
  await page.click(".pal-open");
  await page.waitForSelector(".pal-input:focus");
  await page.keyboard.type("e2e测");
  await page.waitForSelector(`.pal-item.on:has-text("${name}")`);
  await page.screenshot({ path: join(out, "7-palette.png") });
  await page.keyboard.press("Enter");
  await page.waitForSelector(".tabs button.on:has-text('对话')");
  await page.waitForSelector(`.session.active >> text=${name}`);
  await page.keyboard.press(isMac ? "Meta+k" : "Control+Shift+K");
  await page.waitForSelector(".pal-input:focus");
  await page.keyboard.press("Escape");
  await page.waitForSelector(".pal", { state: "detached" });

  log("⌘= / ⌘0 size the terminal font; ⌘B hides and shows the session list");
  await page.click(".term-box");
  await page.keyboard.press(`${mod}+Equal`);
  await page.waitForSelector(".toast >> text=终端字号 14px");
  assert((await page.evaluate(() => localStorage.getItem("hub.fontSize"))) === "14", "font size kept");
  await page.keyboard.press(`${mod}+Digit0`);
  await until(async () => (await page.evaluate(() => localStorage.getItem("hub.fontSize"))) === "13", "font size reset");
  await page.keyboard.press(isMac ? "Meta+b" : "Control+Shift+B");
  await page.waitForSelector(".sidebar", { state: "hidden" });
  await page.click(".side-show");
  await page.waitForSelector(".sidebar", { state: "visible" });

  log("an unsent draft survives a reload");
  await bar.click();
  await page.keyboard.type("草稿 keep me");
  await page.reload();
  await page.waitForSelector(".composer textarea");
  await until(async () => (await page.locator(".composer textarea").inputValue()) === "草稿 keep me", "draft restored");
  await page.locator(".composer textarea").fill("");
  assert((await page.evaluate((n) => localStorage.getItem("hub.draft." + n), name)) === null, "emptied draft forgotten");
  await until(async () => (await page.locator(".conn-open").count()) > 0, "terminal back after reload");

  log("launch while the server can't be reached: last state shows at once, with a reconnect bar");
  await page.waitForTimeout(2500); // the state is saved 2 s after it changes
  const coldCtx = await browser.newContext({ viewport: { width: 1280, height: 800 }, storageState: await page.context().storageState() });
  const cold = await coldCtx.newPage();
  await cold.route("**/api/state", () => {}); // never answers
  await cold.routeWebSocket(/\/ws\//, () => {}); // nothing gets through
  await cold.goto(base);
  await cold.waitForSelector(`.session:has-text("${name}")`, { timeout: 5000 });
  await cold.waitForSelector(".offline-bar:has-text('正在重连')", { timeout: 5000 });
  await coldCtx.close();

  log("working → idle is detected, pet and chips react");
  const before = await api("/api/state");
  await page.keyboard.type("work");
  await page.keyboard.press("Enter");
  await page.waitForSelector(`.session:has-text("${name}") .dot.working`, { timeout: 10000 });
  await page.screenshot({ path: join(out, "1-working.png") });
  await page.waitForSelector(`.session:has-text("${name}") .dot.idle`, { timeout: 20000 });
  const after = await until(async () => {
    const s = await api("/api/state");
    return s.pet.tasksDone > before.pet.tasksDone && s;
  }, "pet counted the finished task");
  assert(after.poker.stats.chips === before.poker.stats.chips + 10, "task reward +10 chips");

  log("before hooks: the sidebar suggests installing them");
  await page.waitForSelector(".hooks-hint");

  log("hooks: activity, context bar, and hint goes away");
  await page.click(".term-box");
  await page.keyboard.type("hwork");
  await page.keyboard.press("Enter");
  await page.waitForSelector(`.session:has-text("${name}") .session-sub:has-text("运行 Bash")`, { timeout: 10000 });
  assert((await page.locator(".hooks-hint").count()) === 0, "hint hidden once hooks report");
  await page.waitForSelector(`.session:has-text("${name}") .dot.idle`, { timeout: 15000 });
  await page.waitForSelector(`.session:has-text("${name}") .ctx-high:has-text("85%")`, { timeout: 5000 });
  log("summary: AI title and Claude's last words in the sidebar");
  await page.waitForSelector(`.session:has-text("${name}") .session-title:has-text("假任务标题")`, { timeout: 5000 });
  await page.waitForSelector(`.session:has-text("${name}") .session-last:has-text("做完了：假回复")`);
  await page.screenshot({ path: join(out, "1b-hooks-context.png") });

  log("hooks: permission prompt → waiting, worried pet, then back to idle");
  await page.keyboard.type("hask");
  await page.keyboard.press("Enter");
  await page.waitForSelector(`.session:has-text("${name}") .dot.waiting`, { timeout: 10000 });
  await page.waitForSelector(`.session:has-text("${name}") .session-sub:has-text("等你确认：Bash")`);
  await page.waitForSelector(".mini-pet .mood-worried");
  assert((await page.title()).startsWith("(1) 等你确认"), `window title counts waiting sessions: ${await page.title()}`);
  await page.waitForSelector(".term-bar .status-pill.st-waiting");
  assert((await api("/api/state")).pet.message.includes("在等你确认"), "pet reacts to waiting");
  log("approval card: question, command, options; a tap sends the option's number");
  await page.waitForSelector('.prompt-card .prompt-q:has-text("Do you want to proceed?")', { timeout: 5000 });
  assert((await page.locator(".prompt-detail").innerText()).includes("touch hello.txt"), "card shows the command");
  await page.waitForSelector('.prompt-opts button:has-text("allow access to /tmp/x from this project")'); // wrapped label joined
  assert((await page.locator(".prompt-opts button").count()) === 3, "three options");
  await page.screenshot({ path: join(out, "1c-waiting.png") });
  await page.click('.prompt-opts button:has-text("No")');
  await page.waitForSelector(".prompt-card", { state: "detached", timeout: 5000 });
  await page.waitForSelector(`.session:has-text("${name}") .dot.idle`, { timeout: 10000 });
  assert(screen(name).includes("answered: 3"), "option number reached the session");

  log("总览: a card per session with title, last words and context; a permission prompt is answered on the card");
  const sessionPath = `/api/sessions/${encodeURIComponent(name)}`;
  const unreadOnServer = async () => (await api("/api/state")).sessions.find((x) => x.name === name)?.unread;
  await page.click('nav.tabs button:has-text("总览")');
  const card = page.locator(`.board-card[data-session="${name}"]`);
  await card.waitFor({ timeout: 10000 });
  await card.locator('.board-title:has-text("假任务标题")').waitFor();
  assert((await card.locator(".board-last").innerText()).includes("做完了：假回复"), "card shows Claude's last words");
  assert((await card.locator(".ctx-high").count()) === 1, "card shows the context bar");
  assert(!(await card.locator("textarea").evaluate((el) => el === document.activeElement)), "the card's input isn't focused by itself");
  // look away from the terminal: no dock beside the board
  if (await page.locator(".terms.docked").count()) await page.click(".dock-btn");
  await page.waitForSelector(".terms.docked", { state: "detached" });
  await api(`${sessionPath}/send`, { text: "hask" });
  await card.locator('.prompt-q:has-text("Do you want to proceed?")').waitFor({ timeout: 10000 });
  assert((await card.locator(".prompt-detail").innerText()).includes("touch hello.txt"), "card shows the command");
  assert((await card.locator(".prompt-opts button").count()) === 3, "three options on the card");
  assert(String((await api(`${sessionPath}/answer`, { key: "7" })).error).includes("问题已经变了"), "only an offered option is typed");
  const noHub = await fetch(`${base}${sessionPath}/answer`, { method: "POST", headers: { Authorization: `Bearer ${token}` }, body: '{"key":"1"}' });
  assert(noHub.status === 403, "answer needs X-Hub");
  await page.screenshot({ path: join(out, "8-board.png") });
  await card.locator(".prompt-opts button").first().click();
  await card.locator(".prompt-card").waitFor({ state: "detached", timeout: 5000 });
  await until(() => screen(name).includes("answered: 1"), "option picked on the card reached the session");
  await card.locator(".dot.idle").waitFor({ timeout: 10000 });
  await api(`${sessionPath}/seen`, {}); // the approval itself may have finished a turn: start from read

  log("总览: a reply typed on a card reaches the session; IME Enter doesn't send; the draft is the input bar's");
  const reply = card.locator(".board-reply textarea");
  await reply.click();
  await page.keyboard.type("board 回复");
  await reply.evaluate((el) => el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })));
  await page.keyboard.press("Enter");
  assert((await reply.inputValue()).startsWith("board 回复"), "Enter during IME composition is the IME's");
  await reply.evaluate((el) => el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })));
  await page.waitForTimeout(150);
  await reply.fill("board 回复");
  await page.keyboard.press("Enter");
  await until(() => screen(name).includes("got: board 回复"), "card reply reached the session");
  assert((await reply.inputValue()) === "", "card input cleared after send");
  await page.keyboard.type("看板");
  await page.keyboard.press("Shift+Enter");
  await page.keyboard.type("草稿");
  assert((await reply.inputValue()) === "看板\n草稿", "Shift+Enter adds a newline on the card");
  assert((await page.evaluate((n) => localStorage.getItem("hub.draft." + n), name)) === "看板\n草稿", "card draft kept per session");
  await page.locator(".board-head").click(); // leave the field without sending

  log("unread: a turn finished unseen shows on the card, in the list and the title; 标为已读 clears it");
  await api(`${sessionPath}/send`, { text: "hwork" });
  await card.locator(".dot.working").waitFor({ timeout: 10000 });
  await card.locator(".board-unread").waitFor({ timeout: 20000 });
  await page.waitForSelector(`.session:has-text("${name}") .unread-dot`);
  assert(await unreadOnServer(), "unread on the server");
  assert((await page.title()).startsWith("(1) 未读"), `window title counts unread sessions: ${await page.title()}`);
  await page.screenshot({ path: join(out, "8-board-unread.png") });
  await card.locator(".board-read").click();
  await card.locator(".board-unread").waitFor({ state: "detached", timeout: 5000 });
  await page.waitForSelector(`.session:has-text("${name}") .unread-dot`, { state: "detached" });
  assert(!(await unreadOnServer()), "marked read on the server");
  assert((await page.title()) === "Claude Hub", "title back to normal");

  log("background work: a turn that stops with a subagent running stays working until the final stop, and finishes once");
  const doneBefore = (await api("/api/state")).pet.tasksDone;
  await api(`${sessionPath}/send`, { text: "hbg" });
  await card.locator('.board-status:has-text("等后台任务：1 个子代理")').waitFor({ timeout: 10000 });
  for (let i = 0; i < 4; i++) { // past the Esc correction: no flapping to idle
    assert((await card.locator(".dot.working").count()) === 1, "working while the subagent runs");
    assert((await card.locator(".board-unread").count()) === 0, "not unread before the final stop");
    await page.waitForTimeout(2000);
  }
  await card.locator('.board-status:has-text("等后台任务")').waitFor({ timeout: 2000 });
  await page.screenshot({ path: join(out, "8-board-background.png") });
  await card.locator(".board-unread").waitFor({ timeout: 20000 });
  await card.locator(".dot.idle").waitFor({ timeout: 5000 });
  await page.waitForTimeout(2500);
  assert((await api("/api/state")).pet.tasksDone === doneBefore + 1, "one finished task, not one per stop");
  await card.locator(".board-read").click();
  await card.locator(".board-unread").waitFor({ state: "detached", timeout: 5000 });

  log("unread: opening the session from its card reads it; the card's draft is in the input bar");
  await api(`${sessionPath}/send`, { text: "hwork" });
  await card.locator(".dot.working").waitFor({ timeout: 10000 });
  await card.locator(".board-unread").waitFor({ timeout: 20000 });
  await page.keyboard.press(isMac ? "Meta+k" : "Control+Shift+K");
  await page.waitForSelector(`.pal-item.on:has-text("${name}") .pal-sub:has-text("未读")`); // unread first in ⌘K
  await page.keyboard.press("Escape");
  await page.waitForSelector(".pal", { state: "detached" });
  await card.locator(".board-card-head").click();
  await page.waitForSelector('nav.tabs button.on:has-text("对话")');
  await page.waitForSelector(`.session:has-text("${name}") .unread-dot`, { state: "detached", timeout: 5000 });
  await until(async () => !(await unreadOnServer()), "read on the server after opening");
  assert((await page.locator(".composer textarea").inputValue()) === "看板\n草稿", "draft typed on the card is in the input bar");
  await page.locator(".composer textarea").fill("");
  await page.waitForTimeout(100);
  assert((await page.evaluate((n) => localStorage.getItem("hub.draft." + n), name)) === null, "emptied draft forgotten");
  // the dock back on, as the game steps expect
  await page.click('nav.tabs button:has-text("总览")');
  await page.click(".dock-btn");
  await page.waitForSelector(".terms.docked");
  await page.waitForSelector(`.board-card[data-session="${name}"]`);
  await page.screenshot({ path: join(out, "8-board-dock.png") });
  await page.click('nav.tabs button:has-text("对话")');
  await page.click(".term-box");

  log("📖 查看 → 对话: the transcript as chat, Markdown rendered, tools collapsed");
  const rec = (o) => JSON.stringify(o) + "\n";
  appendFileSync(
    join(data, "fake-transcript.jsonl"),
    rec({ type: "user", message: { role: "user", content: "把 README 改一下" } }) +
      rec({ type: "assistant", message: { content: [{ type: "tool_use", id: "e1", name: "Edit", input: { file_path: join(data, "README.md") } }] } }) +
      rec({ type: "user", message: { content: [{ type: "tool_result", tool_use_id: "e1", content: "README.md 已更新：第 3 行" }] } }) +
      rec({ type: "assistant", message: { content: [{ type: "text", text: "<div align=\"center\">\n## 改好了\n- 加了 **一行**\n\n| 文件 | 行 |\n|---|---|\n| README.md | 2 |\n\n[x](javascript:alert(1))" }] } }),
  );
  await page.click(".insp-toggle");
  await page.waitForSelector('.chat-msg.user:has-text("把 README 改一下")', { timeout: 5000 });
  await page.waitForSelector('.chat-msg.assistant .md-h:has-text("改好了")');
  await page.waitForSelector('.chat-msg.assistant td:has-text("README.md")');
  await page.waitForSelector('.chat-msg.assistant strong:has-text("一行")');
  assert((await page.locator(".chat a").count()) === 0, "javascript: links are not clickable");
  assert(!(await page.locator(".chat").innerText()).includes("<div"), "HTML-only lines are hidden, never rendered");
  await page.waitForSelector('.chat-tools summary:has-text("1 个工具调用")');
  await page.click('.chat-tools summary:has-text("1 个工具调用")');
  await page.click('.chat-tool-head:has-text("Edit")');
  await page.waitForSelector('.chat-out:has-text("README.md 已更新：第 3 行")');
  await page.screenshot({ path: join(out, "1d-inspect-chat.png") });
  // polling an unchanged transcript costs no re-read or download
  const chatURL = `/api/sessions/${encodeURIComponent(name)}/chat`;
  // a new conversation has no transcript file until its first prompt: empty, not an error
  const pane = (await api("/api/state")).sessions.find((x) => x.name === name).paneId;
  const hook = (tr) => api("/api/hook", { pane, event: "SessionStart", session: "fresh-" + tr.length, transcript: tr });
  await hook(join(data, "not-written-yet.jsonl"));
  const fresh = await api(chatURL);
  assert(!fresh.error && fresh.messages.length === 0, "missing transcript → empty chat: " + JSON.stringify(fresh));
  await hook(join(data, "fake-transcript.jsonl"));
  const c1 = await api(chatURL);
  assert(c1.key && c1.messages.length > 0, "chat carries a version key");
  const c2 = await api(`${chatURL}?since=${encodeURIComponent(c1.key)}`);
  assert(c2.unchanged === true && !c2.messages, "unchanged transcript → no messages sent");
  appendFileSync(join(data, "fake-transcript.jsonl"), rec({ type: "user", message: { role: "user", content: "再看一眼" } }));
  const c3 = await api(`${chatURL}?since=${encodeURIComponent(c1.key)}`);
  assert(!c3.unchanged && c3.messages.some((m) => m.text === "再看一眼"), "changed transcript → full chat again");

  log("± 改动: git changes of the session's directory, diff per file");
  const git = (...a) => execFileSync("git", ["-C", data, "-c", "user.name=e2e", "-c", "user.email=e2e@x", ...a], { encoding: "utf8" });
  writeFileSync(join(data, ".gitignore"), "*\n!.gitignore\n!README.md\n!notes/\n!notes/*\n");
  writeFileSync(join(data, "README.md"), "# 说明\n\n第一行\n");
  git("init", "-q", "-b", "main");
  git("add", ".");
  git("commit", "-q", "-m", "init");
  writeFileSync(join(data, "README.md"), "# 说明\n\n第一行\n新的一行\n");
  mkdirSync(join(data, "notes"));
  writeFileSync(join(data, "notes", "todo.md"), "- [ ] 待办\n");
  await page.click('.insp-tabs button:has-text("改动")');
  await page.waitForSelector('.git-head:has-text("main")', { timeout: 5000 });
  await page.waitForSelector('.git-row:has-text("notes/todo.md") .git-st.add');
  await page.click('.git-row:has-text("README.md")');
  await page.waitForSelector('.diff .add:has-text("+新的一行")');
  await page.click('.commit-row:has-text("init")');
  await page.waitForSelector('.commits .diff .add:has-text("+第一行")');
  assert(await page.locator('.commits-head:has-text("没有上游分支")').count(), "no upstream: nothing marked unpushed");
  await page.screenshot({ path: join(out, "1e-inspect-git.png") });
  const badSha = await api(`/api/sessions/${encodeURIComponent(name)}/commit?sha=${encodeURIComponent("HEAD~1")}`);
  assert(badSha.error, "commit diff only for a hex commit id");

  log("± 改动 notes: tap diff lines, write notes, they survive a reload");
  const initShort = git("rev-parse", "--short", "HEAD").trim();
  writeFileSync(join(data, "README.md"), "# 说明\n\n新的一行\n"); // line 3: 第一行 removed, 新的一行 added
  await page.click('.git > .git-file .git-row:has-text("README.md")'); // close, then reopen for the new diff
  await page.click('.git > .git-file .git-row:has-text("README.md")');
  const fileDiff = page.locator(".git > .git-file .diff");
  await fileDiff.locator('.del:has-text("-第一行")').waitFor({ timeout: 5000 });
  await fileDiff.locator('.del:has-text("-第一行")').click();
  const noteBox = page.locator(".note.editing textarea");
  await noteBox.waitFor();
  assert((await page.locator(".note.editing .note-head").innerText()).includes("README.md:3（已删除的行）"), "a removed line takes the old file's number");
  await page.keyboard.type("为什么删掉？");
  await noteBox.evaluate((el) => el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })));
  await page.keyboard.press("Enter");
  assert(await noteBox.isVisible(), "Enter during IME composition does not save the note");
  await noteBox.evaluate((el) => el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })));
  await page.waitForTimeout(150);
  await noteBox.fill("为什么删掉？");
  await page.keyboard.press("Enter");
  await fileDiff.locator('.note .note-text:has-text("为什么删掉？")').waitFor();
  await fileDiff.locator('.add:has-text("+新的一行")').click();
  await page.keyboard.type("这里应该用 useMemo");
  await page.keyboard.press("Shift+Enter");
  await page.keyboard.type("第二行说明");
  await page.keyboard.press("Enter");
  await fileDiff.locator('.note:has-text("README.md:3") .note-text:has-text("第二行说明")').waitFor();
  assert((await fileDiff.locator(".add.noted .ln").innerText()) === "3", "the added line shows its new line number");
  // a note on the commit's diff names the commit
  const commitDiff = page.locator(".commits .diff");
  await commitDiff.locator('.add:has-text("+第一行")').click();
  await page.keyboard.type("提交里的这一行");
  await page.keyboard.press("Enter");
  await commitDiff.locator('.note:has-text("README.md:3") .note-text:has-text("提交里的这一行")').waitFor();
  await page.waitForSelector('.tray-head:has-text("3 条批注")');
  await page.reload();
  await until(async () => (await page.locator(".conn-open").count()) > 0, "terminal back after reload");
  await page.click(".insp-toggle");
  await page.click('.insp-tabs button:has-text("改动")');
  await page.waitForSelector('.tray-head:has-text("3 条批注")', { timeout: 5000 });
  await page.click('.tray-note:has-text("为什么删掉？")'); // opens that file's diff at the note
  await page.waitForSelector('.git > .git-file .diff .note .note-text:has-text("为什么删掉？")');
  await page.fill(".tray-summary", "整体看着不错");
  await page.locator(".insp-body").evaluate((el) => (el.scrollTop = 0)); // the tray is at the top
  await page.screenshot({ path: join(out, "1g-review-tray.png") });
  await page.click(".theme-btn");
  await page.waitForTimeout(300);
  await page.screenshot({ path: join(out, "6-light-review-tray.png") });
  await page.click(".theme-btn");

  log("± 改动 notes: not sent while Claude waits on a question");
  await api(`${sessionPath}/send`, { text: "hask" });
  await page.waitForSelector('.tray-why:has-text("等你回答")', { timeout: 10000 });
  assert(await page.locator('.tray button.primary:has-text("发给 Claude")').isDisabled(), "send disabled while waiting");
  await until(async () => !(await api(`${sessionPath}/answer`, { key: "3" })).error, "question answered");
  await until(() => screen(name).includes("answered: 3"), "answer reached the session");
  await page.waitForSelector(".tray-why", { state: "detached", timeout: 10000 });

  log("± 改动 notes: sent to Claude as one plain-text message, then cleared");
  await page.click('.tray button.primary:has-text("发给 Claude")');
  await page.waitForSelector('.toast:has-text("已把 3 条批注发给 Claude")', { timeout: 10000 });
  await page.waitForSelector(".tray", { state: "detached" });
  assert((await page.evaluate((n) => localStorage.getItem("hub.review." + n), name)) === null, "sent notes forgotten");
  const history = () => tmux("capture-pane", "-p", "-J", "-S", "-200", "-t", `=${name}:`);
  await until(() => history().includes("got: 整体：整体看着不错"), "summary reached the session");
  await until(() => history().includes("提交里的这一行"), "all notes reached the session");
  const sent = history();
  for (const want of [
    "got: 请按下面的批注修改（我在审阅改动时写的）：",
    "got: 1. README.md:3（已删除的行）",
    "got:    > 第一行",
    "got:    为什么删掉？",
    "got: 2. README.md:3",
    "got:    > 新的一行",
    "got:    这里应该用 useMemo",
    "got:    第二行说明",
    `got: 3. README.md:3（提交 ${initShort}）`,
  ]) {
    assert(sent.includes(want), `message has ${JSON.stringify(want)}`);
  }

  log("📁 文件: browse the directory, Markdown rendered, never outside it");
  await page.click('.insp-tabs button:has-text("文件")');
  await page.click('.dir-row:has-text("README.md")');
  await page.waitForSelector('.file-md .md-h:has-text("说明")');
  await page.click('.crumbs button:has-text("源码")');
  await page.waitForSelector('.file-text:has-text("新的一行")');
  await page.screenshot({ path: join(out, "1f-inspect-file.png") });
  const esc = await api(`/api/sessions/${encodeURIComponent(name)}/file?path=${encodeURIComponent("../../etc/passwd")}`);
  assert(esc.error && !esc.text, "file outside the session directory refused");
  const tok = await api(`/api/sessions/${encodeURIComponent(name)}/diff?path=${encodeURIComponent("--output=/tmp/x")}`);
  assert(tok.error, "diff only for files git reports");

  log("📁 文件: images preview, other files only download, nothing outside the folder");
  writeFileSync(join(data, "shot.png"), readFileSync(join(root, "web", "public", "icon-512.png")));
  writeFileSync(join(data, "logo.svg"), '<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><script>alert(1)</script></svg>\n');
  await page.click('.crumbs button:has-text("工作目录")');
  await page.click('.dir-row:has-text("shot.png")');
  await page.waitForSelector(".file-img img");
  await until(async () => (await page.locator(".file-img img").evaluate((el) => el.naturalWidth)) > 0, "image preview loaded");
  await page.waitForSelector('.file-img .file-meta:has-text("512 × 512")');
  assert(await page.locator('.crumbs a.btn[download]:has-text("下载")').count(), "a download button for the file");
  await page.screenshot({ path: join(out, "1h-inspect-image.png") });
  await page.click(".theme-btn");
  await page.waitForTimeout(300);
  await page.screenshot({ path: join(out, "6-light-inspect-image.png") });
  await page.click(".theme-btn");
  await page.click('.crumbs button:has-text("工作目录")');
  await page.click('.dir-row:has-text("logo.svg")');
  await page.waitForSelector('.file-text:has-text("<script>")'); // shown as source, never as a picture
  assert(!(await page.locator(".file img, .file svg, .file iframe").count()), "SVG not rendered");
  const svgHref = await page.locator('.crumbs a.btn[download]').getAttribute("href");
  const authed = { headers: { Authorization: `Bearer ${token}` } };
  const svgRes = await fetch(base + svgHref, authed);
  assert(svgRes.ok && svgRes.headers.get("content-type") === "application/octet-stream", "SVG served as bytes");
  assert(svgRes.headers.get("content-disposition").startsWith("attachment"), "SVG is a download");
  assert(svgRes.headers.get("content-security-policy").includes("sandbox") && svgRes.headers.get("x-content-type-options") === "nosniff", "SVG sandboxed, no sniffing");
  const rawURL = (p) => `${base}/api/sessions/${encodeURIComponent(name)}/raw?path=${encodeURIComponent(p)}`;
  const pngRes = await fetch(rawURL("shot.png"), authed);
  assert(pngRes.headers.get("content-type") === "image/png" && pngRes.headers.get("x-content-type-options") === "nosniff", "image served inline");
  assert((await fetch(rawURL("shot.png"))).status === 401, "raw needs the token");
  const outside = await fetch(rawURL("../../etc/passwd"), authed);
  assert(outside.status === 403 && !(await outside.text()).includes("root:"), "raw refuses paths outside the folder");
  await page.click(".insp-close");
  await page.waitForSelector(".inspector", { state: "detached" });

  log("input bar: @ completes files of the session's folder, / completes commands");
  mkdirSync(join(data, ".claude", "commands"), { recursive: true });
  writeFileSync(join(data, ".claude", "commands", "hello.md"), "---\ndescription: 打个招呼\n---\nsay hi\n");
  await page.click(".composer textarea");
  await page.keyboard.type("看看 @no");
  await page.waitForSelector('.sugg button.on:has-text("notes/")', { timeout: 5000 });
  await page.keyboard.press("Tab"); // a directory keeps completing inside it
  await page.waitForSelector('.sugg button.on:has-text("notes/todo.md")', { timeout: 5000 });
  await page.keyboard.press("Enter"); // on a file: inserts, doesn't send
  await page.waitForSelector(".sugg", { state: "detached" });
  assert((await page.inputValue(".composer textarea")) === "看看 @notes/todo.md ", "file path inserted");
  await page.fill(".composer textarea", "");
  await page.keyboard.type("/hel");
  await page.waitForSelector('.sugg button.on:has-text("/hello"):has-text("项目 · 打个招呼")', { timeout: 5000 });
  assert(await page.locator('.sugg button:has-text("/help")').count(), "built-in commands listed too");
  await page.keyboard.press("Enter"); // on a command: runs it
  await until(() => screen(name).includes("got: /hello"), "command sent");
  assert((await page.inputValue(".composer textarea")) === "", "composer cleared");

  log("hooks CLI: install/uninstall into the (temporary) Claude config");
  const hooksCli = (...a) => execFileSync(bin, ["hooks", ...a], { env, encoding: "utf8" });
  writeFileSync(join(claudeConfig, "settings.json"), JSON.stringify({ model: "opus", hooks: { Stop: [{ hooks: [{ type: "command", command: "say done" }] }] } }));
  hooksCli("install");
  assert(hooksCli("status").includes("11/11"), "all hook events installed");
  const installed = readFileSync(join(claudeConfig, "settings.json"), "utf8");
  assert(installed.includes("say done") && installed.includes('"model": "opus"'), "user settings kept");
  hooksCli("uninstall");
  const removed = readFileSync(join(claudeConfig, "settings.json"), "utf8");
  assert(!removed.includes(" hook\"") && removed.includes("say done"), "uninstall removes only ours");

  log("rename keeps the session");
  await page.dblclick(`.session-name >> text=${name}`);
  await page.fill(".session-main input", "renamed");
  await page.keyboard.press("Enter");
  await until(() => tmux("ls").includes("renamed:"), "renamed in tmux");
  await page.waitForSelector(".session >> text=renamed");

  log("sidebar: sessions grouped by project, ＋ opens a new session in that project");
  await page.waitForSelector(`.project-head:has-text("${basename(data)}")`);
  await page.click(`.project-head:has-text("${basename(data)}") button`);
  assert((await page.inputValue(".modal input >> nth=1")) === data, "project ＋ prefills its directory");
  await page.click('.modal button:has-text("取消")');

  log("input bar ⚡ quick commands are typed into Claude");
  await page.click('.composer button:has-text("⚡")');
  await page.click('.hist.quick button:has-text("/compact")');
  await until(() => screen("renamed").includes("got: /compact"), "quick command delivered");
  await page.click('.composer button:has-text("⚡")');
  await page.click('.hist.quick button:has-text("/clear")');
  await page.waitForSelector('.hist.quick button.armed:has-text("再点一次确认清空")');
  await sleep(300);
  assert(!screen("renamed").includes("got: /clear"), "/clear waits for a second tap");
  await page.click('.hist.quick button.armed');
  await until(() => screen("renamed").includes("got: /clear"), "/clear sent after confirming");

  log("two sessions in one directory each show their own conversation (Claude Code's per-process records)");
  const twinDir = join(data, "twins");
  mkdirSync(twinDir, { recursive: true });
  const twins = [];
  for (const t of ["甲的任务", "乙的任务"]) {
    const { name: n } = await api("/api/sessions", { name: "twin", dir: twinDir });
    await until(() => screen(n).includes("fake claude ready"), `${n} started`);
    await api(`/api/sessions/${encodeURIComponent(n)}/send`, { text: `rec ${t}` });
    await until(() => screen(n).includes("recorded"), `${n} recorded its conversation`);
    twins.push([n, t]);
  }
  await until(async () => {
    const st = (await api("/api/state")).sessions;
    return twins.every(([n, t]) => st.find((x) => x.name === n)?.summary?.title === t);
  }, "each twin shows its own title");
  for (const [n] of twins) tmux("kill-session", "-t", `=${n}`);

  log("new session can continue the directory's last conversation");
  const cont = await api("/api/sessions", { name: "cont", dir: data, continue: true });
  await until(() => tmux("list-panes", "-t", `=${cont.name}:`, "-F", "#{pane_start_command}").includes("--continue"), "started with --continue");
  tmux("kill-session", "-t", `=${cont.name}`);

  log("new session can pick up (or fork) one of the directory's earlier conversations");
  const pastId = "0e2e0e2e-1111-4222-8333-444455556666";
  const pastDir = join(claudeConfig, "projects", data.replace(/[^A-Za-z0-9-]/g, "-"));
  mkdirSync(pastDir, { recursive: true });
  writeFileSync(join(pastDir, `${pastId}.jsonl`), '{"type":"ai-title","aiTitle":"上次修的登录页"}\n{"type":"assistant","message":{"content":[{"type":"text","text":"登录页修好了"}]}}\n');
  await page.click(`.project-head:has-text("${basename(data)}") button`);
  await page.click('.past-row:has-text("上次修的登录页")');
  assert((await page.textContent(".past-row.on")).includes("登录页修好了"), "shows Claude's last words");
  await page.click('.past label.check input');
  await page.click('.modal button.primary:has-text("分叉")');
  await page.waitForSelector(".modal", { state: "detached" });
  const forked = (await api("/api/state")).sessions.find((s) => tmux("list-panes", "-t", `=${s.name}:`, "-F", "#{pane_start_command}").includes(`--resume ${pastId} --fork-session`));
  assert(forked, "started with --resume <id> --fork-session");
  tmux("kill-session", "-t", `=${forked.name}`);
  await page.waitForSelector(`.session-name >> text=${forked.name}`, { state: "detached", timeout: 8000 });
  await page.click(".session-name >> text=renamed");
  const bad = await api("/api/sessions", { dir: data, resume: "x; touch /tmp/pwned" });
  assert(!bad.name && bad.error, "only ids of the directory's transcripts are accepted");

  log("poker: play hands to showdown (terminal docked on the right)");
  await page.click('nav.tabs button:has-text("德州")');
  await page.waitForSelector(".terms.docked", { timeout: 5000 });
  assert(await page.locator(".terms.docked .term-box:visible").first().isVisible(), "active terminal stays visible beside the game");
  for (let hand = 0; hand < 3; hand++) {
    await page.click('.actions button.primary:has-text("开始"), .actions button.primary:has-text("下一手")');
    // bots "think" 0.7–1.6s per action, so a hand can take ~30s
    for (const end = Date.now() + 90000; Date.now() < end; ) {
      const v = (await api("/api/state")).poker;
      if (v.street === "showdown") break;
      if (v.toAct === 0 && v.legal) {
        // check when free, otherwise fold: never risks busting the stack
        const btn = v.legal.canCheck ? "过牌" : "弃牌";
        await page.click(`.actions button:has-text("${btn}")`);
      }
      await sleep(400);
    }
    const v = (await api("/api/state")).poker;
    assert(v.street === "showdown", `hand ${hand} finished`);
    const sum = v.players.reduce((a, p) => a + p.chips, 0);
    assert(sum > 0, "chips present");
  }
  await page.screenshot({ path: join(out, "2-poker.png") });
  const heard = await page.evaluate(() => window.__pokerSounds.join(","));
  for (const s of ["deal", "turn"]) assert(heard.includes(s), `poker plays ${s}: ${heard}`);
  assert(/win|lose/.test(heard), `a finished hand sounds: ${heard}`);
  await page.click(".sound-toggle");
  assert((await page.textContent(".sound-toggle")).includes("🔇"), "sound can be muted");
  assert((await page.evaluate(() => localStorage.getItem("pokerSound"))) === "off", "mute is remembered");
  await page.click(".sound-toggle");

  log("mahjong: swap three, void suit, ready hints, tap a tile twice to discard, settlement sheet");
  const mjChips = (await api("/api/state")).poker.stats.chips;
  await page.click('nav.tabs button:has-text("麻将")');
  await page.click('.actions button.primary:has-text("开始")');
  await page.waitForSelector(".mj-hand .tile.sel"); // the suggested three are picked
  assert((await api("/api/state")).poker.stats.chips === mjChips - 1000, "the stake is held during the round");
  assert((await page.locator(".mj-hand .tile.sel").count()) === 3, "three tiles picked for the swap");
  assert((await page.locator(".mj-seat .tile.back").count()) === 39, "opponents' hands are face down");
  await page.screenshot({ path: join(out, "2c-mahjong-swap.png") });
  await page.setViewportSize({ width: 1920, height: 1000 }); // room for the full table beside the docked terminal
  await page.waitForTimeout(200);
  await page.screenshot({ path: join(out, "2c-mahjong-wide.png") });
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.click('.actions button.primary:has-text("换出这三张")');
  await page.waitForSelector('.actions button:has-text("缺万")');
  const afterSwap = (await api("/api/state")).mahjong;
  assert(afterSwap.swapDir >= 1 && afterSwap.got.length === 3, "the swap direction and the three received tiles are shown");
  assert(await page.locator('.mj-status:has-text("换给了")').isVisible(), "the swap is announced");
  assert(!(await page.locator(".mj-seat .mj-que").count()), "bots' void suits stay hidden until you choose");
  await page.click('.actions button.primary:has-text("缺")'); // the suggested one
  await page.waitForSelector(".mj-seat .mj-que");
  await page.waitForSelector(".mj-compass .mj-dir.on");
  let tapped = false;
  let sawHint = false;
  for (const end = Date.now() + 120000; Date.now() < end; ) {
    const v = (await api("/api/state")).mahjong;
    if (v.phase === "end") break;
    const o = v.options;
    if (o?.pass) await api("/api/mahjong/act", { action: o.hu ? "hu" : "pass" });
    else if (o?.discard && o.hu) await api("/api/mahjong/act", { action: "hu" });
    else if (o?.discard) {
      const me = v.players[0];
      const all = [...me.hand, ...(v.drawn >= 0 ? [v.drawn] : [])];
      const q = o.mustQue ? all.find((t) => Math.floor(t / 9) === me.que) : undefined;
      const pick = q ?? (v.drawn >= 0 ? v.drawn : all[all.length - 1]);
      // my discard left the hand: a bot's pong takes it off my discard row
      // again, so count the tile in hand instead of the discards
      const held = (m, t) => [...(m.players[0].hand ?? []), ...(m.drawn >= 0 ? [m.drawn] : [])].filter((x) => x === t).length;
      const gone = (m, t) => m.phase === "end" || m.players[0].discards.length > me.discards.length || held(m, t) < held(v, t);
      if (v.hints?.length && !sawHint) {
        // a discard that leaves the hand ready is marked 听, and lifting it says what it waits on
        const h = v.hints[0];
        await page.waitForSelector(`.mj-hand .tile[data-tile="${h.tile}"] .tile-mark`, { timeout: 3000 });
        await page.locator(`.mj-hand .tile[data-tile="${h.tile}"]`).last().click();
        await page.waitForSelector('.mj-status:has-text("听：")', { timeout: 3000 });
        await page.locator(".mj-hand .tile.sel").click(); // discard it
        await until(async () => gone((await api("/api/state")).mahjong, h.tile), "the hinted discard lands");
        sawHint = tapped = true;
      } else if (!tapped) {
        const tile = page.locator(`.mj-hand .tile[data-tile="${pick}"]`).first();
        await tile.click();
        await page.waitForSelector(".mj-hand .tile.sel");
        assert(me.discards.length === (await api("/api/state")).mahjong.players[0].discards.length, "one tap only lifts the tile");
        // tap the lifted tile; if a state update dropped it back meanwhile (the
        // page can lag the API by one step), lift it again first
        let diag = "";
        await until(async () => {
          const m = (await api("/api/state")).mahjong;
          if (gone(m, pick)) return true;
          const lifted = page.locator(".mj-hand .tile.sel");
          const n = await lifted.count();
          const err = await (n ? lifted.first() : tile).click({ timeout: 2000 }).then(() => "", (e) => e.message.split("\n")[0]);
          // what the page shows vs. what the server says, for when this times out
          diag = JSON.stringify({
            pick, lifted: n, clickErr: err,
            page: await page.evaluate(() => ({
              hand: [...document.querySelectorAll(".mj-hand .tile")].map((t) => t.dataset.tile + (t.classList.contains("sel") ? "*" : "")).join(","),
              online: !!document.querySelector(".online.on"),
              toasts: [...document.querySelectorAll(".toast")].map((t) => t.textContent),
              tab: document.querySelector("nav.tabs .on")?.textContent,
            })),
            api: { turn: m.turn, drawn: m.drawn, options: m.options, hand: m.players[0].hand?.join(","), phase: m.phase },
          });
          await sleep(200);
          return false;
        }, "the second tap discards").catch((e) => {
          throw new Error(`${e.message}\n${diag}`);
        });
        tapped = true;
        await page.screenshot({ path: join(out, "2c-mahjong-play.png") });
      } else await api("/api/mahjong/act", { action: "discard", tile: pick });
    }
    await sleep(30);
  }
  const mv = (await api("/api/state")).mahjong;
  assert(mv.phase === "end" && tapped, "a round of mahjong finished");
  assert(mv.players.reduce((a, p) => a + p.net, 0) === 0, "what is won is what is lost");
  mv.players.forEach((p, i) => assert(mv.sheet[i].reduce((a, l) => a + l.amount, 0) === p.net, `${p.name}'s sheet adds up`));
  assert((await api("/api/state")).poker.stats.chips === mjChips + mv.players[0].net, "the result is settled into the shared chips");
  await page.waitForSelector(".mj-sheet h3:has-text(\"结算\")");
  assert((await page.locator(".mj-sheet-row").count()) === 4, "one settlement row per player");
  assert((await page.evaluate(() => window.__pokerSounds.join(","))).includes("clack"), "discards clack");
  await page.screenshot({ path: join(out, "2c-mahjong-sheet.png") });
  await page.click('.mj-sheet button:has-text("看牌桌")');
  await page.waitForSelector(".mj-result");
  await page.screenshot({ path: join(out, "2c-mahjong.png") });
  await page.click('nav.tabs button:has-text("德州")');

  log("dock without opening the session first (fresh page straight on 德州)");
  await page.evaluate(() => {
    localStorage.setItem("active", "null");
    localStorage.setItem("tab", JSON.stringify("poker"));
  });
  await page.reload();
  await page.waitForSelector(".terms.docked .term-box", { timeout: 10000 });
  assert(await page.locator(".terms.docked .term-box:visible").first().isVisible(), "the session that needs you most is docked");
  log("narrow window: a live strip instead of the dock, a tap opens the terminal");
  await page.setViewportSize({ width: 1000, height: 800 });
  await page.waitForSelector(".live-strip .live-item .live-name", { timeout: 5000 });
  assert(!(await page.locator(".terms.docked").count()), "no dock when narrow");
  await page.screenshot({ path: join(out, "2b-poker-strip.png") });
  await page.click(".live-strip .live-item");
  await page.waitForSelector('nav.tabs button.on:has-text("对话")');
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.click('nav.tabs button:has-text("德州")');

  log("⌘1 jumps to the first session; light theme");
  await page.keyboard.press("Meta+1");
  await page.waitForSelector('nav.tabs button.on:has-text("对话")');
  await page.click(".theme-btn");
  assert((await page.evaluate(() => document.documentElement.dataset.theme)) === "light", "light theme on");
  await page.waitForTimeout(300);
  await page.screenshot({ path: join(out, "6-light.png") });
  await page.click('nav.tabs button:has-text("德州")');
  await page.screenshot({ path: join(out, "6-light-poker.png") });
  await page.click('nav.tabs button:has-text("总览")');
  await page.waitForSelector(".board-card");
  await page.screenshot({ path: join(out, "6-light-board.png") });
  await page.click(".theme-btn");
  assert((await page.evaluate(() => document.documentElement.dataset.theme)) === "dark", "back to dark");

  log("usage: today's tokens from transcripts, duplicates counted once");
  {
    const dir = join(claudeConfig, "projects", "-tmp-e2e-proj");
    mkdirSync(dir, { recursive: true });
    const line = (id) =>
      JSON.stringify({
        type: "assistant", timestamp: new Date().toISOString(), requestId: `req_${id}`, cwd: "/tmp/e2e-proj",
        message: { id: `msg_${id}`, model: "claude-e2e", usage: { input_tokens: 1000, output_tokens: 2000, cache_read_input_tokens: 3000, cache_creation_input_tokens: 4000 } },
      }) + "\n";
    // the same response twice (one line per content block), plus another one
    writeFileSync(join(dir, "s.jsonl"), line("a") + line("a") + line("b"));
    await page.click('.tabs button:has-text("用量")');
    await page.waitForSelector('.usage-card.big b:has-text("20.0k")');
    await page.waitForSelector('.usage-table td:has-text("claude-e2e")');
    await page.waitForSelector('.usage-table td:has-text("/tmp/e2e-proj")');
    const u = await api("/api/usage");
    assert(u.today.messages === 2 && u.today.output === 4000, `usage de-duplicated: ${JSON.stringify(u.today)}`);
    assert(u.days.length === 7, "7-day series");
    await page.click('.seg button:has-text("输出")');
    await page.waitForSelector('.usage-day.today .usage-day-val:has-text("4.0k")');
    await page.waitForSelector('.server-load .sl-v:has-text("还剩")');
    const sys = await api("/api/system");
    assert(sys.available && sys.memTotal > 0 && sys.hubRss > 0, `server load read: ${JSON.stringify(sys).slice(0, 200)}`);
    assert(sys.sessions.some((x) => x.name === "renamed" && x.rss > 0 && x.procs > 0), "memory of each tmux session's processes");
    await page.waitForSelector('.sl-sessions td:has-text("renamed")');
    await page.screenshot({ path: join(out, "4-usage.png") });

    log("usage: 今天最费的对话 ranked by estimated cost, titled, linked to its running session");
    const resp = (id, model, u) =>
      JSON.stringify({ type: "assistant", timestamp: new Date().toISOString(), requestId: `req_${id}`, cwd: "/tmp/e2e-proj", message: { id: `msg_${id}`, model, usage: u } }) + "\n";
    // the transcript of the running session "renamed" (hooks named it): fewer tokens, but output
    writeFileSync(join(dir, "fake-transcript.jsonl"), '{"type":"ai-title","aiTitle":"贵的对话"}\n' + resp("big", "claude-e2e-big", { input_tokens: 0, output_tokens: 10000, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 }));
    // many more tokens, all cheap cache reads
    writeFileSync(join(dir, "cheap.jsonl"), '{"type":"ai-title","aiTitle":"读得多但便宜"}\n' + resp("cheap", "claude-e2e", { input_tokens: 0, output_tokens: 0, cache_read_input_tokens: 400000, cache_creation_input_tokens: 0 }));
    await until(async () => {
      await page.click('.usage-head button:has-text("刷新")');
      return (await page.locator(".conv-row").count()) === 3;
    }, "three conversations listed");
    const convTitles = await page.locator(".conv-row .conv-title").allTextContents();
    assert(convTitles.join("|") === "贵的对话|读得多但便宜|s", `ordered by estimated cost, not raw tokens: ${convTitles}`);
    await page.waitForSelector('.conv-row:first-child .conv-where:has-text("▸ renamed")');
    await page.waitForSelector('.conv-row:first-child .conv-kinds:has-text("输出 10.0k")');
    await page.waitForSelector('.conv-note:has-text("按估算费用排序")');
    const uc = await api("/api/usage");
    assert(uc.convs[0].session === "renamed" && uc.convs[0].share > 0.4 && uc.convs[1].session === undefined, `conversation shares: ${JSON.stringify(uc.convs)}`);
    await page.click('.conv-row:first-child button.conv-title');
    await page.waitForSelector('nav.tabs button.on:has-text("对话")');
    await page.waitForSelector(".session.active >> text=renamed");

    log("limits: before the status line is connected, the 额度 block says how");
    await page.click('nav.tabs button:has-text("用量")');
    await page.waitForSelector('.limits .limit-empty:has-text("hooks install")');
    assert(!(await page.locator(".limit-chip").count()), "no top-bar reading without data");

    log("limits: hooks install takes the status line over and chains the user's own");
    const theirs = { type: "command", command: `cat > '${join(data, "sl-stdin.json")}'; printf 'their line'`, padding: 1 };
    writeFileSync(join(claudeConfig, "settings.json"), JSON.stringify({ model: "opus", statusLine: theirs }, null, 2));
    const slInst = hooksCli("install");
    assert(slInst.includes("状态栏") && hooksCli("install").includes("状态栏"), `install mentions the status line: ${slInst}`);
    const slSettings = JSON.parse(readFileSync(join(claudeConfig, "settings.json"), "utf8"));
    assert(slSettings.statusLine.command === `${bin} statusline` && slSettings.statusLine.padding === 1 && slSettings.model === "opus", `ours in place: ${JSON.stringify(slSettings.statusLine)}`);
    assert(hooksCli("status").includes("状态栏：已接入") && hooksCli("status").includes("their line"), "status names the chained status line");
    await page.click('.usage-head button:has-text("刷新")'); // the page re-reads it with the usage
    await page.waitForSelector('.limits .limit-empty:has-text("已接入")', { timeout: 10000 });
    const now = Math.floor(Date.now() / 1000);
    const slPayload = (five) =>
      JSON.stringify({
        session_id: "fake-1", model: { id: "claude-opus-5-5", display_name: "Opus" },
        context_window: { total_input_tokens: 1000, context_window_size: 200000 },
        rate_limits: { five_hour: { used_percentage: five, resets_at: now + 2 * 3600 + 10 * 60 + 30 }, seven_day: { used_percentage: 23.5, resets_at: now + 4 * 86400 } },
      });
    const statusline = (input) => spawnSync(bin, ["statusline"], { env: { ...env, TMUX_PANE: "%0" }, input, encoding: "utf8", timeout: 5000 });
    const sl1 = statusline(slPayload(42));
    assert(sl1.status === 0 && sl1.stdout === "their line", `the user's status line passes through: ${JSON.stringify(sl1)}`);
    assert(readFileSync(join(data, "sl-stdin.json"), "utf8") === slPayload(42), "it got the same stdin");
    await page.waitForSelector('.limit-row:has-text("5 小时") .limit-pct:has-text("42%")');
    await page.waitForSelector('.limit-row:has-text("5 小时") .limit-reset:has-text("2 小时 10 分后重置")');
    await page.waitForSelector('.limit-row:has-text("每周") .limit-pct:has-text("24%")');
    await page.waitForSelector('.limit-note:has-text("更新于刚刚")');
    await page.waitForSelector('.limit-chip:has-text("5h 42%"):not(.warn)');
    assert((await api("/api/state")).limits.fiveHour.pct === 42, "limits in /api/state");
    await page.screenshot({ path: join(out, "4b-usage-limits.png") });
    // a session without rate limits (API key) changes nothing; past 80% the reading warns once
    assert(statusline(JSON.stringify({ session_id: "x" })).stdout === "their line", "no limits: still their line");
    statusline(slPayload(86));
    await page.waitForSelector(".limit-chip.warn:has-text('5h 86%')");
    await page.waitForSelector('.toast:has-text("5 小时额度已用 86%")');
    statusline(slPayload(87));
    await page.waitForTimeout(500);
    assert((await page.locator('.toast:has-text("5 小时额度已用")').count()) === 1, "one notice per threshold and window");
    await page.click(".theme-btn");
    await page.waitForTimeout(300);
    await page.screenshot({ path: join(out, "4b-usage-limits-light.png") });
    await page.click(".theme-btn");
    await page.click('nav.tabs button:has-text("德州")');
    await page.click(".limit-chip");
    await page.waitForSelector('nav.tabs button.on:has-text("用量")');

    log("limits: uninstall puts the user's status line back exactly");
    hooksCli("uninstall");
    const restored = JSON.parse(readFileSync(join(claudeConfig, "settings.json"), "utf8"));
    assert(JSON.stringify(restored.statusLine) === JSON.stringify(theirs) && restored.model === "opus" && !restored.hooks, `restored: ${JSON.stringify(restored)}`);
    await page.click('.usage-head button:has-text("刷新")');
    await page.waitForSelector('.limit-note:has-text("不再更新")', { timeout: 10000 });

    log("large context: a hint on the card and in the sidebar, one-tap /compact when idle");
    await api("/api/sessions/renamed/send", { text: "hbig" });
    await until(async () => (await api("/api/state")).sessions.find((x) => x.name === "renamed")?.context?.large, "context marked large");
    await page.click('nav.tabs button:has-text("总览")');
    const bigCard = page.locator('.board-card[data-session="renamed"]');
    await bigCard.locator('.ctx-hint:has-text("上下文 240k：每次请求都要重读")').waitFor();
    assert((await bigCard.locator(".ctx span").textContent()) === "24%", "the bar still shows the share of the 1M window");
    const sideTip = await page.locator('.session:has-text("renamed") .ctx').getAttribute("title");
    assert(sideTip.includes("每次请求都要重读"), `sidebar tooltip: ${sideTip}`);
    await bigCard.locator("button.ctx-compact").waitFor({ timeout: 10000 });
    assert(!screen("renamed").includes("got: /compact"), "screen cleared by the turn");
    await bigCard.scrollIntoViewIfNeeded();
    await page.screenshot({ path: join(out, "8-board-large-context.png") });
    await bigCard.locator("button.ctx-compact").click();
    await until(() => screen("renamed").includes("got: /compact"), "/compact reached the session");
    await page.click('nav.tabs button:has-text("用量")');
  }

  log("pet: feed spends chips");
  await page.click('nav.tabs button:has-text("小克")');
  const chips0 = (await api("/api/state")).poker.stats.chips;
  await page.click('.shop-item:has-text("小鱼干")');
  await until(async () => (await api("/api/state")).poker.stats.chips === chips0 - 20, "fish costs 20");
  await page.screenshot({ path: join(out, "3-pet.png") });

  log("iPhone: PWA files, bottom tabs, drawer, key bar and composer");
  {
    const man = await fetch(`${base}/manifest.webmanifest`);
    assert(man.ok && man.headers.get("content-type").includes("manifest+json"), "manifest served");
    assert((await man.json()).display === "standalone", "standalone PWA");
    const sw = await fetch(`${base}/sw.js`);
    assert(sw.ok && sw.headers.get("content-type").includes("javascript") && sw.headers.get("cache-control") === "no-cache", "service worker served fresh");
    const push = await api("/api/push");
    assert(push.available && push.key.length > 80, "web push key available");
    const evil = await api("/api/push/subscribe", { endpoint: "https://evil.example/x", keys: { p256dh: "x", auth: "y" } });
    assert(String(evil.error).includes("不支持的推送服务"), "push endpoints limited to browser push services");
    const icon = await fetch(`${base}/apple-touch-icon.png`);
    assert(icon.ok && icon.headers.get("content-type") === "image/png", "apple touch icon");
    assert(icon.headers.get("cache-control") === "no-cache", "icons are revalidated, not cached forever");

    const phone = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 });
    await phone.addCookies([{ name: "claudehub", value: token, url: base }]);
    const m = await phone.newPage();
    m.on("pageerror", (e) => pageErrors.push("phone: " + String(e)));
    await m.goto(base);
    await m.waitForSelector(".menu-btn");
    const nav = await m.locator("nav.tabs").boundingBox();
    assert(nav.y > 700, `tab bar at the bottom (y=${nav.y})`);
    assert(!(await m.locator(".sidebar").evaluate((el) => el.getBoundingClientRect().right > 0)), "drawer hidden");
    await m.tap(".menu-btn");
    await m.waitForSelector(".sidebar.open");
    await m.tap('.session:has-text("renamed")');
    await m.waitForSelector(".sidebar.open", { state: "detached" });
    await m.waitForSelector(".conn-open");
    await m.waitForSelector(".keybar");
    await m.waitForSelector(".composer textarea"); // the input bar is on by default
    // IME text not yet reported to the page must survive a re-render
    // triggered by a hub broadcast (third-party iOS keyboards lost pinyin)
    await m.locator(".composer textarea").evaluate((el) => (el.value = "nihao"));
    await api("/api/pet/pat", {});
    await m.waitForTimeout(500);
    assert((await m.inputValue(".composer textarea")) === "nihao", "composer keeps uncommitted IME text across re-renders");
    await m.fill(".composer textarea", "from phone 手机");
    await m.locator(".composer textarea").evaluate((el) => el.addEventListener("input", (e) => (window.__clearedBy = e.inputType)));
    await m.tap('.composer button:has-text("发送")');
    await until(() => screen("renamed").includes("got: from phone 手机"), "composer text + Enter reached the session");
    assert((await m.inputValue(".composer textarea")) === "", "composer cleared after send");
    assert(String(await m.evaluate(() => window.__clearedBy)).startsWith("delete"), "composer cleared as an edit the keyboard sees (not a script value write)");
    log("composer history: refill a sent message");
    await m.tap('.composer .hist-btn:has-text("🕘")');
    await m.tap('.hist button:has-text("from phone 手机")');
    assert((await m.inputValue(".composer textarea")) === "from phone 手机", "history refills the composer");
    assert(!(await m.locator(".composer button.primary").isDisabled()), "send enabled after refill");
    await m.locator(".composer textarea").evaluate((el) => (el.value = ""));
    await m.tap('.keybar button >> text="⏎"'); // exact: "⇧⏎" also contains ⏎
    await until(() => /^got:\s*$/m.test(screen("renamed")), "key bar Enter reached the session");
    assert(!screen("renamed").includes("^["), "⏎ sent a plain Enter (not Esc+Enter from a neighbouring key)");
    const kb = await m.locator(".keybar").evaluate((el) => [el.scrollWidth, el.clientWidth]);
    assert(kb[0] <= kb[1], `key bar fits without scrolling (${kb})`);
    await m.screenshot({ path: join(out, "5-phone.png") });
    await m.tap(".insp-toggle");
    await m.waitForSelector('.chat-msg.user:has-text("把 README 改一下")');
    const ib = await m.locator(".inspector").boundingBox();
    assert(ib.width >= 380, `inspector full width on the phone (${ib.width})`);
    await m.screenshot({ path: join(out, "5-phone-inspect.png") });
    log("phone: a note written with the buttons, the tray, clearing takes a second tap; an image preview");
    await m.tap('.insp-tabs button:has-text("改动")');
    await m.tap('.git > .git-file .git-row:has-text("README.md")');
    await m.locator('.git > .git-file .diff .del:has-text("-第一行")').tap();
    await m.locator(".note.editing textarea").fill("手机上写的批注");
    await m.tap('.note.editing button.primary:has-text("保存")');
    await m.waitForSelector('.note .note-text:has-text("手机上写的批注")');
    await m.waitForSelector('.tray-head:has-text("1 条批注")');
    const rw = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    assert(rw[0] <= rw[1], `review fits the phone width (${rw})`);
    const nb = await m.locator(".diff .note").boundingBox();
    assert(nb.x >= 0 && nb.x + nb.width <= 391, `note box within the screen (${JSON.stringify(nb)})`);
    await m.screenshot({ path: join(out, "5-phone-review.png") });
    await m.tap('.tray-actions button:has-text("清空")');
    await m.waitForSelector('.tray-actions button.armed:has-text("再点一次")');
    assert(await m.locator(".tray").count(), "the first tap only asks");
    await m.tap(".tray-actions button.armed");
    await m.waitForSelector(".tray", { state: "detached" });
    await m.tap('.insp-tabs button:has-text("文件")');
    await m.tap('.dir-row:has-text("shot.png")');
    await until(async () => (await m.locator(".file-img img").evaluate((el) => el.naturalWidth)) > 0, "image preview on the phone");
    const iw = await m.locator(".file-img img").boundingBox();
    assert(iw.width <= 390, `image fitted to the screen (${iw.width})`);
    await m.screenshot({ path: join(out, "5-phone-image.png") });
    await m.tap(".insp-close");
    await m.tap('nav.tabs button:has-text("麻将")');
    await m.waitForSelector(".mj-hand .tile");
    const mw = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    assert(mw[0] <= mw[1], `mahjong fits the phone width (${mw})`);
    await m.screenshot({ path: join(out, "5-phone-mahjong.png") });
    // a round in play on the phone: the table fits, the hand is one row
    await m.tap('.mj-sheet button:has-text("再来一局")');
    await m.waitForSelector('.actions button:has-text("换出这三张")');
    await m.tap('.actions button:has-text("换出这三张")');
    await m.tap('.actions button.primary:has-text("缺")');
    await m.waitForSelector(".mj-compass .mj-dir.on");
    await m.waitForTimeout(1500);
    const hand = await m.locator(".mj-hand").evaluate((el) => [el.scrollWidth, el.clientWidth]);
    assert(hand[0] <= hand[1] + 1, `the hand fits on one row (${hand})`);
    await m.screenshot({ path: join(out, "5-phone-mahjong-play.png") });
    await m.tap('nav.tabs button:has-text("用量")');
    await m.waitForSelector(".usage-card.big");
    await m.waitForSelector(".live-strip .live-item");
    await m.waitForSelector('.limit-row:has-text("5 小时")');
    await m.waitForSelector(".conv-row");
    const uw = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    assert(uw[0] <= uw[1], `usage fits the phone width (${uw})`);
    assert(!(await m.locator(".limit-chip").isVisible()), "no top-bar reading on the phone");
    await m.screenshot({ path: join(out, "5-phone-usage.png") });
    await m.locator(".costly").scrollIntoViewIfNeeded();
    await m.screenshot({ path: join(out, "5-phone-usage-costly.png") });
    await m.evaluate(() => (document.documentElement.dataset.theme = "light"));
    await m.locator(".limits").scrollIntoViewIfNeeded();
    await m.screenshot({ path: join(out, "5-phone-usage-light.png") });
    await m.evaluate(() => (document.documentElement.dataset.theme = "dark"));
    await m.tap('nav.tabs button:has-text("总览")');
    await m.waitForSelector('.board-card:has-text("renamed") .board-reply textarea');
    const bw = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    assert(bw[0] <= bw[1], `overview fits the phone width (${bw})`);
    assert(!(await m.locator(".live-strip").count()), "no live strip above the overview");
    await m.screenshot({ path: join(out, "5-phone-board.png") });
    await phone.close();
  }

  log("预览: a session's dev server is listed, opened through its own port with a ticket; the hub's cookie never reaches it");
  {
    const devLog = join(data, "devserver.log");
    const pv = await api("/api/sessions", { name: "preview", dir: data });
    const pname = pv.name;
    await until(() => screen(pname).includes("fake claude ready"), "preview session started");
    tmux("send-keys", "-t", `=${pname}:`, "serve", "Enter");
    const devPort = Number(await until(() => screen(pname).match(/dev server on 127\.0\.0\.1:(\d+)/)?.[1], "dev server started"));
    await page.click('nav.tabs button:has-text("对话")');
    await page.click(`.session >> text=${pname}`);
    await page.waitForSelector(`.term-wrap:visible .term-title:has-text("${pname}")`);
    await page.click(".term-wrap:visible .preview-toggle");
    const panel = page.locator(".term-wrap:visible .preview-panel");
    await panel.locator(`.pv-found:has-text(":${devPort}")`).waitFor();
    assert((await panel.textContent()).includes("100.64.0.0/10,*.ts.net"), "the panel explains the proxy bypass");
    await page.screenshot({ path: join(out, "11-preview-panel.png") });
    await panel.locator(`.pv-found:has-text(":${devPort}")`).click();
    await panel.locator(`.pv-row[data-port="${devPort}"]`).waitFor();
    const [info] = (await api("/api/previews")).filter((x) => x.target === devPort);
    assert(info && info.session === pname && info.origin.startsWith("http://127.0.0.1:") && info.port !== devPort, `preview on loopback, a port of its own: ${JSON.stringify(info)}`);
    await page.screenshot({ path: join(out, "11-preview-open.png") });

    // straight to the port: no ticket, no entry; the hub's token is no key either
    assert((await fetch(info.origin + "/")).status === 401, "no ticket → 401");
    assert((await fetch(info.origin + "/", { headers: { Cookie: `claudehub=${token}` } })).status === 401, "hub cookie → 401");
    assert((await fetch(info.origin + "/", { headers: { Authorization: `Bearer ${token}` } })).status === 401, "hub bearer → 401");
    assert((await fetch(info.origin + "/", { headers: { Origin: "http://evil.example" } })).status === 403, "another site → 403");
    assert(!existsSync(devLog), "nothing reached the dev server yet");

    // 打开: a new tab, through the ticket, onto the dev server's page
    const [tab] = await Promise.all([page.context().waitForEvent("page"), panel.locator(`.pv-row[data-port="${devPort}"] .pv-open`).click()]);
    await tab.waitForSelector("h1:has-text('预览成功')");
    assert(tab.url() === info.origin + "/", `landed on the preview's root: ${tab.url()}`);
    assert((await tab.evaluate(() => window.opener)) === null, "the preview can't reach back into the hub's window");
    await tab.evaluate(() => (document.cookie = "app=1; path=/"));
    await tab.reload();
    await tab.waitForSelector("h1:has-text('预览成功')");
    const seen = readFileSync(devLog, "utf8").trim().split("\n").map((l) => JSON.parse(l));
    assert(seen.length >= 2 && seen.every((r) => !r.cookie.includes("claudehub") && !r.cookie.includes("hub_preview_") && !r.cookie.includes(token)), `the dev server never saw the hub's or the preview's cookie: ${JSON.stringify(seen)}`);
    assert(seen.at(-1).cookie === "app=1" && seen.at(-1).host === `127.0.0.1:${devPort}`, `the page's own cookie passes, Host is the upstream's: ${JSON.stringify(seen.at(-1))}`);
    // the hub's API can't be used from the preview's page
    const fromPreview = await tab.evaluate(async (b) => {
      const w = await fetch(b + "/api/sessions/x/seen", { method: "POST", credentials: "include", body: "{}" }).then((r) => r.status, () => "blocked");
      const h = await fetch(b + "/api/sessions/x/seen", { method: "POST", credentials: "include", headers: { "X-Hub": "1" }, body: "{}" }).then((r) => r.status, () => "blocked");
      const r = await fetch(b + "/api/state", { credentials: "include" }).then((r) => r.text(), () => "blocked");
      return { w, h, r };
    }, base);
    assert(fromPreview.w === "blocked" || fromPreview.w === 403, `write without X-Hub refused: ${fromPreview.w}`);
    assert(fromPreview.h === "blocked", `X-Hub needs a preflight the hub never grants: ${fromPreview.h}`);
    assert(fromPreview.r === "blocked", "the hub's answers are not readable from the preview");
    await tab.close();

    // 总览: the card shows the preview
    await page.click('nav.tabs button:has-text("总览")');
    await page.locator(`.board-card[data-session="${pname}"] .board-preview:has-text(":${devPort}")`).waitFor();

    log("预览 on a phone: panel and card fit 390px");
    const phone = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 });
    await phone.addCookies([{ name: "claudehub", value: token, url: base }]);
    const m = await phone.newPage();
    m.on("pageerror", (e) => pageErrors.push("phone: " + String(e)));
    await m.goto(base);
    await m.tap('nav.tabs button:has-text("总览")');
    await m.locator(`.board-card[data-session="${pname}"] .board-preview`).waitFor();
    await m.locator(`.board-card[data-session="${pname}"]`).scrollIntoViewIfNeeded();
    let pw = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    assert(pw[0] <= pw[1], `card fits the phone (${pw})`);
    await m.screenshot({ path: join(out, "11-phone-preview-card.png") });
    await m.tap(".menu-btn");
    await m.waitForSelector(".sidebar.open");
    await m.tap(`.session:has-text("${pname}")`);
    await m.waitForSelector(".sidebar.open", { state: "detached" });
    await m.tap(".term-wrap:visible .preview-toggle");
    await m.locator(`.preview-panel .pv-row[data-port="${devPort}"]`).waitFor();
    pw = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    const pb = await m.locator(".preview-panel").boundingBox();
    assert(pw[0] <= pw[1] && pb.x >= 0 && pb.x + pb.width <= 390, `panel fits the phone (${pw}, ${JSON.stringify(pb)})`);
    await m.screenshot({ path: join(out, "11-phone-preview-panel.png") });
    await phone.close();

    log("预览: 关闭 stops the port; closing the session closes its preview and its dev server");
    await page.click('nav.tabs button:has-text("对话")');
    await page.click(".term-wrap:visible .preview-toggle"); // a click elsewhere had folded it
    await panel.waitFor();
    await panel.locator(`.pv-row[data-port="${devPort}"] .pv-close`).click();
    await panel.locator(`.pv-row[data-port="${devPort}"]`).waitFor({ state: "detached" });
    const refused = async (origin) => {
      try {
        await fetch(origin + "/");
        return false;
      } catch {
        return true;
      }
    };
    await until(() => refused(info.origin), "closed preview refuses connections");
    const again = await api("/api/previews", { session: pname, port: devPort });
    assert(again.target === devPort && (await fetch(again.origin + "/")).status === 401, `reopened: ${JSON.stringify(again)}`);
    const own = await api("/api/previews", { session: pname, port });
    assert(String(own.error).includes("Claude Hub 自己的端口"), `the hub's own port is refused: ${JSON.stringify(own)}`);
    const killed = await fetch(`${base}/api/sessions/${encodeURIComponent(pname)}`, { method: "DELETE", headers: { Authorization: `Bearer ${token}`, "X-Hub": "1" } });
    assert(killed.ok, "session closed");
    await until(async () => (await api("/api/previews")).length === 0, "the preview went with its session");
    await until(() => refused(again.origin), "its port refuses connections");
    await until(() => refused(`http://127.0.0.1:${devPort}`), "the dev server ended with the session");
  }

  log("closing a session: a second tap confirms (no native dialog), its processes end");
  page.on("dialog", (d) => {
    pageErrors.push(`unexpected native dialog: ${d.message()}`);
    d.dismiss(); // the Mac app's webview treats these as "cancel"
  });
  await page.click('nav.tabs button:has-text("对话")');
  const panePid = tmux("list-panes", "-t", "=renamed:", "-F", "#{pane_pid}").trim();
  await page.hover(".session >> text=renamed");
  await page.click('.session:has-text("renamed") .kill');
  await page.waitForSelector('.session:has-text("renamed") .kill.armed:has-text("确认关闭")');
  await sleep(500);
  assert(tmux("ls").includes("renamed:"), "the first tap only asks");
  await page.click('.session:has-text("renamed") .kill.armed');
  await until(() => {
    try {
      process.kill(Number(panePid), 0);
      return false;
    } catch {
      return true;
    }
  }, "the session's process exited");
  await until(() => {
    try {
      return !tmux("ls").includes("renamed:");
    } catch {
      return true; // no sessions left → tmux server gone
    }
  }, "session killed");

  log("tasks: ⌘K opens the 派任务 composer on a project; two requirements go out at once, each in its own worktree");
  const gitEnv = { ...env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1", GIT_AUTHOR_NAME: "e2e", GIT_AUTHOR_EMAIL: "e2e@example.com", GIT_COMMITTER_NAME: "e2e", GIT_COMMITTER_EMAIL: "e2e@example.com" };
  const tgit = (cwd, ...args) => execFileSync("git", args, { cwd, encoding: "utf8", env: gitEnv });
  const proj = join(data, "proj");
  mkdirSync(proj);
  tgit(proj, "init", "-q", "-b", "main");
  writeFileSync(join(proj, "README.md"), "proj\n");
  tgit(proj, "add", ".");
  tgit(proj, "commit", "-qm", "init");
  const mainSess = (await api("/api/sessions", { name: "proj-main", dir: proj })).name; // makes it a known project
  await until(() => screen(mainSess).includes("fake claude ready"), "project session started");
  await page.keyboard.press(isMac ? "Meta+k" : "Control+Shift+K");
  await page.keyboard.type("给 proj 派任务");
  await page.keyboard.press("Enter");
  await page.waitForSelector(".task-compose textarea:focus");
  assert((await page.inputValue(".tc-proj")) === proj, "composer on the project ⌘K named");
  await page.waitForSelector('.tc-hint:has-text("新分支从 main 开出")');
  const hostile = "导出支持 CSV（带 'quote' 和 $(echo pwned) `id`）";
  await page.keyboard.type("Fix login button");
  await page.keyboard.press("Enter");
  await page.keyboard.press("Enter");
  await page.keyboard.type(hostile);
  await page.waitForSelector('.tc-go:has-text("派 2 个任务")');
  await page.locator(".task-compose textarea").evaluate((el) => el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })));
  await page.keyboard.press("Control+Enter");
  await sleep(300);
  assert(!(await api("/api/state")).tasks?.length, "no dispatch while an IME is composing");
  await page.locator(".task-compose textarea").evaluate((el) => el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })));
  await page.waitForTimeout(150);
  await page.screenshot({ path: join(out, "9-task-composer.png") });
  await page.keyboard.press("Control+Enter");
  const tasks = await until(async () => {
    const l = (await api("/api/state")).tasks;
    return l?.length === 2 && l;
  }, "two tasks dispatched");
  await until(async () => (await page.inputValue(".task-compose textarea")) === "", "composer cleared after dispatch");
  assert((await page.evaluate(() => localStorage.getItem("hub.taskDraft"))) === null, "draft forgotten after dispatch");
  const ta = tasks.find((t) => t.title === "Fix login button");
  const tb = tasks.find((t) => t.title !== "Fix login button");
  assert(ta && tb, `titles: ${tasks.map((t) => t.title)}`);
  assert(ta.worktree === "fix-login-button" && ta.branch === "worktree-fix-login-button" && ta.worktreePath === join(proj, ".claude/worktrees/fix-login-button"), `task a: ${JSON.stringify(ta)}`);
  assert(tb.worktree === "csv-quote-echo-pwned-id", `task b named from the ASCII words of its title: ${tb.worktree}`);
  await until(() => screen(ta.session).includes("task: Fix login button"), "worker a got its requirement");
  await until(() => screen(tb.session).replace(/\s+/g, "").includes(("task: " + hostile).replace(/\s+/g, "")), "worker b got its requirement verbatim, nothing expanded");
  assert(!existsSync(join(proj, ".claude/worktrees", tb.worktree, "pwned")), "nothing ran");
  assert(tgit(proj, "status", "--porcelain") === "", "the main checkout stays clean (.claude/worktrees excluded)");
  assert(readFileSync(join(proj, ".git/info/exclude"), "utf8").includes("/.claude/worktrees/"), "excluded via .git/info/exclude");
  const cardA = page.locator(`.board-card[data-task="${ta.id}"]`);
  const cardB = page.locator(`.board-card[data-task="${tb.id}"]`);
  await cardA.locator('.task-branch:has-text("worktree-fix-login-button")').waitFor();
  await cardB.locator(`.task-branch:has-text("${tb.branch}")`).waitFor();
  assert((await cardA.locator(".board-title").innerText()) === "Fix login button", "the requirement is the card's title");
  await cardA.locator(".task-mark").waitFor();

  log("tasks: the sidebar shows them under the project, with their branch");
  const projGroup = page.locator('.project:has(.project-head:has-text("proj"))');
  await until(async () => (await projGroup.locator(".session").count()) === 3, "two tasks and the plain session under proj");
  await projGroup.locator('.session-branch:has-text("worktree-fix-login-button")').waitFor();
  const inWt = (await api("/api/sessions", { name: "in-worktree", dir: ta.worktreePath })).name; // not a task, but inside one's worktree
  await until(async () => (await projGroup.locator(".session").count()) === 4, "a session inside a worktree groups under its repository");
  await projGroup.locator(`.session:has-text("${inWt}") .session-branch:has-text("fix-login-button")`).waitFor();
  tmux("kill-session", "-t", `=${inWt}`);

  log("tasks: a finished turn is 待验收 with its actions; the card counts changes and commits");
  await cardA.locator('.board-status:has-text("待验收")').waitFor({ timeout: 20000 });
  await cardB.locator('.board-status:has-text("待验收")').waitFor({ timeout: 20000 });
  await cardA.locator('.task-actions button:has-text("看改动")').waitFor();
  await cardA.locator('.task-git:has-text("改了 0 个文件 · 领先 0 个提交")').waitFor();
  writeFileSync(join(ta.worktreePath, "login.txt"), "fixed\n");
  await cardA.locator('.task-git:has-text("改了 1 个文件 · 领先 0 个提交")').waitFor({ timeout: 10000 });
  await cardA.locator('.task-why:has-text("1 个文件没提交")').waitFor();
  tgit(ta.worktreePath, "add", ".");
  tgit(ta.worktreePath, "commit", "-qm", "fix login");
  await cardA.locator('.task-git:has-text("改了 0 个文件 · 领先 1 个提交")').waitFor({ timeout: 10000 });
  await cardA.locator('.task-why:has-text("1 个提交没合并进 main")').waitFor();
  assert(await cardA.locator(".task-clean").isDisabled(), "清理 is disabled while a commit is unmerged");
  const refused = await api(`/api/tasks/${ta.id}/finish`, { clean: true });
  assert(String(refused.error).includes("没合并"), `the server refuses too: ${JSON.stringify(refused)}`);
  assert(tmux("ls").includes(ta.session + ":"), "a refused clean-up leaves the session running");
  await page.screenshot({ path: join(out, "9-task-cards.png") });
  await page.click(".theme-btn");
  await page.waitForTimeout(300);
  await page.screenshot({ path: join(out, "9-task-cards-light.png") });
  await page.click(".theme-btn");

  log("tasks: the cards fit a phone");
  {
    const phone = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 });
    await phone.addCookies([{ name: "claudehub", value: token, url: base }]);
    const m = await phone.newPage();
    m.on("pageerror", (e) => pageErrors.push("phone: " + String(e)));
    await m.goto(base);
    await m.tap('nav.tabs button:has-text("总览")');
    await m.waitForSelector(`.board-card[data-task="${ta.id}"] .task-actions`);
    assert(!(await m.locator(".tc-opts").isVisible()), "the composer is compact until used");
    await m.tap(".task-compose textarea");
    await m.waitForSelector(".tc-opts .tc-go");
    await m.locator(".task-compose textarea").fill("手机上写的需求\n\n第二个");
    await m.waitForSelector('.tc-go:has-text("派 2 个任务")');
    const w = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    assert(w[0] <= w[1], `tasks fit the phone width (${w})`);
    await m.screenshot({ path: join(out, "9-phone-composer.png") });
    await m.locator(".task-compose textarea").fill("");
    await m.locator(`.board-card[data-task="${ta.id}"]`).scrollIntoViewIfNeeded();
    await m.screenshot({ path: join(out, "9-phone-task-card.png") });
    await m.evaluate(() => localStorage.setItem("hub.theme", "light"));
    await m.reload();
    await m.locator(`.board-card[data-task="${ta.id}"]`).scrollIntoViewIfNeeded();
    await m.screenshot({ path: join(out, "9-phone-task-card-light.png") });
    await phone.close();
  }

  log("tasks: 让它合并 sends the worker a ready-made request");
  await cardA.locator('.task-actions button:has-text("让它合并")').click();
  await until(() => screen(ta.session).includes("got: 请把这个任务的改动都提交"), "merge request reached the worker");
  await sleep(500);

  log("tasks: merged, 清理 (two taps) closes the session and removes worktree and branch; it moves to 已完成");
  tgit(proj, "merge", "-q", "--no-edit", "worktree-fix-login-button");
  await until(async () => !(await cardA.locator(".task-clean").isDisabled()), "清理 enabled once merged", 15000);
  await cardA.locator(".task-clean").click();
  await cardA.locator('.task-clean.armed:has-text("再点一次")').waitFor();
  assert(existsSync(ta.worktreePath), "the first tap only asks");
  await cardA.locator(".task-clean.armed").click();
  await until(() => !existsSync(ta.worktreePath), "worktree removed");
  assert(tgit(proj, "branch", "--list", "worktree-fix-login-button").trim() === "", "merged branch deleted");
  await until(() => !tmux("ls").includes(ta.session + ":"), "task session closed");
  await page.click('.th-toggle:has-text("已完成的任务")');
  const histA = page.locator(`.th-row[data-task="${ta.id}"]`);
  await histA.locator('.th-title:has-text("Fix login button")').waitFor();
  await histA.locator('.th-last:has-text("任务做完了")').waitFor();

  log("tasks: 看改动 opens the session with ± 改动; closing only the session keeps the worktree, cleaned later from 已完成");
  await cardB.locator('.task-actions button:has-text("看改动")').click();
  await page.waitForSelector('nav.tabs button.on:has-text("对话")');
  await page.waitForSelector('.insp-tabs button.on:has-text("改动")');
  await page.waitForSelector('.git-head:has-text("' + tb.branch + '"), .inspector:has-text("' + tb.branch + '")');
  await page.click(".insp-close");
  await page.click('nav.tabs button:has-text("总览")');
  await cardB.locator(".task-close").click();
  await cardB.locator(".task-close.armed").click();
  await until(() => !tmux("ls").includes(tb.session + ":"), "task b session closed");
  const histB = page.locator(`.th-row[data-task="${tb.id}"]`);
  await histB.locator('.th-meta:has-text("worktree 还在")').waitFor();
  assert(existsSync(tb.worktreePath), "worktree kept");

  log("tasks: history survives a server restart");
  server.kill();
  await until(() => server.exitCode !== null || server.signalCode !== null, "server stopped");
  server = startServer();
  await until(async () => (await fetch(`${base}/api/version`)).ok, "server back");
  await page.reload();
  await page.waitForSelector('.th-toggle:has-text("已完成的任务 2")');
  await histB.scrollIntoViewIfNeeded();
  await page.screenshot({ path: join(out, "9-task-history.png") });
  await histB.locator('button:has-text("清理 worktree")').click();
  await until(() => !existsSync(tb.worktreePath), "worktree b cleaned from history");
  assert(tgit(proj, "branch", "--list", tb.branch).trim() === "", "its unchanged branch deleted");
  await histB.locator('.th-meta:not(:has-text("worktree 还在"))').waitFor();
  await histB.locator(".th-del").click();
  await histB.locator(".th-del.armed").click();
  await histB.waitFor({ state: "detached" });
  assert((await api("/api/state")).tasks.length === 1, "record deleted");
  tmux("kill-session", "-t", `=${mainSess}`);

  log("task CLI: a session dispatches two requirements (one from stdin, hostile); the page shows them under it");
  const lead = (await api("/api/sessions", { name: "lead", dir: proj })).name;
  await until(() => screen(lead).includes("fake claude ready"), "dispatching session started");
  const leadPane = tmux("display-message", "-p", "-t", `=${lead}:`, "#{pane_id}").trim();
  const cliEnv = { ...gitEnv, TMUX_PANE: leadPane };
  const cli = (args, input) => execFileSync(bin, ["task", ...args], { env: cliEnv, cwd: join(proj, ".claude"), input: input ?? "", encoding: "utf8" });
  const hostile2 = "Fix the README（带 'quote' 和 $(touch pwned2) `id` \\ $HOME）\n第二行";
  mkdirSync(join(proj, ".claude"), { recursive: true });
  const newOut = cli(["new", "Write slow docs for the export", "-"], hostile2);
  const ids = [...newOut.matchAll(/^\s+([0-9a-f]{10})\s+会话/gm)].map((m) => m[1]);
  assert(ids.length === 2 && newOut.includes(`派出了 2 个任务（项目 ${proj}）`) && newOut.includes(`task wait ${ids.join(" ")}`) && newOut.includes(`${lead} 名下`), `task new output:\n${newOut}`);
  const all = (await api("/api/state")).tasks;
  const tc = all.find((t) => t.id === ids[0]);
  const td = all.find((t) => t.id === ids[1]);
  assert(tc.parent === lead && td.parent === lead && tc.title === "Write slow docs for the export" && td.text === hostile2, `records: ${JSON.stringify([tc, td])}`);
  assert(cli(["list"]).includes(ids[0].slice(0, 10)) && cli(["show", ids[1].slice(0, 5)]).includes(td.worktreePath), "list and show (by a prefix)");

  log("task CLI: wait, started before the workers finish, keeps the dispatching session on 等任务 (no 未读) and prints their last words");
  let waitOut = "";
  let waitCode = null;
  const waiter = spawn(bin, ["task", "wait", ids[0].slice(0, 6), ids[1]], { env: cliEnv, cwd: proj, stdio: ["ignore", "pipe", "pipe"] });
  waiter.stdout.on("data", (d) => (waitOut += d));
  waiter.stderr.on("data", (d) => (waitOut += d));
  waiter.on("exit", (c) => (waitCode = c));
  await page.click('nav.tabs button:has-text("总览")');
  const leadCard = page.locator(`.board-card[data-session="${lead}"]`);
  await leadCard.locator('.board-status:has-text("等任务")').waitFor({ timeout: 10000 });
  await leadCard.locator('.task-children:has-text("派出了 2 个任务")').waitFor();
  const cardC = page.locator(`.board-card[data-task="${tc.id}"]`);
  await cardC.locator(`.task-parent:has-text("由 ${lead} 派出")`).waitFor();
  const leadGroup = page.locator('.project:has(.project-head:has-text("proj"))');
  await until(async () => (await leadGroup.locator(".session.child").count()) === 2, "both tasks indented in the sidebar");
  const rows = await leadGroup.locator(".session .session-name").allInnerTexts();
  const li = rows.findIndex((r) => r.trim() === lead);
  assert(li >= 0 && [rows[li + 1], rows[li + 2]].every((r) => [tc.session, td.session].includes(r.trim())), `tasks right under their session: ${rows}`);
  await until(async () => (await api("/api/state")).tasks.find((t) => t.id === td.id).state === "review", "the quick task is done first", 20000);
  await leadCard.locator('.task-children:has-text("1 个待验收")').waitFor({ timeout: 5000 });
  await leadCard.locator('.board-status:has-text("等任务")').waitFor();
  assert(waitCode === null, "still waiting on the slow one");
  assert(!(await leadCard.locator(".board-unread").count()), "no 未读 while waiting");
  await leadCard.scrollIntoViewIfNeeded();
  await page.screenshot({ path: join(out, "10-dispatch-parent.png") });
  {
    const phone = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 });
    await phone.addCookies([{ name: "claudehub", value: token, url: base }]);
    const m = await phone.newPage();
    m.on("pageerror", (e) => pageErrors.push("phone: " + String(e)));
    await m.goto(base);
    await m.tap('nav.tabs button:has-text("总览")');
    const pc = m.locator(`.board-card[data-session="${lead}"]`);
    await pc.locator(".task-children").waitFor();
    await pc.scrollIntoViewIfNeeded();
    const w = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    assert(w[0] <= w[1], `parent and children fit the phone (${w})`);
    await m.screenshot({ path: join(out, "10-phone-dispatch-parent.png") });
    await m.locator(`.board-card[data-task="${tc.id}"]`).scrollIntoViewIfNeeded();
    await m.screenshot({ path: join(out, "10-phone-dispatch-child.png") });
    await phone.close();
  }
  await until(() => waitCode !== null, "wait returned after the workers finished", 30000);
  assert(waitCode === 0 && waitOut.includes("2 个任务都做完了") && waitOut.includes("任务做完了：Write slow docs") && waitOut.includes(td.worktreePath), `wait output (${waitCode}):\n${waitOut}`);
  assert(!(await leadCard.locator(".board-unread").count()), "no 未读 right after the wait either");
  await cardC.locator(`.task-parent`).click();
  await page.waitForSelector(`.session.active >> text=${lead}`);
  await page.click('nav.tabs button:has-text("总览")');

  log("task CLI: send reaches a worker; finish cleans a merged one; nothing ran from the requirement");
  assert(cli(["send", tc.id, "再检查一遍"]).includes("已发给"), "send");
  await until(() => screen(tc.session).includes("got: 再检查一遍"), "follow-up reached the worker");
  assert(!existsSync(join(td.worktreePath, "pwned2")) && !existsSync(join(proj, "pwned2")), "the stdin requirement never ran");
  writeFileSync(join(tc.worktreePath, "docs.md"), "docs\n");
  tgit(tc.worktreePath, "add", ".");
  tgit(tc.worktreePath, "commit", "-qm", "docs");
  let refusedOut = "";
  try {
    cli(["finish", tc.id]);
  } catch (e) {
    refusedOut = String(e.stderr);
  }
  assert(refusedOut.includes("没合并"), `finish refuses an unmerged task: ${refusedOut}`);
  tgit(proj, "merge", "-q", "--no-edit", tc.branch);
  assert(cli(["finish", tc.id]).includes("worktree 和分支已删除"), "finish cleans a merged task");
  assert(!existsSync(tc.worktreePath) && tgit(proj, "branch", "--list", tc.branch).trim() === "", "worktree and branch gone");
  await until(() => !tmux("ls").includes(tc.session + ":"), "worker session closed");
  assert(cli(["finish", td.id]).includes("已删除"), "the unchanged one too");

  log("/dispatch: hooks install writes the command into the (temporary) Claude config; / completes it");
  const instOut = hooksCli("install");
  const cmdFile = join(claudeConfig, "commands", "dispatch.md");
  assert(instOut.includes("已安装 /dispatch") && readFileSync(cmdFile, "utf8").includes(`${bin} task new`), `install: ${instOut}`);
  assert(hooksCli("install").includes("已是最新"), "installing twice is harmless");
  await page.click(`.session >> text=${lead}`);
  await page.click(".composer textarea");
  await page.keyboard.type("/disp");
  await page.waitForSelector('.sugg button:has-text("/dispatch")', { timeout: 5000 });
  await page.fill(".composer textarea", "");
  assert(hooksCli("uninstall").includes("已移除 /dispatch") && !existsSync(cmdFile), "uninstall removes it");
  tmux("kill-session", "-t", `=${lead}`);

  log("主对话: the 新对话 dialog's option starts Claude with the lead prompt and the task commands pre-allowed (not answer)");
  await page.click(".new-btn");
  await page.waitForSelector(".modal");
  assert(!(await page.isChecked(".modal .lead-check input")), "off by default");
  await page.fill(".modal input >> nth=0", "boss");
  await page.fill(".modal input >> nth=1", proj);
  await page.check(".modal .lead-check input");
  await page.click(".modal button.primary");
  await page.waitForSelector(".modal", { state: "detached" });
  const boss = await until(async () => (await api("/api/state")).sessions.find((x) => x.lead)?.name, "a main conversation is listed");
  await until(() => screen(boss).includes("fake claude ready"), "main conversation started");
  const bossPane = tmux("display-message", "-p", "-t", `=${boss}:`, "#{pane_id}").trim();
  const hubExe = realpathSync(bin);
  const argv = readFileSync(join(data, "fake-argv", bossPane.slice(1)), "utf8").split("\0").slice(0, -1);
  const spAt = argv.indexOf("--append-system-prompt");
  const toolsAt = argv.indexOf("--allowedTools");
  const rules = argv.slice(toolsAt + 1);
  assert(spAt >= 0 && argv[spAt + 1].includes("你是这个项目的主对话") && argv[spAt + 1].includes(`${hubExe} task next`), `system prompt: ${argv.slice(0, 3)}`);
  assert(toolsAt > spAt && rules.length === 18 && rules.includes(`Bash(${hubExe} task next)`) && rules.includes(`Bash(${hubExe} task new *)`) && !rules.some((r) => r.includes("answer")), `allowed tools: ${rules}`);
  await page.click(".new-btn");
  assert(await page.isChecked(".modal .lead-check input"), "the choice is remembered");
  await page.click('.modal button:has-text("取消")');

  log("主对话: a badge in the sidebar, first in its project");
  const bossRow = page.locator(`.session:has(.session-name:has-text("${boss}"))`);
  await bossRow.locator(".lead-mark").waitFor();
  assert((await leadGroup.locator(".session .session-name").first().innerText()).includes(boss), "first in its project");

  log("主对话: it dispatches; with task next in the background it shows as free (空闲 · 1 个任务在做), not working");
  const bossEnv = { ...gitEnv, TMUX_PANE: bossPane };
  const bcli = (args) => execFileSync(bin, ["task", ...args], { env: bossEnv, cwd: proj, encoding: "utf8" });
  const nexts = [];
  const startNext = () => {
    const n = { out: "", code: null };
    const p = spawn(bin, ["task", "next"], { env: bossEnv, cwd: proj, stdio: ["ignore", "pipe", "pipe"] });
    p.stdout.on("data", (d) => (n.out += d));
    p.stderr.on("data", (d) => (n.out += d));
    p.on("exit", (c) => (n.code = c));
    nexts.push(n);
    return n;
  };
  const idOf = (text) => text.match(/^\s+([0-9a-f]{10})\s+会话/m)?.[1];
  const newA = bcli(["new", "Write slow notes for the lead"]);
  const ta2 = idOf(newA);
  assert(ta2 && newA.includes(`run_in_background 运行下面这条命令`) && newA.includes(`task next`) && !newA.includes("task wait"), `lead's task new:\n${newA}`);
  const n1 = startNext();
  const bossNow = async () => (await api("/api/state")).sessions.find((x) => x.name === boss);
  await until(async () => {
    const b = await bossNow();
    return b.status === "idle" && b.activity === "1 个任务在做";
  }, "lead idle with its task count", 10000);
  await bossRow.locator('.session-sub:has-text("空闲 · 1 个任务在做")').waitFor();
  assert(n1.code === null, "next waits while the task works");

  log("主对话: a second dispatch while next waits says so; a worker's question wakes it");
  const newB = bcli(["new", "choose a format for the lead export"]);
  const tb2 = idOf(newB);
  assert(tb2 && newB.includes("后台已经有一个 task next 在等") && !newB.includes("task wait"), `second task new:\n${newB}\nfirst next (${n1.code}):\n${n1.out}\ntasks: ${JSON.stringify((await api("/api/state")).tasks.filter((t) => t.parent === boss))}`);
  await until(() => n1.code !== null, "next exits on the question", 20000);
  assert(n1.code === 0 && n1.out.includes(`${tb2} · 在问问题`) && n1.out.includes("1. Yes, CSV") && n1.out.includes(`task answer ${tb2} 编号`) && n1.out.includes("还有 1 个任务没出结果"), `next on a question (${n1.code}):\n${n1.out}`);
  assert(!n1.out.includes(ta2), "the working task is not reported");

  log("主对话: open, it shows its tasks in a strip; a tap opens the worker");
  const n2 = startNext();
  await until(async () => (await bossNow()).activity === "1 个任务在做，1 个在等回答", "counts with the open question", 10000);
  await bossRow.click();
  const strip = page.locator(".term-wrap:visible .lead-strip");
  await strip.locator(`.lead-task[data-task="${ta2}"]`).waitFor();
  await strip.locator(`.lead-task.ts-waiting[data-task="${tb2}"]`).waitFor();
  await page.screenshot({ path: join(out, "13-lead.png") });
  {
    const phone = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 });
    await phone.addCookies([{ name: "claudehub", value: token, url: base }]);
    const m = await phone.newPage();
    m.on("pageerror", (e) => pageErrors.push("phone: " + String(e)));
    await m.goto(base);
    await m.tap(".menu-btn");
    await m.waitForSelector(".sidebar.open");
    await m.locator(`.session:has(.session-name:has-text("${boss}")) .lead-mark`).waitFor();
    await m.screenshot({ path: join(out, "13-phone-lead-sidebar.png") });
    await m.tap(`.session:has(.session-name:has-text("${boss}"))`);
    await m.waitForSelector(".sidebar.open", { state: "detached" });
    await m.locator(`.term-wrap:visible .lead-strip .lead-task[data-task="${tb2}"]`).waitFor();
    const w = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    assert(w[0] <= w[1], `the strip fits the phone (${w})`);
    await m.screenshot({ path: join(out, "13-phone-lead.png") });
    await phone.close();
  }
  const wb = (await api("/api/state")).tasks.find((t) => t.id === tb2);
  await strip.locator(`.lead-task[data-task="${tb2}"]`).click();
  await page.waitForSelector(`.session.active >> text=${wb.session}`);
  assert(!(await page.locator(".term-wrap:visible .lead-strip").count()), "a worker has no strip");

  log("主对话: task answer picks the option; each result is reported once, and then next has nothing to wait for");
  const ans = bcli(["answer", tb2.slice(0, 6), "1"]);
  assert(ans.includes("选了 1（Yes, CSV）") && ans.includes("后台已经有一个 task next 在等"), `answer:\n${ans}`);
  await until(() => screen(wb.session).includes("answered: 1"), "the worker got the answer");
  let seen = "";
  for (let n = n2; ; n = startNext()) {
    await until(() => n.code !== null, "next exits on a result", 30000);
    assert(n.code === 0, `next failed:\n${n.out}`);
    seen += n.out;
    if (seen.includes(`${ta2} · 做完了`) && seen.includes(`${tb2} · 做完了`)) break;
    assert(nexts.length < 6, `too many rounds:\n${seen}`);
  }
  assert(seen.split(`${ta2} · 做完了`).length === 2 && seen.split(`${tb2} · 做完了`).length === 2, `each result once:\n${seen}`);
  assert(seen.includes("任务做完了：Write slow notes") && nexts.at(-1).out.includes("没有别的任务在做了"), `last words and the end:\n${seen}`);
  const nLast = startNext();
  await until(() => nLast.code !== null, "next with nothing live exits at once", 5000);
  assert(nLast.code === 0 && nLast.out.includes("没有在做的任务") && !nLast.out.includes(ta2) && !nLast.out.includes(tb2), `nothing to wait for:\n${nLast.out}`);

  log("主对话: the overview card carries the badge too");
  await page.click('nav.tabs button:has-text("总览")');
  await page.locator(`.board-card[data-session="${boss}"] .lead-mark`).waitFor();
  assert(bcli(["finish", ta2]).includes("已删除") && bcli(["finish", tb2]).includes("已删除"), "the lead's workers cleaned up");
  tmux("kill-session", "-t", `=${boss}`);

  log("upgrade: 用量 shows the running version and 已是最新 (a throwaway clone; this checkout is never touched)");
  const realGit = (...a) => execFileSync("git", ["-C", root, ...a], { encoding: "utf8", env: { ...process.env, GIT_OPTIONAL_LOCKS: "0" } });
  const realBefore = [realGit("rev-parse", "HEAD"), realGit("status", "--porcelain")];
  const hubVersion = (await (await fetch(`${base}/api/version`)).json()).version;
  await page.click('nav.tabs button:has-text("用量")');
  const upBlock = page.locator("section.upgrade");
  await upBlock.locator('.up-latest:has-text("已是最新")').waitFor({ timeout: 20000 });
  assert((await upBlock.locator(".up-ver code").innerText()) === hubVersion, "running version shown");
  assert(!(await page.locator('nav.tabs button:has-text("用量") .up-dot').count()), "no mark while up to date");

  log("upgrade: a commit lands upstream; 检查更新 shows it with its subject, the tab gets a mark");
  writeFileSync(join(upSeed, "NEWS"), "new\n");
  ugit(upSeed, "add", ".");
  ugit(upSeed, "commit", "-qm", "feat: 升级测试的新提交");
  ugit(upSeed, "tag", "v9.9.9");
  ugit(upSeed, "push", "-q", "--tags", upOrigin, "main");
  const upTarget = ugit(upSeed, "rev-parse", "HEAD");
  await upBlock.locator('button:has-text("检查更新")').click();
  await upBlock.locator('.up-commits li:has-text("feat: 升级测试的新提交")').waitFor({ timeout: 20000 });
  assert((await upBlock.locator(".up-new").first().innerText()).includes("1 个新提交"), "count of new commits");
  await upBlock.locator('.up-new code:has-text("v9.9.9")').waitFor();
  await page.locator('nav.tabs button:has-text("用量") .up-dot').waitFor();
  await upBlock.scrollIntoViewIfNeeded();
  await upBlock.screenshot({ path: join(out, "12-upgrade-new.png") });
  {
    const phone = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 });
    await phone.addCookies([{ name: "claudehub", value: token, url: base }]);
    const m = await phone.newPage();
    m.on("pageerror", (e) => pageErrors.push("phone: " + String(e)));
    await m.goto(base);
    await m.tap('nav.tabs button:has-text("用量")');
    const pb = m.locator("section.upgrade");
    await pb.locator(".up-commits li").first().waitFor({ timeout: 20000 });
    await pb.locator('button:has-text("升级")').tap();
    await pb.locator('button:has-text("确认升级")').waitFor();
    await pb.scrollIntoViewIfNeeded();
    const w = await m.evaluate(() => [document.documentElement.scrollWidth, innerWidth]);
    assert(w[0] <= w[1], `upgrade block fits the phone (${w})`);
    await m.screenshot({ path: join(out, "12-phone-upgrade.png") });
    await phone.close(); // the armed button there is never confirmed
  }
  assert(!existsSync(upMarker), "nothing ran yet");

  log("upgrade: 升级 asks for a second tap, then the job fast-forwards the clone and runs its install.sh");
  await upBlock.locator('.up-act button:has-text("升级")').click();
  await upBlock.locator('.up-act:has-text("页面会断开一会儿再自动连回")').waitFor();
  assert(!existsSync(upMarker), "the first tap only arms it");
  await upBlock.locator('button:has-text("确认升级")').click();
  await until(() => existsSync(upMarker), "the clone's install.sh ran");
  assert(ugit(upClone, "rev-parse", "HEAD") === upTarget, "the clone is fast-forwarded to the new commit");
  await upBlock.locator('.up-job.running .up-log:has-text("fake install.sh: building")').waitFor({ timeout: 10000 });
  await page.locator('.upgrade-bar:has-text("正在升级")').waitFor();
  await upBlock.screenshot({ path: join(out, "12-upgrade-running.png") });

  log("upgrade: the hub comes back as the new build: the outcome is reported, and the stale page offers a reload");
  server.kill();
  await until(() => server.exitCode !== null || server.signalCode !== null, "server stopped");
  upCommit = upTarget; // the "new build"
  server = startServer();
  writeFileSync(upGo, ""); // install.sh ends after the restart, as the real one does
  await until(async () => (await fetch(`${base}/api/version`)).ok, "server back");
  await page.locator('.upgrade-bar.ok:has-text("这个页面还是旧的")').waitFor({ timeout: 30000 });
  await upBlock.locator('.up-job.ok:has-text("已升级到")').waitFor({ timeout: 20000 });
  await page.screenshot({ path: join(out, "12-upgrade-done.png") });
  await page.click('.upgrade-bar button:has-text("刷新页面")');
  await page.locator('section.upgrade .up-job.ok').waitFor({ timeout: 20000 });
  assert(!(await page.locator('.upgrade-bar:has-text("这个页面还是旧的")').count()), "a fresh page isn't stale");
  await page.locator('section.upgrade .up-job.ok button:has-text("知道了")').click();
  await page.locator("section.upgrade .up-job").waitFor({ state: "detached" });
  await upBlock.locator('.up-latest:has-text("已是最新")').waitFor();

  log("upgrade: a clone with uncommitted changes is refused, with the reason where the button was");
  rmSync(upMarker);
  writeFileSync(join(upSeed, "NEWS"), "newer\n");
  ugit(upSeed, "commit", "-qam", "fix: 又一个提交");
  ugit(upSeed, "push", "-q", upOrigin, "main");
  appendFileSync(join(upClone, "deploy", "install.sh"), "# a local edit\n");
  await upBlock.locator('button:has-text("检查更新")').click();
  await upBlock.locator('.up-refusal:has-text("没提交的改动")').waitFor({ timeout: 20000 });
  assert(!(await upBlock.locator(".up-act button").count()), "no 升级 button when refused");
  const upRefused = await api("/api/upgrade", { repo: "/", cmd: "touch pwned" });
  assert(String(upRefused.error).includes("没提交的改动"), `the API refuses too: ${JSON.stringify(upRefused)}`);
  await page.waitForTimeout(500);
  assert(!existsSync(upMarker), "nothing ran for a dirty clone");
  await upBlock.screenshot({ path: join(out, "12-upgrade-refused.png") });
  const realAfter = [realGit("rev-parse", "HEAD"), realGit("status", "--porcelain")];
  assert(realAfter[0] === realBefore[0] && realAfter[1] === realBefore[1], "the real checkout's HEAD and status are unchanged by the upgrade steps");

  log("总览 with no Claude session: a line and a 新对话 button");
  await page.click('nav.tabs button:has-text("总览")');
  await page.waitForSelector('.board-empty button:has-text("新对话")', { timeout: 10000 });
  await page.click('.board-empty button:has-text("新对话")');
  await page.waitForSelector(".modal");

  assert(pageErrors.length === 0, `no page errors: ${pageErrors.join("; ")}`);
  writeFileSync(join(out, "result.txt"), "PASS\n");
  console.log("E2E PASS");
} catch (e) {
  console.error(`E2E FAIL at step "${step}": ${e.message}`);
  await page?.screenshot({ path: join(out, "fail.png") }).catch(() => {});
  console.error(`screenshot: ${join(out, "fail.png")}`);
  console.error("--- server log ---\n" + serverLog.slice(-3000));
  writeFileSync(join(out, "result.txt"), `FAIL: ${step}: ${e.message}\n`);
  process.exitCode = 1;
} finally {
  await browser?.close();
  server.kill();
  try {
    writeFileSync(upGo, ""); // a fake install.sh still waiting ends now
  } catch {
    /* gone with the data dir */
  }
  try {
    tmux("kill-server");
  } catch {
    /* already gone */
  }
  // tmux leaves the socket file behind
  rmSync(join(process.env.TMUX_TMPDIR || "/tmp", `tmux-${process.getuid()}`, socket), { force: true });
}
