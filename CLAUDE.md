# Claude Hub — 开发约定（给 Claude 看的）

这个项目全程由 Claude 维护，用户只提需求。下面的流程**每次都必须完整执行**，不能因为改动小就跳过。回复用户用中文。

## 项目是什么

在 Mac 上（经 Tailscale）使用服务器 tmux 里的 Claude Code：会话列表/新建/关闭、终端、发图片，附带德州扑克和随 Claude 工作成长的宠物。**所有流量从服务器发出，Mac 端只是界面。** 开源（MIT），社区项目，不是 Anthropic 官方产品。

```
Mac: Claude Hub.app (Tauri 壳) ──Tailscale──> 服务器 claude-hub (Go, :7788)
     webview → 127.0.0.1:17788 (App 内 TCP 转发，绕开 Clash 等系统代理) → 服务器
```

| 目录 | 内容 |
|---|---|
| `server/` | Go 1.22，无框架。`main.go` 路由/鉴权/上传；`internal/tmux` 会话管理与状态识别（有 hooks 时以 hook 事件为准、读屏纠正；没有时读屏：`esc to interrupt` = 工作中）；`internal/hooks` 是 `claude-hub hook` 客户端与 settings.json 安装器；`internal/usage` 增量统计 `~/.claude/projects` 里的 token 用量；`internal/term` pty 跑 `tmux attach` 转 websocket；`internal/poker` 德州引擎+机器人；`internal/pet` 宠物；`internal/hub` 事件广播；`internal/task` 任务（一个需求派一个 Claude：`claude --worktree` 起会话、记录、git 状态、不带强制的清理）；`internal/taskcli` 是 `claude-hub task` 命令行（只连本机 hub 的 HTTP 接口，供主对话里的 Claude 派任务、等结果）；`internal/workspace` 会话目录的只读视图（文件、diff、原始文件）；`internal/preview` 端口预览（带鉴权的反向代理，见安全模型）；`internal/limits` 订阅额度（来自 Claude Code 状态栏数据）；`internal/upgrade` 一键升级（检查上游、快进并重新部署，见安全模型） |
| `web/` | Vite + React + TS，编译进 `server/webdist` 再 `go:embed`。界面改动只需重新部署服务器，Mac 端 ⌘R 即可 |
| `web/public/` | PWA：`manifest.webmanifest`、iOS 图标（`scripts/make-icons.py` 由 `icon.svg` 生成）；手机布局在 `styles.css` 的 `max-width: 700px` 段 |
| `mac/` | Tauri v2 壳：设置页 + 本地转发 + 原生通知。**尽量不改**——能在 server/web 做的就不要放进 App（App 更新要用户重装） |
| `e2e/` | Playwright 端到端测试：真服务器 + 独立 tmux socket + 假 `claude`（`e2e/bin/claude`） |
| `plugin/` + `.claude-plugin/` | Claude Code 插件 `hub-for-claude-code`，skill `hub` 负责安装/升级/排障 |
| `scripts/` | `check.sh` 总闸、`live-check.sh` 线上实测、`mac-check.sh` Mac 实测 |
| `docs/requests.md` | 需求评审记录 |

安全模型：只监听 Tailscale IP + 127.0.0.1（iPhone 的 HTTPS 用 `tailscale serve` 反代到 127.0.0.1，只在 tailnet 内；**永远不能用 `tailscale funnel`**）；token（`data/token`）放 HttpOnly cookie；写操作要求 `X-Hub: 1` 头（挡跨站表单）；websocket 校验 Origin。任何改动不得削弱这些。

端口预览（`internal/preview`）是在此之外唯一新增的监听：用户在页面上显式打开后，hub 在 Tailscale 地址（没有就只在 127.0.0.1）上另开一个端口，反向代理到本机 127.0.0.1 的一个 1024 以上的端口。它必须始终是另一个端口（另一个源），绝不能挂在 hub 自己的地址下面：被预览的页面可能运行任何脚本。预览用一次性票据换自己的 cookie，不接受也不向上游转发 hub 的 token。因为预览和 hub 同主机不同端口（同站），hub 不能靠 SameSite 防它：写操作靠 `X-Hub: 1`，websocket 靠比较「主机:端口」的 Origin，所有响应带 `frame-ancestors 'self'` 和 `Cross-Origin-Resource-Policy: same-origin`。改这些地方时把预览的页面当成攻击者来想。

一键升级（`internal/upgrade`）给页面的只有一个固定动作：把部署所在的检出快进到它的上游，再跑仓库自己的 `deploy/install.sh`。接口不读请求里的任何内容，地址、分支、命令都不能由页面指定；工作区有改动、本地有没推送的提交、不能快进时一律拒绝。升级任务在 hub 之外的临时 systemd 单元里跑。测试和 e2e 永远通过 `-upgrade-repo` 指向临时仓库：这台开发机本身就是线上部署，任何测试都不许对真实检出做 fetch、merge 或部署。

## 流程：一个需求从提出到推送

**用户提的每一个任务（哪怕一句话、哪怕一次提好几条）都默认完整走下面 1–5 步，不需要用户提醒；做完自动提交、推送并确认 CI 变绿，再向用户汇报。** 只有第 1 步里「新功能 / 换做法」需要停下来等用户确认；bug 修复、文档、流程类改动直接做完推送。一次提多条时：能直接做的先做完推送，需要确认的集中在最后一起问。

**内存纪律**：服务器很小（2 核 4G，跑着别的服务，2026-11-21 曾被跑死）。总闸自带内存上限；构建/部署用 `nice`；临时进程测完就关；不要同时跑两个总闸/构建；读大文件一律流式、限行长。

### 1. 评审（写代码之前）

在 `docs/requests.md` 顶部追加一条，然后**把结论告诉用户，等用户确认再动手**（纯 bug 修复、文档错字可以直接做，但仍要记录）：

- 需求原话与理解；不清楚就先问
- 价值：解决谁的什么问题
- 成本与风险：改哪些模块、是否要改 Mac App（用户需重装）、是否影响安全模型、是否加依赖、开源用户是否受影响
- 结论：**做 / 不做 / 换个做法做**，以及理由

默认拒绝或要求换做法的情况：让 Mac 直连外部服务、把服务暴露到 tailnet 之外、在仓库里写死个人信息（主机名、用户名、IP、token）、为小功能引入大依赖、只对维护者本人有用却让所有开源用户承担成本（这种做成可配置项）。

### 2. 实现

- 遵循现有结构和风格；Go 改完 `gofmt`；界面文字目前只有中文。
- 行为改动必须配测试：逻辑放单元测试（`server/internal/*/..._test.go`），用户可见流程放进 `e2e/e2e.mjs`。
- 不要动用户正在用的 tmux 会话：测试一律用 `-tmux-socket` 独立 socket；线上实测只操作自己新建、名字带 `selftest` 的会话，测完关掉。

### 3. 本地总闸

```bash
scripts/check.sh      # gofmt、vet、go test -race、tsc、构建、e2e；必须 ALL CHECKS PASSED
```

失败就修，不许跳过或删测试凑通过。界面有改动时打开 `e2e/out/*.png` 亲眼看一遍。

### 4. 实测（必须，每次）

在开发服务器上部署并验证真实环境：

```bash
deploy/install.sh && scripts/live-check.sh     # 必须 LIVE CHECK OK
```

再按改动范围补做：

- **动了 tmux/终端/上传**：用 API 新建一个 `selftest` 会话（真 claude），上传一张图，`tmux capture-pane` 确认输入框出现 `[Image #N]`，再关掉该会话。
- **动了界面**：用 Playwright 对线上地址截图检查（token 从 `data/token` 读，截图放 scratchpad，不入库）。
- **动了 `mac/`**：`scripts/mac-check.sh`（`MAC_HOST` 从 `.dev.env` 读）——在测试 Mac 上编译、安装、启动，并确认 App 真的连上了服务器。

实测有任何异常：不推送，先修。

### 5. 提交与推送

- `CHANGELOG.md` 的 `## Unreleased` 下写一行用户能看懂的说明。
- 提交信息用英文、祈使句，说清楚做了什么、为什么。
- `git push`（pre-push 钩子会再跑一次 `scripts/check.sh`；首次克隆后执行 `git config core.hooksPath .githooks`）。
- 推送后检查 GitHub Actions；CI 红了立刻修。

### 6. 发版（用户要求发布、或攒够改动时提议）

1. `CHANGELOG.md` 把 `Unreleased` 改成 `## vX.Y.Z — YYYY-MM-DD`
2. 同步版本号：`plugin/.claude-plugin/plugin.json`、`mac/src-tauri/tauri.conf.json`
3. 提交、推送、等 CI 绿 → `git tag vX.Y.Z && git push origin vX.Y.Z`
4. Release 工作流会编译通用版 Mac App 并发布 `Claude-Hub-macos.zip`
5. 只改了 server/web：用户在「用量」页底部点「检查更新 → 升级」即可（或在服务器上 `git pull && deploy/install.sh`）；改了 mac：提醒用户重装 App

## 本机信息

个人环境（测试 Mac 的 SSH 地址等）放在不入库的 `.dev.env`：

```bash
MAC_HOST=user@macbook.your-tailnet.ts.net
```

## 常用命令

```bash
./build.sh                                   # 构建（web → webdist → bin/claude-hub）
deploy/install.sh                            # 构建 + 安装/重启 systemd --user 服务
journalctl --user -u claude-hub -f           # 日志
cd server && go test ./internal/poker -run X # 单测
cd e2e && E2E_HEADED=1 node e2e.mjs          # 有界面跑 e2e（需要显示器）
claude plugin validate . && claude plugin validate plugin   # 改了插件/skill 后
```

## 已知坑

- Mac 上的 Clash 等系统代理会把 100.x / `*.ts.net` 发到外网 → 浏览器白屏。App 用 127.0.0.1 转发规避；浏览器要在代理里加绕过 `100.64.0.0/10,*.ts.net`。
- `mac/src-tauri/Info.plist` 里不要加 `NSAllowsLocalNetworking` / `NSAllowsArbitraryLoadsInWebContent`：有它们时 macOS 会忽略 `NSAllowsArbitraryLoads`。
- tmux 用 argv[0] 命名 pane，假 claude 因此要 `exec -a claude`。
- 图片靠 tmux 括号粘贴（`paste-buffer -p`）让 Claude Code 识别成 `[Image #N]`，不要改成 `send-keys`。
- 插件名不能以 `claude-` 开头（官方保留）。
- 用户的 `~/.claude/settings.json` 只能由用户本人改（让用户执行 `! ~/claude-hub/bin/claude-hub hooks install`）；测试里一律用临时 `CLAUDE_CONFIG_DIR`。
- `claude --worktree` 在 Claude 没信任过的目录里不弹确认框，直接报错退出（信任不从上级目录继承，记在 `~/.claude.json` 的 `projects[路径].hasTrustDialogAccepted`）；新分支默认从远端默认分支开出，不含本地没推送的提交；会话被杀掉后 worktree 上会留一把锁（原因是 `claude session … (pid N start …)`），要先确认那个进程已退出再 `git worktree unlock`。
- 一轮结束（Stop）不等于任务做完：后台还有子代理或命令时 Claude Code 也会触发 Stop，之后自己唤醒会话（唤醒表现为一条 `<task-notification>` 的 UserPromptSubmit）。判断「做完」要看 Stop 数据里的 `background_tasks`（`hookstate.go`）。
- 等后台命令不要写 `until ! pgrep -f "某命令"` 这种循环：`pgrep -f` 会匹配到循环自己的命令行，永远不退出。
- 按 Esc 打断时 Claude Code 不触发 Stop hook，所以 hook 状态要靠读屏纠正（`hookstate.go` 的 `resolve`）。
