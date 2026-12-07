package taskcli

import "strings"

// The help is written for a Claude that has never seen this tool.

func expand(text, exe string) string { return strings.ReplaceAll(text, "HUB", shellArg(exe)) }

func mainHelp(exe string) string {
	return expand(`HUB task：把需求派给别的 Claude 并行去做，等它们做完，再看结果。

每个任务是 Claude Hub 里一个普通的 Claude 会话（worker），默认在项目自己的
git worktree 里干活：<仓库>/.claude/worktrees/<名字>，分支 worktree-<名字>，
从远端默认分支（没有就是当前 HEAD）开出，几个任务互不干扰。用户在 hub 的
总览页和侧栏里能看到、打开、回答每一个任务。worker 看不到派它的对话，所以
需求要写得自成一体。

用法：
  HUB task new [选项] 需求...         派任务：每个参数一个；--file F 或 - 读文件/标准输入
  HUB task list [--all] [--dir DIR]   列出进行中的任务（--all 含已结束的）
  HUB task show ID                    一个任务的完整记录：需求、状态、worktree、分支、最后的话
  HUB task next                       等你派出的任务里下一个有结果的（在后台运行它）
  HUB task wait ID... [--any]         等指定的任务做完再退出（在后台运行它）
  HUB task send ID 文字               给 worker 追加一句话
  HUB task answer ID 编号             替用户回答 worker 的选择题
  HUB task finish ID [--keep]         结束任务：关会话，删 worktree 和已合并的分支

任务状态：启动中、工作中、等用户确认（worker 在问用户问题）、
待验收（做完了一轮，等人看）、已结束。
ID 可以只写开头几位，只要不重复。每个子命令都有 --help；加 --json 输出 JSON。
出错时信息写到标准错误，退出码非 0（1 出错，2 用法不对，3 wait / next 等到超时）。

典型流程（在主对话里）：
  HUB task new --file /tmp/brief-a.md --file /tmp/brief-b.md
  HUB task next                ← 用 Bash 的 run_in_background 运行，然后结束这一轮；
                                 任何一个任务有结果就退出，Claude Code 会唤醒你，
                                 输出里就是结果。处理完、还有任务在做就再运行一次
  HUB task show <ID>            看完整记录，再到 worktree 里看改动
只等某几个任务全部做完，用 task wait <ID>...。
`, exe)
}

func newHelp(exe string) string {
	return expand(`HUB task new [选项] [需求...]：派任务，每个需求一个 worker。

需求的来源（可以混用，每一份是一个任务）：
  "需求文字"          每个参数一个任务
  -                  从标准输入读一个任务（长需求用 heredoc）
  --file F           从文件读一个任务，可以写多次；F 为 - 时读标准输入

选项：
  --dir DIR          项目目录。默认是当前目录所在的仓库；在 <仓库>/.claude/worktrees/<x>
                     里运行时，项目是 <仓库>
  --no-worktree      不开独立 worktree，直接在项目目录里改（几个任务会互相干扰）
  --model M          worker 用的模型，如 sonnet、haiku、opus（默认跟 Claude Code 设置）
  --json             输出 JSON

在 tmux 里运行时（$TMUX_PANE），派出的任务记在你所在的会话名下，hub 的页面会把它们
显示在你下面。一次最多 8 个任务；内存不够时 hub 会拒绝。

需求原文写进 hub 的数据目录再交给 claude，不会经过 shell，引号、$、反引号都原样保留。

例子：
  HUB task new "给导出加 CSV 格式" "修复登录页按钮错位"
  HUB task new --model sonnet - <<'EOF'
  目标：……
  已知：……
  完成标准：……
  EOF

输出每个任务一行：ID、会话、分支、标题；最后是接下来要做什么（运行哪条等待命令，
或者后台已经有 task next 在等、直接结束这一轮）。
`, exe)
}

func listHelp(exe string) string {
	return expand(`HUB task list [--all] [--dir DIR] [--json]：列出任务。

每行：ID  状态  分支  改了 N 个文件 · 领先 M 个提交  项目  标题
  --all      连已结束的一起列
  --dir DIR  只列这个项目的任务（在 worktree 里时是它的仓库）
  --json     输出 JSON
`, exe)
}

func showHelp(exe string) string {
	return expand(`HUB task show ID [--json]：一个任务的完整记录。

需求原文、状态、会话（以及派它的会话）、项目、worktree 路径、分支和主分支、
"改了 N 个文件 · 领先 M 个提交"、worker 最后说的话。ID 可以只写开头几位。
`, exe)
}

func waitHelp(exe string) string {
	return expand(`HUB task wait ID... [--any] [--timeout 时长] [--json]：等任务做完。

所有任务（--any：其中一个）做完一轮、处于"待验收"，或者已结束时退出，并打印每个任务
的简要记录和 worker 最后说的话。worker 在等用户回答问题时不算做完：要用户在 hub 里
回答。已经做完的任务一开始就算数。

  --any            一个做完就退出
  --timeout 时长   最多等多久，默认 6h（如 30m、2h）。超时退出码 3，并说明哪些还在做、
                   哪些在等用户回答
  --json           输出 JSON

用法：用 Bash 工具的 run_in_background 运行它，然后结束这一轮。命令退出时 Claude Code
会唤醒你，输出就是结果。等待期间 hub 里你的会话显示"等任务：…"。hub 重启也没关系，
它会重连接着等。
`, exe)
}

func nextHelp(exe string) string {
	return expand(`HUB task next [--timeout 时长] [--json]：等你派出的任务里下一个有结果的。

"有结果"是：做完了一轮（待验收）、在问问题（等人回答）、或者结束了（会话没了）。
有一个就退出，同时有几个就一起报。每个结果打印：ID、标题、会话、分支和改动、
worktree 路径、worker 最后说的话；在问问题的还有问题、编号选项和回答用的
task answer 命令。最后一行说还有几个任务没出结果：有就处理完再运行一次，
没有就不用再等。

hub 记着每个结果报到了哪一步：你没在等的时候出的结果先存着，下次一运行就拿到；
报过的不会再报。所以后台只需要一个 task next，不管派了几批任务。
你名下没有在做的任务时，它马上退出。

只能在 hub 的会话里运行（要 $TMUX_PANE，它决定"你名下"是哪个会话）。

  --timeout 时长   最多等多久，默认 24h。超时退出码 3
  --json           输出 JSON

用法：用 Bash 工具的 run_in_background 运行它，然后结束这一轮。命令退出时 Claude Code
会唤醒你，输出就是结果。hub 重启也没关系，它会重连接着等。
`, exe)
}

func answerHelp(exe string) string {
	return expand(`HUB task answer ID 编号：回答任务的 worker 正在问的选择题（选第几个选项）。

问题和选项在 task next 的输出里（worker 在问问题时）。编号是 1 到 9 的一个数字，
效果和用户在 hub 里点那个选项一样。worker 没在等选择题、或者问题已经变了时会拒绝。

只在答案能从用户说过的话或项目的约定里得出时代答；凡是要权限的确认（允许运行某个
命令、修改某个文件），交给用户决定。
`, exe)
}

func sendHelp(exe string) string {
	return expand(`HUB task send ID 文字...：给任务的 worker 追加一句话（像用户在它的会话里打字）。

文字是 - 时从标准输入读。worker 在等用户回答问题时会拒绝（这时发的话会被当成回答）：
选择题用 task answer 回答，别的要用户在 hub 里回答。已结束的任务发不了。
发完它会接着做，做完时 task next（或 task wait 它）会报。
`, exe)
}

func finishHelp(exe string) string {
	return expand(`HUB task finish ID [--keep]：结束任务。

默认和 hub 页面上的"清理"一样：关掉 worker 的会话，用 git worktree remove 删掉
worktree，用 git branch -d 删掉已合并的分支。都不强制：worktree 里有没提交的改动、
或分支有没合并进主分支的提交时，直接拒绝，什么都不动。git 删不掉的会原样保留并说明。

  --keep   只关会话，worktree 和分支留着

只在用户要求时结束任务。
`, exe)
}
