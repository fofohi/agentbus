package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

const usageText = `agentbus — 本地多 agent 派单/观测总线（M2）

用法:
  agentbus init [--yes]               首次初始化：自动发现本地 agent，交互选择启用哪些成员
  agentbus discover                   扫描本机可用的 agent 与 Antigravity hub 状态
  agentbus doctor                     检查配置与环境
  agentbus dispatch <成员> --task <需求.md> [--workspace <目录>] [--model <m>] [--dry-run]
                                      向成员派单
  agentbus ls                         会话总表（派单台账 + Antigravity 实时会话）
  agentbus ls --task <需求.md>        只列出该任务目录下的派单
  agentbus status <id>                查看单个会话的状态与详情
  agentbus serve [--addr 127.0.0.1:17415]
                                      启动 HTTP 接口
  agentbus room create --task <任务目录> <房名>
                                      创建群聊室
  agentbus room join <房名> <成员> [--task <任务目录>]
                                      成员加入房间
  agentbus room post <房名> [@目标成员] <消息...>
                                      向房间发消息，只唤醒 @ 到的成员
  agentbus room sync <房名> [--task <任务目录>] [--watch]
                                      回收 Antigravity 回复；--watch 等待并自动接续路由
  agentbus room ls                    列出全部房间
  agentbus converge <房名> [--task <任务目录>] [--speaker <成员>] [--dry-run]
                                      话事人收敛汇总各成员方案
  agentbus tui                        三页签终端界面

全局 flag:
  --config <路径>   配置文件路径，默认 用户目录\.agentbus\config.json
`

// extractConfigFlag 从参数中摘出 --config，返回配置路径和剩余参数。
func extractConfigFlag(args []string) (string, []string) {
	out := make([]string, 0, len(args))
	cfgPath := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--config" || a == "-config" {
			if i+1 < len(args) {
				cfgPath = args[i+1]
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "--config=") {
			cfgPath = strings.TrimPrefix(a, "--config=")
			continue
		}
		out = append(out, a)
	}
	return cfgPath, out
}

// parseDispatchArgs 从参数中摘出成员名（第一个裸参数），其余交给 flag.Parse。
// 背景：Go 的 flag.Parse 遇到第一个非 flag 参数就停止，所以文档推荐的
// "dispatch <成员> --task ..." 顺序会让 --task/--dry-run 被静默忽略。
func parseDispatchArgs(args []string) (member string, flagArgs []string, err error) {
	needsValue := map[string]bool{
		"task": true, "workspace": true, "model": true,
	}
	expectValue := false
	for _, a := range args {
		switch {
		case expectValue:
			expectValue = false
			flagArgs = append(flagArgs, a)
		case len(a) > 1 && a[0] == '-':
			flagArgs = append(flagArgs, a)
			if strings.Contains(a, "=") {
				continue
			}
			if needsValue[strings.TrimLeft(a, "-")] {
				expectValue = true
			}
		case member == "":
			member = a
		default:
			return "", nil, fmt.Errorf("多余参数: %s", a)
		}
	}
	return member, flagArgs, nil
}

func main() {
	cfgFlag, args := extractConfigFlag(os.Args[1:])
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	cmd, rest := args[0], args[1:]

	var err error
	switch cmd {
	case "init":
		fs := flag.NewFlagSet("init", flag.ExitOnError)
		yes := fs.Bool("yes", false, "非交互，按检测结果启用全部已安装成员")
		_ = fs.Parse(rest)
		err = runInit(cfgFlag, *yes)
	case "discover":
		err = runDiscover()
	case "doctor":
		err = runDoctor(cfgFlag)
	case "dispatch":
		member, flagArgs, perr := parseDispatchArgs(rest)
		if perr != nil {
			fmt.Fprintln(os.Stderr, perr)
			os.Exit(2)
		}
		fs := flag.NewFlagSet("dispatch", flag.ExitOnError)
		task := fs.String("task", "", "需求.md 路径")
		workspace := fs.String("workspace", "", "工作目录（默认取需求.md 中的工作区，其次任务目录）")
		model := fs.String("model", "", "模型")
		dryRun := fs.Bool("dry-run", false, "只打印将执行的命令，不真正派单")
		_ = fs.Parse(flagArgs)
		if member == "" || fs.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "用法: agentbus dispatch <成员> --task <需求.md> [--workspace ...] [--model ...] [--dry-run]")
			os.Exit(2)
		}
		err = runDispatch(cfgFlag, member, *task, *workspace, *model, *dryRun)
	case "ls":
		fs := flag.NewFlagSet("ls", flag.ExitOnError)
		taskFilter := fs.String("task", "", "只显示该任务目录下的派单")
		_ = fs.Parse(rest)
		err = runLS(cfgFlag, *taskFilter)
	case "status":
		if len(rest) < 1 {
			fmt.Fprintln(os.Stderr, "用法: agentbus status <id>")
			os.Exit(2)
		}
		err = runStatus(cfgFlag, rest[0])
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		addr := fs.String("addr", "", "监听地址，默认 127.0.0.1:<配置 http.port>")
		_ = fs.Parse(rest)
		err = runServe(cfgFlag, *addr)
	case "room":
		err = runRoom(cfgFlag, rest)
	case "converge":
		roomName, taskArg, speakerArg, dryRun, cerr := parseConvergeArgs(rest)
		if cerr != nil {
			fmt.Fprintln(os.Stderr, cerr)
			os.Exit(2)
		}
		err = runConverge(cfgFlag, roomName, taskArg, speakerArg, dryRun)
	case "tui":
		err = runTUI(cfgFlag)
	case "help", "-h", "--help":
		fmt.Print(usageText)
		return
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n%s", cmd, usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}
