package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// askYesNo 询问 Y/n，空输入返回默认值。
func askYesNo(reader *bufio.Reader, question string, def bool) bool {
	fmt.Print(question)
	line, err := reader.ReadString(10)
	if err != nil && strings.TrimSpace(line) == "" {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "":
		return def
	case "n", "no":
		return false
	}
	return def
}

// runInit 首次初始化：自动发现本地 agent，交互选择启用哪些成员，生成 config.json。
func runInit(cfgFlag string, yes bool) error {
	path, err := resolveConfigPath(cfgFlag)
	if err != nil {
		return err
	}
	if pathExists(path) {
		return fmt.Errorf("配置已存在: %s\n如需重建，请先删除该文件再运行 init", path)
	}
	candidates := discoverAll()
	fmt.Println("AgentBus 首次初始化 — 本机 agent 扫描结果:")
	for _, c := range candidates {
		mark := "未安装"
		if c.Installed {
			mark = "已安装"
		}
		fmt.Printf("  %-12s [%s] %s\n", c.Agent.Name, mark, c.Detail)
	}
	fmt.Println()

	home, _ := os.UserHomeDir()
	collabDir := ""
	defaultCollab := filepath.Join(home, "Desktop", "协作")
	if pathExists(defaultCollab) {
		collabDir = defaultCollab
	}

	cfg := &Config{
		CollabDir: collabDir,
		HTTP:      HTTPConfig{Port: 17415},
	}
	reader := bufio.NewReader(os.Stdin)
	for _, c := range candidates {
		a := c.Agent
		switch {
		case c.Installed && a.Driver != driverWatcher:
			enable := true
			if !yes {
				enable = askYesNo(reader, fmt.Sprintf("启用成员 %s (driver=%s)? [Y/n] ", a.Name, a.Driver), true)
			}
			a.Enabled = enable
		default:
			// 未安装或无 CLI 的在线成员（M2）：留配置位但不启用
			a.Enabled = false
		}
		cfg.Agents = append(cfg.Agents, a)
	}
	if cfg.CollabDir == "" && !yes {
		fmt.Print("协作根目录（存放任务文件夹的目录，回车跳过）: ")
		line, _ := reader.ReadString(10)
		cfg.CollabDir = strings.TrimSpace(line)
	}
	if err := saveConfig(path, cfg); err != nil {
		return err
	}
	fmt.Println()
	fmt.Println("配置已写入:", path)
	for _, a := range cfg.Agents {
		state := "未启用"
		if a.Enabled {
			state = "已启用"
		}
		fmt.Printf("  %-12s %-12s %s\n", a.Name, a.Driver, state)
	}
	fmt.Println()
	fmt.Println("下一步: agentbus doctor 检查环境；agentbus dispatch codex --task <需求.md> 派单")
	return nil
}

// runDoctor 检查配置、成员、Antigravity hub 与 HTTP 端口。
func runDoctor(cfgFlag string) error {
	path, err := resolveConfigPath(cfgFlag)
	if err != nil {
		return err
	}
	fmt.Println("配置文件:", path)
	cfg, err := loadConfigAt(cfgFlag)
	if err != nil {
		return err
	}
	if cfg.CollabDir == "" {
		fmt.Println("  collab_dir: 未设置")
	} else if pathExists(cfg.CollabDir) {
		fmt.Println("  collab_dir: 正常", cfg.CollabDir)
	} else {
		fmt.Println("  collab_dir: 不存在", cfg.CollabDir)
	}
	for _, a := range cfg.Agents {
		state := "未启用"
		if a.Enabled {
			state = "已启用"
		}
		line := fmt.Sprintf("  成员 %-12s driver=%-12s %s", a.Name, a.Driver, state)
		if a.Enabled {
			if a.Entry == "" {
				line += " | 错误: 未配置 entry"
			} else if !pathExists(a.Entry) {
				line += " | 错误: entry 不存在 " + a.Entry
			} else {
				line += " | entry 正常"
			}
		}
		fmt.Println(line)
	}
	hub, all := findLiveHub()
	if hub != nil {
		fmt.Printf("Antigravity hub: 在线 (pid=%d 端口=%d)\n", hub.PID, hub.HTTPPort)
	} else if len(all) > 0 {
		fmt.Println("Antigravity hub: 离线（请先打开 Antigravity）")
	} else {
		fmt.Println("Antigravity hub: 未找到 hub 文件")
	}
	addr := fmt.Sprintf("127.0.0.1:%d", cfg.HTTP.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Println("HTTP 端口", addr, "被占用:", err)
	} else {
		_ = ln.Close()
		fmt.Println("HTTP 端口", addr, "可用")
	}
	return nil
}
