package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// Candidate 是本机扫描出来的一个可用成员候选。
type Candidate struct {
	Agent     AgentConfig
	Installed bool
	Detail    string
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func antigravityHome() string {
	return filepath.Join(os.Getenv("USERPROFILE"), ".gemini", "antigravity")
}

// discoverAntigravity 检查 Antigravity 是否安装（agentapi + hub 目录存在）。
func discoverAntigravity() Candidate {
	home := antigravityHome()
	entry := filepath.Join(home, "bin", "agentapi.bat")
	hubDir := filepath.Join(home, "daemon")
	installed := pathExists(entry) && pathExists(hubDir)
	detail := "未安装（缺 agentapi 或 hub 目录）"
	if installed {
		detail = "已安装（agentapi + hub 目录就绪，派单需 App 在运行）"
	}
	return Candidate{
		Agent: AgentConfig{
			Name:    "antigravity",
			Driver:  driverAgentAPI,
			Enabled: installed,
			Entry:   entry,
			Models:  []string{"flash_lite", "flash", "pro"},
			Note:    "经 agentapi 派单；Antigravity 地址与 CSRF token 每次由 hub 自动发现注入",
		},
		Installed: installed,
		Detail:    detail,
	}
}

// discoverCodex 检查 Codex CLI（PATH 中的 codex，支持 codex exec 非交互）。
func discoverCodex() Candidate {
	p, err := exec.LookPath("codex")
	if err != nil {
		return Candidate{
			Agent:  AgentConfig{Name: "codex", Driver: driverOneshot, Note: "未检测到 codex CLI"},
			Detail: "未安装（PATH 中无 codex）",
		}
	}
	return Candidate{
		Agent: AgentConfig{
			Name:     "codex",
			Driver:   driverOneshot,
			Enabled:  true,
			Entry:    p,
			Template: "exec --cd {{workspace}} {{prompt}}",
			Note:     "codex exec 非交互派单，输出记录在状态目录 logs 下",
		},
		Installed: true,
		Detail:    "已安装: " + p,
	}
}

// discoverCursor 检查 cursor-agent（本机未安装时留配置位）。
func discoverCursor() Candidate {
	p := filepath.Join(os.Getenv("LOCALAPPDATA"), "cursor-agent", "cursor-agent.cmd")
	if !pathExists(p) {
		return Candidate{
			Agent:  AgentConfig{Name: "cursor", Driver: driverOneshot, Note: "未检测到 cursor-agent，安装后可在 config.json 补充 entry/template 启用"},
			Detail: "未安装（LOCALAPPDATA 下无 cursor-agent\\cursor-agent.cmd）",
		}
	}
	return Candidate{
		Agent: AgentConfig{
			Name:     "cursor",
			Driver:   driverOneshot,
			Enabled:  true,
			Entry:    p,
			Template: "-p --trust {{prompt}}",
			Env:      map[string]string{"HTTPS_PROXY": "http://127.0.0.1:7897", "HTTP_PROXY": "http://127.0.0.1:7897"},
			Note:     "cursor-agent 派单，默认走本地 7897 代理",
		},
		Installed: true,
		Detail:    "已安装: " + p,
	}
}

// discoverQoder 检查 Qoder（无 CLI，只能做 file-watcher 在线成员，M2 实现）。
func discoverQoder() Candidate {
	candidates := []string{
		"D:/Qoder",
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Qoder"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Qoder"),
	}
	found := ""
	for _, c := range candidates {
		if pathExists(c) {
			found = c
			break
		}
	}
	if found == "" {
		return Candidate{
			Agent:  AgentConfig{Name: "qoder", Driver: driverWatcher, Note: "未检测到 Qoder"},
			Detail: "未安装",
		}
	}
	return Candidate{
		Agent: AgentConfig{
			Name:    "qoder",
			Driver:  driverWatcher,
			Enabled: false,
			Note:    "无 CLI，仅支持在线成员模式（file-watcher），派单能力在 M2 实现",
		},
		Installed: true,
		Detail:    "已安装: " + found + "（无 CLI，M2 在线成员模式）",
	}
}

// discoverAll 扫描本机全部已知成员。
func discoverAll() []Candidate {
	return []Candidate{
		discoverAntigravity(),
		discoverCodex(),
		discoverCursor(),
		discoverQoder(),
	}
}

func runDiscover() error {
	candidates := discoverAll()
	fmt.Println("本机 agent 扫描结果:")
	for _, c := range candidates {
		mark := "[未安装]"
		if c.Installed {
			mark = "[已安装]"
		}
		fmt.Printf("  %s %-12s driver=%-12s %s\n", mark, c.Agent.Name, c.Agent.Driver, c.Detail)
	}
	fmt.Println()
	hub, all := findLiveHub()
	if hub != nil {
		fmt.Printf("Antigravity hub: 在线 (pid=%d, 端口=%d, 文件=%s)\n", hub.PID, hub.HTTPPort, hub.File)
	} else if len(all) > 0 {
		fmt.Println("Antigravity hub: 找到 hub 文件但不可达（App 未运行或 token 失效），请打开 Antigravity 后重试")
	} else {
		fmt.Println("Antigravity hub: 未找到 hub 文件（App 未运行过或未安装）")
	}
	return nil
}
