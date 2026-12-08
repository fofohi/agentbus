package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// runLS 打印派单台账（新到旧），hub 在线时附带 Antigravity 实时会话。
func runLS(cfgFlag, taskFilter string) error {
	reapStaleEntries()
	_ = cfgFlag
	entries, err := loadLedger()
	if err != nil {
		return err
	}
	taskDir := ""
	if taskFilter != "" {
		taskAbs, err := filepath.Abs(taskFilter)
		if err != nil {
			return err
		}
		taskDir = filepath.Dir(taskAbs)
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].StartedAt > entries[j].StartedAt })
	fmt.Println("派单台账（新到旧）:")
	shown := 0
	for _, e := range entries {
		if taskDir != "" && !strings.EqualFold(filepath.Dir(e.Task), taskDir) {
			continue
		}
		shown++
		fmt.Printf("  %s  %-10s %-8s %s  %s\n", e.ID, e.Member, e.Status, e.StartedAt, e.TaskName)
		if e.Error != "" {
			fmt.Println("      备注:", truncate(e.Error, 80))
		}
	}
	if shown == 0 {
		fmt.Println("  (无记录)")
	}
	if taskDir != "" {
		fmt.Println("  (过滤目录:", taskDir+")")
	}
	fmt.Println()
	hub, _ := findLiveHub()
	if hub == nil {
		fmt.Println("Antigravity 实时会话: hub 离线（请先打开 Antigravity）")
		return nil
	}
	data, err := callLanguageServer(hub.HTTPPort, hub.CSRFToken, "GetAllCascadeTrajectories", map[string]any{}, 5*time.Second)
	if err != nil {
		fmt.Println("Antigravity 实时会话: 获取失败:", err)
		return nil
	}
	trajs := parseTrajectories(data)
	fmt.Printf("Antigravity 实时会话 (%d 条):\n", len(trajs))
	for _, t := range trajs {
		fmt.Printf("  [%s] %s 步数=%s %s\n", t.Status, truncate(t.Title, 50), t.StepCount, t.ID)
	}
	return nil
}

// runStatus 按台账 ID / 会话 ID / ID 前缀查一条派单并展示详情。
func runStatus(cfgFlag, id string) error {
	reapStaleEntries()
	entries, err := loadLedger()
	if err != nil {
		return err
	}
	var found *LedgerEntry
	for i := range entries {
		e := &entries[i]
		if strings.EqualFold(e.ID, id) || strings.EqualFold(e.ConversationID, id) || strings.HasPrefix(e.ID, id) {
			found = e
			break
		}
	}
	if found == nil {
		return fmt.Errorf("未找到记录: %s", id)
	}
	fmt.Printf("ID:       %s\n", found.ID)
	fmt.Printf("成员:     %s\n", found.Member)
	fmt.Printf("驱动:     %s\n", found.Driver)
	fmt.Printf("任务:     %s\n", found.Task)
	fmt.Printf("工作区:   %s\n", found.Workspace)
	if found.Model != "" {
		fmt.Printf("模型:     %s\n", found.Model)
	}
	if found.ConversationID != "" {
		fmt.Printf("会话 ID:  %s\n", found.ConversationID)
	}
	fmt.Printf("状态:     %s\n", found.Status)
	fmt.Printf("开始:     %s\n", found.StartedAt)
	if found.FinishedAt != "" {
		fmt.Printf("完成:     %s\n", found.FinishedAt)
	}
	if found.PID > 0 {
		state := "已退出"
		if pidAlive(found.PID) {
			state = "运行中"
		}
		fmt.Printf("进程:     pid=%d (%s)\n", found.PID, state)
	}
	if found.Error != "" {
		fmt.Println("备注:", found.Error)
	}
	if found.LogPath != "" {
		if data, err := os.ReadFile(found.LogPath); err == nil {
			fmt.Println("--- 日志尾部 ---")
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			start := 0
			if len(lines) > 12 {
				start = len(lines) - 12
			}
			for _, l := range lines[start:] {
				fmt.Println("  " + l)
			}
		} else {
			fmt.Println("--- 日志不可读:", found.LogPath)
		}
	}
	if found.Driver == driverAgentAPI && found.ConversationID != "" {
		cfg, _ := loadConfigAt(cfgFlag)
		var a *AgentConfig
		if cfg != nil {
			a = cfg.findAgent(found.Member)
		}
		if a == nil || a.Entry == "" {
			fmt.Println("--- 会话详情: 找不到成员配置，无法查询")
			return nil
		}
		hub, _ := findLiveHub()
		if hub == nil {
			fmt.Println("--- 会话详情: hub 离线，无法查询")
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := buildAgentAPICmd(ctx, a, hub, "get-conversation-metadata", found.ConversationID)
		out, err := cmd.Output()
		if err != nil {
			fmt.Println("--- 会话详情获取失败:", truncate(err.Error(), 150))
			return nil
		}
		fmt.Println("--- 会话详情 ---")
		fmt.Println(truncate(string(out), 1500))
	}
	return nil
}
