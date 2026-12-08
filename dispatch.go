package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const createNoWindow = 0x08000000

// LedgerEntry 一次派单的记录，持久化在 ledger.json（完成时回写状态）。
type LedgerEntry struct {
	ID             string `json:"id"`
	Member         string `json:"member"`
	Driver         string `json:"driver"`
	Task           string `json:"task"`
	TaskName       string `json:"task_name"`
	Workspace      string `json:"workspace"`
	Model          string `json:"model"`
	ConversationID string `json:"conversation_id,omitempty"`
	PID            int    `json:"pid,omitempty"`
	LogPath        string `json:"log,omitempty"`
	Status         string `json:"status"`
	StartedAt      string `json:"started_at"`
	FinishedAt     string `json:"finished_at,omitempty"`
	Error          string `json:"error,omitempty"`
}

func loadLedger() ([]LedgerEntry, error) {
	path, err := ledgerPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []LedgerEntry
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("台账解析失败 %s: %w", path, err)
	}
	return out, nil
}

func writeLedger(entries []LedgerEntry) error {
	path, err := ledgerPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ledger-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

var ledgerMu sync.Mutex

// mutateLedger serializes read-modify-write updates in this process and across
// concurrent agentbus processes. The temp-file rename in writeLedger prevents
// readers from observing a partially written JSON document.
func mutateLedger(fn func([]LedgerEntry) ([]LedgerEntry, error)) error {
	ledgerMu.Lock()
	defer ledgerMu.Unlock()
	path, err := ledgerPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lockPath := path + ".lock"
	deadline := time.Now().Add(10 * time.Second)
	var lock *os.File
	for lock == nil {
		lock, err = os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(lock, "%d\n", os.Getpid())
			_ = lock.Sync()
			break
		}
		if !os.IsExist(err) {
			return err
		}
		if staleLedgerLock(lockPath) {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待台账锁超时: %s", lockPath)
		}
		time.Sleep(25 * time.Millisecond)
	}
	defer func() {
		_ = lock.Close()
		_ = os.Remove(lockPath)
	}()

	entries, err := loadLedger()
	if err != nil {
		return err
	}
	entries, err = fn(entries)
	if err != nil {
		return err
	}
	return writeLedger(entries)
}

func staleLedgerLock(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var pid int
	if _, err := fmt.Sscanf(string(data), "%d", &pid); err == nil && pid > 0 {
		return !pidAlive(pid)
	}
	info, err := os.Stat(path)
	return err == nil && time.Since(info.ModTime()) > 30*time.Second
}

func appendLedgerEntry(e LedgerEntry) error {
	return mutateLedger(func(entries []LedgerEntry) ([]LedgerEntry, error) {
		for i := range entries {
			if entries[i].ID == e.ID {
				entries[i] = e
				return entries, nil
			}
		}
		return append(entries, e), nil
	})
}

func reserveLedgerEntry(e *LedgerEntry) error {
	return mutateLedger(func(entries []LedgerEntry) ([]LedgerEntry, error) {
		e.ID = nextEntryID(entries, e.ID)
		return append(entries, *e), nil
	})
}

func updateLedgerEntry(id string, patch func(*LedgerEntry)) error {
	return mutateLedger(func(entries []LedgerEntry) ([]LedgerEntry, error) {
		for i := range entries {
			if entries[i].ID == id {
				patch(&entries[i])
				return entries, nil
			}
		}
		return nil, fmt.Errorf("台账条目不存在: %s", id)
	})
}

// reapStaleEntries 回收孤儿 running 记录：派单 CLI 退出后，负责回写状态的
// 后台 goroutine 会随之消失，长任务的记录会永远停在 running。每次进入
// 派单/观测/服务入口时扫一遍台账，把 PID 已死的 running 条目标为 exited。
//
// pidAliveFor 是存活检查的注入点，测试可替换为假实现。
var pidAliveFor = pidAlive

func reapStaleEntries() {
	_ = mutateLedger(func(entries []LedgerEntry) ([]LedgerEntry, error) {
		now := time.Now().Format(time.RFC3339)
		for i := range entries {
			e := &entries[i]
			if e.Status != "running" || e.PID <= 0 || pidAliveFor(e.PID) {
				continue
			}
			e.Status = "exited"
			e.FinishedAt = now
			if e.Error == "" {
				e.Error = "进程已退出，状态由回收器补写（未能确认成功或失败）"
			}
		}
		return entries, nil
	})
}

var workspaceLineRe = regexp.MustCompile(`(?i)^\s*(?:工作区|workspace)\s*[:：]\s*(.+?)\s*$`)

// parseWorkspaceFromTask 从需求文件里找"工作区:"行（支持全角/半角冒号）。
func parseWorkspaceFromTask(taskAbs string) string {
	data, err := os.ReadFile(taskAbs)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if m := workspaceLineRe.FindStringSubmatch(line); m != nil {
			return strings.Trim(m[1], "\"'")
		}
	}
	return ""
}

// resolveWorkspace 决定工作目录：--workspace 优先，其次需求文件里的工作区行，最后任务所在目录；再经过别名映射。
func resolveWorkspace(cfg *Config, taskAbs, wsArg string) (string, error) {
	ws := strings.TrimSpace(wsArg)
	if ws == "" {
		ws = parseWorkspaceFromTask(taskAbs)
	}
	if ws == "" {
		ws = filepath.Dir(taskAbs)
	}
	abs, err := filepath.Abs(ws)
	if err == nil {
		ws = abs
	}
	if cfg != nil && len(cfg.WorkspaceAliases) > 0 {
		for from, to := range cfg.WorkspaceAliases {
			if strings.EqualFold(from, ws) {
				ws = to
				break
			}
		}
	}
	return filepath.Abs(ws)
}

// trimExt 去掉文件名扩展名。
func trimExt(name string) string {
	return strings.TrimSuffix(name, filepath.Ext(name))
}

// buildDispatchPrompt 组装派单提示词：说明读哪个需求、在哪工作、产出写哪、别碰其他文件。
func buildDispatchPrompt(taskAbs, workspace, output string) string {
	return fmt.Sprintf("阅读 %s 并执行。\n工作目录: %s\n产出只写: %s\n不得修改其他文件。", taskAbs, workspace, output)
}

var conversationIDRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// nextEntryID 基于时间戳生成唯一台账 ID，冲突时加序号后缀。
func nextEntryID(entries []LedgerEntry, base string) string {
	ids := map[string]bool{}
	for _, e := range entries {
		ids[e.ID] = true
	}
	id := base
	for i := 2; ids[id]; i++ {
		id = fmt.Sprintf("%s-%d", base, i)
	}
	return id
}

// dispatchTask 执行一次派单：校验成员、确定工作区与产出路径、按驱动派单、写台账、刷新任务目录的状态.md。
func dispatchTask(cfg *Config, member, taskArg, workspaceArg, model string, dryRun bool) (*LedgerEntry, error) {
	if cfg == nil {
		return nil, fmt.Errorf("配置为空")
	}
	reapStaleEntries()
	a := cfg.findAgent(member)
	if a == nil {
		return nil, fmt.Errorf("未配置的成员: %s（运行 agentbus init 或手动编辑 config.json 添加）", member)
	}
	if !a.Enabled {
		return nil, fmt.Errorf("成员 %s 未启用（driver=%s）。在 config.json 中把 enabled 改为 true 即可启用", a.Name, a.Driver)
	}
	if a.Driver == driverWatcher {
		return nil, fmt.Errorf("成员 %s 是在线成员（file-watcher），无法被程序唤醒派单；群聊留言请走 agentbus room post，等待其人工上线", a.Name)
	}
	if a.Driver != driverAgentAPI && a.Driver != driverOneshot {
		return nil, fmt.Errorf("未知驱动: %s", a.Driver)
	}

	taskAbs, err := filepath.Abs(taskArg)
	if err != nil {
		return nil, err
	}
	if !pathExists(taskAbs) {
		return nil, fmt.Errorf("任务文件不存在: %s", taskAbs)
	}
	taskInfo, err := os.Stat(taskAbs)
	if err != nil {
		return nil, fmt.Errorf("无法读取任务文件 %s: %w", taskAbs, err)
	}
	if !taskInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("任务路径必须是普通文件: %s", taskAbs)
	}
	taskFile, err := os.Open(taskAbs)
	if err != nil {
		return nil, fmt.Errorf("无法打开任务文件 %s: %w", taskAbs, err)
	}
	_ = taskFile.Close()

	workspace, err := resolveWorkspace(cfg, taskAbs, workspaceArg)
	if err != nil {
		return nil, fmt.Errorf("无法解析工作区路径: %w", err)
	}
	workspaceInfo, err := os.Stat(workspace)
	if err != nil {
		return nil, fmt.Errorf("工作区不存在或不可访问: %s: %w", workspace, err)
	}
	if !workspaceInfo.IsDir() {
		return nil, fmt.Errorf("工作区必须是目录: %s", workspace)
	}
	output := filepath.Join(filepath.Dir(taskAbs), "方案-"+strings.ToLower(a.Name)+".md")
	prompt := buildDispatchPrompt(taskAbs, workspace, output)
	title := "agentbus-" + trimExt(filepath.Base(taskAbs)) + "-" + strings.ToLower(a.Name)

	now := time.Now()
	entry := &LedgerEntry{
		ID:        now.Format("20060102-150405.000000000") + "-" + strings.ToLower(a.Name),
		Member:    a.Name,
		Driver:    a.Driver,
		Task:      taskAbs,
		TaskName:  filepath.Base(taskAbs),
		Workspace: workspace,
		Model:     model,
		Status:    "dispatching",
		StartedAt: now.Format(time.RFC3339),
	}
	if !dryRun {
		if err := reserveLedgerEntry(entry); err != nil {
			return nil, fmt.Errorf("无法预留派单台账记录，未启动成员: %w", err)
		}
	}

	var result *LedgerEntry
	switch a.Driver {
	case driverAgentAPI:
		result = dispatchViaAgentAPI(a, entry, prompt, title, dryRun)
	case driverOneshot:
		result = dispatchViaOneshot(a, entry, workspace, prompt, dryRun)
	default:
		return nil, fmt.Errorf("未知驱动: %s", a.Driver)
	}
	if result != nil && result.Status == "failed" {
		return result, fmt.Errorf("派单失败: %s", result.Error)
	}
	if result != nil {
		if !dryRun {
			if err := pruneLogs(); err != nil {
				fmt.Println("日志清理提示:", err)
			}
		}
		if err := writeStateMD(result.Task); err != nil {
			return result, fmt.Errorf("派单已记录，但刷新状态文件失败: %w", err)
		}
	}
	return result, nil
}

// dispatchViaAgentAPI 经 Antigravity hub 新建会话派单，从输出中提取会话 UUID。
func dispatchViaAgentAPI(a *AgentConfig, entry *LedgerEntry, prompt, title string, dryRun bool) *LedgerEntry {
	args := []string{"new-conversation"}
	if entry.Model != "" {
		args = append(args, "--model="+entry.Model)
	}
	args = append(args, "--title="+title, prompt)
	fmt.Println("派单命令: cmd /c", a.Entry, strings.Join(args, " "))
	if dryRun {
		entry.Status = "dry-run"
		return entry
	}
	hub, _ := findLiveHub()
	if hub == nil {
		entry.Status = "failed"
		entry.Error = "Antigravity hub 离线，请先打开 Antigravity"
		entry.FinishedAt = time.Now().Format(time.RFC3339)
		if saveErr := appendLedgerEntry(*entry); saveErr != nil {
			entry.Error += "; 台账写入失败: " + saveErr.Error()
		}
		return entry
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := buildAgentAPICmd(ctx, a, hub, args...)
	out, err := cmd.CombinedOutput()
	text := string(out)
	if err != nil {
		entry.Status = "failed"
		entry.Error = truncate(strings.TrimSpace(err.Error()+" "+text), 500)
		entry.FinishedAt = time.Now().Format(time.RFC3339)
		if saveErr := appendLedgerEntry(*entry); saveErr != nil {
			entry.Error += "; 台账写入失败: " + saveErr.Error()
		}
		return entry
	}
	if m := conversationIDRe.FindString(text); m != "" {
		entry.ConversationID = m
	} else {
		entry.Status = "failed"
		entry.Error = "命令成功但未返回可识别的会话 ID: " + truncate(strings.TrimSpace(text), 300)
	}
	entry.FinishedAt = time.Now().Format(time.RFC3339)
	if err := appendLedgerEntry(*entry); err != nil {
		entry.Status = "failed"
		entry.Error = "会话已创建，但台账写入失败: " + err.Error()
	}
	return entry
}

// dispatchViaOneshot 后台启动一次性 CLI，输出重定向到日志文件，记录 PID 并在结束时回写台账。
func dispatchViaOneshot(a *AgentConfig, entry *LedgerEntry, workspace, prompt string, dryRun bool) *LedgerEntry {
	cmd, err := buildOneshotCmd(a, map[string]string{
		"prompt":    prompt,
		"workspace": workspace,
		"task":      entry.Task,
	})
	if err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		entry.FinishedAt = time.Now().Format(time.RFC3339)
		if saveErr := appendLedgerEntry(*entry); saveErr != nil {
			entry.Error += "; 台账写入失败: " + saveErr.Error()
		}
		return entry
	}
	fmt.Println("派单命令:", cmd.Path, strings.Join(cmd.Args[1:], " "))
	if dryRun {
		entry.Status = "dry-run"
		return entry
	}
	logDir, err := logsDir()
	if err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		entry.FinishedAt = time.Now().Format(time.RFC3339)
		if saveErr := appendLedgerEntry(*entry); saveErr != nil {
			entry.Error += "; 台账写入失败: " + saveErr.Error()
		}
		return entry
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		entry.FinishedAt = time.Now().Format(time.RFC3339)
		if saveErr := appendLedgerEntry(*entry); saveErr != nil {
			entry.Error += "; 台账写入失败: " + saveErr.Error()
		}
		return entry
	}
	logPath := filepath.Join(logDir, entry.ID+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		entry.Status = "failed"
		entry.Error = err.Error()
		entry.FinishedAt = time.Now().Format(time.RFC3339)
		if saveErr := appendLedgerEntry(*entry); saveErr != nil {
			entry.Error += "; 台账写入失败: " + saveErr.Error()
		}
		return entry
	}
	entry.LogPath = logPath
	entry.Status = "running"
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Dir = workspace
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		entry.Status = "failed"
		entry.Error = err.Error()
		entry.FinishedAt = time.Now().Format(time.RFC3339)
		if saveErr := appendLedgerEntry(*entry); saveErr != nil {
			entry.Error += "; 台账写入失败: " + saveErr.Error()
		}
		return entry
	}
	entry.PID = cmd.Process.Pid
	if err := appendLedgerEntry(*entry); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = logFile.Close()
		entry.Status = "failed"
		entry.FinishedAt = time.Now().Format(time.RFC3339)
		entry.Error = "进程已启动但无法写入台账，已终止以避免失管: " + err.Error()
		return entry
	}

	go func() {
		waitErr := cmd.Wait()
		logFile.Close()
		status := "finished"
		errText := ""
		if waitErr != nil {
			status = "failed"
			errText = waitErr.Error()
		}
		finished := time.Now().Format(time.RFC3339)
		if err := updateLedgerEntry(entry.ID, func(e *LedgerEntry) {
			e.Status = status
			e.FinishedAt = finished
			if errText != "" {
				e.Error = errText
			}
		}); err != nil {
			fmt.Fprintf(os.Stderr, "无法回写派单 %s 的结束状态: %v\n", entry.ID, err)
		}
	}()
	return entry
}

// mdCell 截断长文本并转义竖线，避免破坏 markdown 表格。
func mdCell(s string) string {
	r := []rune(s)
	if len(r) > 80 {
		s = string(r[:80]) + "…"
	}
	return strings.ReplaceAll(s, "|", "\\|")
}

// writeStateMD 重写任务目录下的 状态.md：本任务的派单台账，外加 hub 在线时的 Antigravity 实时会话。
func writeStateMD(taskPath string) error {
	taskAbs, err := filepath.Abs(taskPath)
	if err != nil {
		return err
	}
	taskDir := filepath.Dir(taskAbs)
	var b strings.Builder
	b.WriteString("# " + filepath.Base(taskDir) + " 状态\n\n")
	b.WriteString("_AgentBus 更新于 " + time.Now().Format("2006-01-02 15:04:05") + "_\n\n")
	b.WriteString("## 派单台账\n\n")
	entries, err := loadLedger()
	if err != nil {
		return err
	}
	var mine []LedgerEntry
	for _, e := range entries {
		if strings.EqualFold(filepath.Dir(e.Task), taskDir) {
			mine = append(mine, e)
		}
	}
	if len(mine) == 0 {
		b.WriteString("(暂无派单)\n")
	} else {
		sort.SliceStable(mine, func(i, j int) bool { return mine[i].StartedAt > mine[j].StartedAt })
		b.WriteString("| ID | 成员 | 状态 | 开始 | 完成 | 备注 |\n")
		b.WriteString("|---|---|---|---|---|---|\n")
		for _, e := range mine {
			note := e.Error
			if note == "" {
				note = e.ConversationID
			}
			b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s | %s |\n", e.ID, e.Member, e.Status, e.StartedAt, e.FinishedAt, mdCell(note)))
		}
	}
	b.WriteString("\n## Antigravity 实时会话\n\n")
	if hub, _ := findLiveHub(); hub != nil {
		data, err := callLanguageServer(hub.HTTPPort, hub.CSRFToken, "GetAllCascadeTrajectories", map[string]any{}, 5*time.Second)
		if err != nil {
			b.WriteString("(hub 不可达: " + err.Error() + ")\n")
		} else {
			trajs := parseTrajectories(data)
			if len(trajs) == 0 {
				b.WriteString("(无会话)\n")
			} else {
				b.WriteString("| 标题 | 状态 | 步数 | 工作区 |\n")
				b.WriteString("|---|---|---|---|\n")
				for _, t := range trajs {
					b.WriteString(fmt.Sprintf("| %s | %s | %s | %s |\n", mdCell(t.Title), mdCell(t.Status), mdCell(t.StepCount), mdCell(t.Workspace)))
				}
			}
		}
	} else {
		b.WriteString("(hub 离线，请先打开 Antigravity)\n")
	}
	return os.WriteFile(filepath.Join(taskDir, "状态.md"), []byte(b.String()), 0o644)
}

const logRetentionDays = 30

// pruneLogs removes logs older than 30 days. Logs belonging to a live running
// dispatch are retained even when their age exceeds the retention window.
func pruneLogs() error {
	dir, err := logsDir()
	if err != nil {
		return err
	}
	entries, err := loadLedger()
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for _, e := range entries {
		if e.Status == "running" && e.PID > 0 && pidAlive(e.PID) && e.LogPath != "" {
			p, _ := filepath.Abs(e.LogPath)
			active[strings.ToLower(p)] = true
		}
	}
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	cutoff := time.Now().AddDate(0, 0, -logRetentionDays)
	for _, f := range files {
		if f.IsDir() || strings.ToLower(filepath.Ext(f.Name())) != ".log" {
			continue
		}
		path := filepath.Join(dir, f.Name())
		abs, _ := filepath.Abs(path)
		if active[strings.ToLower(abs)] {
			continue
		}
		info, err := f.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("清理旧日志 %s: %w", path, err)
			}
		}
	}
	return nil
}

// runDispatch 是 CLI 包装：执行派单并打印摘要。
func runDispatch(cfgFlag, member, task, workspace, model string, dryRun bool) error {
	cfg, err := loadConfigAt(cfgFlag)
	if err != nil {
		return err
	}
	entry, derr := dispatchTask(cfg, member, task, workspace, model, dryRun)
	if entry != nil {
		fmt.Println()
		fmt.Printf("派单记录: id=%s 成员=%s 状态=%s\n", entry.ID, entry.Member, entry.Status)
		if entry.ConversationID != "" {
			fmt.Println("会话 ID:", entry.ConversationID)
		}
		if entry.Status == "running" {
			fmt.Println("进程已在后台运行，可用 agentbus status", entry.ID, "查看日志与状态")
		}
	}
	return derr
}
