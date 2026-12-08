package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// roomState 房间持久化状态：collab 目录 <任务>/rooms/<房名>.state.json。
type roomState struct {
	Room      string                 `json:"room"`
	Task      string                 `json:"task"`
	Members   []string               `json:"members"`
	Muted     map[string]bool        `json:"muted,omitempty"`
	Closed    bool                   `json:"closed"`
	Rounds    int                    `json:"rounds"`
	Budget    int                    `json:"budget"`
	ConvIDs   map[string]string      `json:"conv_ids,omitempty"`
	Pending   map[string]roomPending `json:"pending,omitempty"`
	Summary   string                 `json:"summary,omitempty"`
	ReshelfAt int                    `json:"reshelf_at,omitempty"`
	Updated   string                 `json:"updated"`
}

type roomPending struct {
	ConversationID  string `json:"conversation_id"`
	StartedAt       string `json:"started_at"`
	BeforeSteps     int    `json:"before_steps,omitempty"`
	BeforeReplyHash string `json:"before_reply_hash,omitempty"`
	State           string `json:"state"`
	CompletedAt     string `json:"completed_at,omitempty"`
	ReplyHash       string `json:"reply_hash,omitempty"`
	ReplyText       string `json:"reply_text,omitempty"`
}

// roomRef CLI/TUI 列表用的一行房间索引。
type roomRef struct {
	Task    string     `json:"task"`
	Room    string     `json:"room"`
	TaskDir string     `json:"task_dir"`
	State   *roomState `json:"state,omitempty"`
}

func roomDirFor(taskDir string) string {
	return filepath.Join(taskDir, "rooms")
}

func roomTranscriptPath(taskDir, room string) string {
	return filepath.Join(roomDirFor(taskDir), room+".md")
}

func roomStatePath(taskDir, room string) string {
	return filepath.Join(roomDirFor(taskDir), room+".state.json")
}

// sanitizeRoomName 拒绝会破坏文件路径的房间名。
func sanitizeRoomName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("房间名不能为空")
	}
	for _, r := range name {
		if strings.ContainsRune(`/\:*?"<>|`, r) {
			return fmt.Errorf("房间名不能包含字符 %q", r)
		}
	}
	return nil
}

// resolveTaskDir 任务参数可为目录或目录内文件；空串表示当前目录。
func resolveTaskDir(taskArg string) (string, error) {
	base := taskArg
	if strings.TrimSpace(base) == "" {
		d, err := os.Getwd()
		if err != nil {
			return "", err
		}
		base = d
	}
	abs, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("任务目录不存在: %s", abs)
	}
	if !info.IsDir() {
		abs = filepath.Dir(abs)
	}
	return abs, nil
}

func loadRoomState(taskDir, room string) (*roomState, error) {
	data, err := os.ReadFile(roomStatePath(taskDir, room))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("房间不存在: %s（先 agentbus room create）", room)
		}
		return nil, err
	}
	var st roomState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("房间状态解析失败 %s: %w", roomStatePath(taskDir, room), err)
	}
	if st.Muted == nil {
		st.Muted = map[string]bool{}
	}
	if st.ConvIDs == nil {
		st.ConvIDs = map[string]string{}
	}
	if st.Pending == nil {
		st.Pending = map[string]roomPending{}
	}
	if st.Budget <= 0 {
		st.Budget = 6
	}
	return &st, nil
}

func saveRoomState(st *roomState) error {
	st.Updated = time.Now().Format(time.RFC3339)
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(roomStatePath(st.Task, st.Room)), 0o755); err != nil {
		return err
	}
	return os.WriteFile(roomStatePath(st.Task, st.Room), append(data, 0x0A), 0o644)
}

// appendTranscript 以追加方式写一行转写记录（房间讨论的唯一事实源）。
func appendTranscript(taskDir, room, from, content string) error {
	path := roomTranscriptPath(taskDir, room)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	line := fmt.Sprintf("[%s] %s: %s\n", time.Now().Format("15:04"), from, content)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(line)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func readTranscript(taskDir, room string) (string, error) {
	data, err := os.ReadFile(roomTranscriptPath(taskDir, room))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// roomPromptContext sends the shared transcript itself to each CLI. A file
// path alone is insufficient because some members (notably Antigravity's
// hub-created conversations) do not share the AgentBus task directory.
func roomPromptContext(taskDir, room string) (string, error) {
	transcript, err := readTranscript(taskDir, room)
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(transcript, "\n") {
		transcript += "\n"
	}
	return fmt.Sprintf("共享房间唯一转写文件：%s\n以下是派发时的完整房间转写快照：\n--- 房间转写开始 ---\n%s--- 房间转写结束 ---\nAgentBus 会把你的回复追加到同一份房间转写；请直接回复结论，不要尝试读写房间文件。", roomTranscriptPath(taskDir, room), transcript), nil
}

func isRoomMember(st *roomState, name string) bool {
	for _, m := range st.Members {
		if strings.EqualFold(m, name) {
			return true
		}
	}
	return false
}

func isRoomMuted(st *roomState, name string) bool {
	for k, v := range st.Muted {
		if v && strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

var mentionRe = regexp.MustCompile(`@([A-Za-z0-9_\x{4e00}-\x{9fff}\-]+)`)

// parseMentions 解析消息里 @ 到且已在 config 配置的成员，去重并保持出现顺序。
func parseMentions(cfg *Config, content string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range mentionRe.FindAllStringSubmatch(content, -1) {
		name := m[1]
		key := strings.ToLower(name)
		if seen[key] || cfg.findAgent(name) == nil {
			continue
		}
		seen[key] = true
		out = append(out, name)
	}
	return out
}

// hasQuietWord 判断内容里是否出现闭麦词（STOP / 同意 / ✅ 等）。
func hasQuietWord(cfg *Config, content string) bool {
	for _, w := range cfg.Room.QuietWords {
		if w != "" && strings.Contains(content, w) {
			return true
		}
	}
	return false
}

// roomCreate 在任务目录 rooms/ 子目录下创建房间。
func roomCreate(cfg *Config, taskArg, room string) error {
	if err := sanitizeRoomName(room); err != nil {
		return err
	}
	taskDir, err := resolveTaskDir(taskArg)
	if err != nil {
		return err
	}
	if _, err := os.Stat(roomStatePath(taskDir, room)); err == nil {
		return fmt.Errorf("房间已存在: %s", room)
	}
	budget := cfg.Room.Budget
	if budget <= 0 {
		budget = 6
	}
	st := &roomState{
		Room:    room,
		Task:    taskDir,
		Members: []string{},
		Muted:   map[string]bool{},
		Budget:  budget,
		ConvIDs: map[string]string{},
		Pending: map[string]roomPending{},
	}
	if err := saveRoomState(st); err != nil {
		return err
	}
	if err := appendTranscript(taskDir, room, "系统", "房间创建，等待成员加入"); err != nil {
		return err
	}
	fmt.Printf("房间已创建: %s/%s\n  转写: %s\n  状态: %s\n", filepath.Base(taskDir), room, roomTranscriptPath(taskDir, room), roomStatePath(taskDir, room))
	return nil
}

// roomJoin 把已配置成员加入房间。
func roomJoin(cfg *Config, taskArg, room, member string) error {
	member = strings.TrimPrefix(member, "@")
	taskDir, err := resolveTaskDir(taskArg)
	if err != nil {
		return err
	}
	st, err := loadRoomState(taskDir, room)
	if err != nil {
		return err
	}
	a := cfg.findAgent(member)
	if a == nil {
		return fmt.Errorf("未配置的成员: %s", member)
	}
	for _, m := range st.Members {
		if strings.EqualFold(m, a.Name) {
			fmt.Printf("%s 已在房间 %s 中\n", a.Name, room)
			return nil
		}
	}
	st.Members = append(st.Members, a.Name)
	if err := saveRoomState(st); err != nil {
		return err
	}
	if err := appendTranscript(taskDir, room, "系统", a.Name+" 加入房间"); err != nil {
		return err
	}
	fmt.Printf("%s 已加入房间 %s\n", a.Name, room)
	return nil
}

// roomPost 手动往房间注入一条消息并路由唤醒目标成员。
func roomPost(cfg *Config, taskDir, room, from, content string, extraTargets []string) error {
	content = strings.TrimSpace(content)
	if content == "" {
		return fmt.Errorf("消息内容不能为空")
	}
	if _, err := loadRoomState(taskDir, room); err != nil {
		return err
	}
	if err := appendTranscript(taskDir, room, from, content); err != nil {
		return err
	}
	fmt.Printf("[%s] %s: %s\n", time.Now().Format("15:04"), from, content)
	var targets []string
	seen := map[string]bool{}
	add := func(name string) {
		name = strings.TrimPrefix(name, "@")
		key := strings.ToLower(name)
		if seen[key] || name == "" {
			return
		}
		seen[key] = true
		targets = append(targets, name)
	}
	for _, t := range extraTargets {
		add(t)
	}
	for _, t := range parseMentions(cfg, content) {
		add(t)
	}
	if _, err := routeRoom(cfg, taskDir, room, from, content, targets, 0); err != nil {
		return err
	}
	return nil
}

// roomChainDepthLimit 限制自动接续深度，防止成员互相 ping-pong 刷爆预算。
const roomChainDepthLimit = 30

// routeRoom 把一条消息路由给目标成员，并按回复中的 @ 自动接续（深度受限）。
func routeRoom(cfg *Config, taskDir, room, speaker, content string, targets []string, depth int) (*roomState, error) {
	if depth > roomChainDepthLimit {
		return nil, fmt.Errorf("对话链深度超过上限 %d，停止自动接续（可人工 room post 继续）", roomChainDepthLimit)
	}
	st, err := loadRoomState(taskDir, room)
	if err != nil {
		return nil, err
	}
	for i, target := range targets {
		if i > 0 {
			st, err = loadRoomState(taskDir, room)
			if err != nil {
				return nil, err
			}
		}
		if st.Closed {
			return st, nil
		}
		if strings.EqualFold(target, speaker) {
			continue
		}
		if !isRoomMember(st, target) {
			sysNote(taskDir, room, fmt.Sprintf("被 @ 的 %s 不在房间成员中，已忽略", target))
			continue
		}
		if isRoomMuted(st, target) {
			fmt.Printf("%s 已闭麦，跳过唤醒\n", target)
			continue
		}
		if st.Rounds >= st.Budget {
			st.Closed = true
			if err := saveRoomState(st); err != nil {
				return nil, err
			}
			sysNote(taskDir, room, fmt.Sprintf("轮次预算用尽（%d/%d），闭麦，等人收尾（agentbus converge）", st.Rounds, st.Budget))
			return st, nil
		}
		a := cfg.findAgent(target)
		if a == nil {
			sysNote(taskDir, room, fmt.Sprintf("成员 %s 未配置，已忽略", target))
			continue
		}
		fmt.Printf("本操作将消耗 %s 1 次请求\n", a.Name)
		switch a.Driver {
		case driverWatcher:
			sysNote(taskDir, room, fmt.Sprintf("%s 不在线（需人工上线），留言已写入转写，等人查看", a.Name))
		case driverOneshot:
			if err := wakeOneshot(cfg, taskDir, room, a, speaker, content, depth); err != nil {
				sysNote(taskDir, room, fmt.Sprintf("唤醒 %s 失败: %s", a.Name, truncate(err.Error(), 300)))
			}
		case driverAgentAPI:
			if err := wakeAgentAPI(cfg, taskDir, room, a, speaker, content); err != nil {
				sysNote(taskDir, room, fmt.Sprintf("唤醒 %s 失败: %s", a.Name, truncate(err.Error(), 300)))
			}
		default:
			fmt.Printf("成员 %s 驱动未知（%s），跳过唤醒\n", a.Name, a.Driver)
		}
	}
	return st, nil
}

// sysNote 写一条系统备注进转写并打印到终端。
func sysNote(taskDir, room, content string) {
	_ = appendTranscript(taskDir, room, "系统", content)
	fmt.Println("[系统] " + content)
}

// wakeOneshot 同步唤醒 oneshot 成员，回复写入转写，并按回复中的 @ 自动接续链路。
func wakeOneshot(cfg *Config, taskDir, room string, a *AgentConfig, speaker, content string, depth int) error {
	st, err := loadRoomState(taskDir, room)
	if err != nil {
		return err
	}
	sharedContext, err := roomPromptContext(taskDir, room)
	if err != nil {
		return err
	}
	prompt := fmt.Sprintf("你正以成员 %s 的身份参与群聊房间 %s。\n新消息 [%s %s: %s]\n\n%s\n\n回复要求：以 @成员名 寻址需要回应的成员；回复 同意 或 STOP 表示你不再发言；只输出回复内容本身。",
		a.Name, room, time.Now().Format("15:04"), speaker, content, sharedContext)
	st.Rounds++
	if err := saveRoomState(st); err != nil {
		return err
	}
	reply, err := runOneshotSync(a, prompt, taskDir, 10*time.Minute)
	st, errReload := loadRoomState(taskDir, room)
	if errReload != nil {
		return errReload
	}
	if err != nil {
		sysNote(taskDir, room, a.Name+" 唤醒失败: "+truncate(err.Error(), 200))
		_ = saveRoomState(st)
		return err
	}
	if strings.TrimSpace(reply) == "" {
		sysNote(taskDir, room, a.Name+" 没有回复内容")
		_ = saveRoomState(st)
		return nil
	}
	if err := appendTranscript(taskDir, room, a.Name, reply); err != nil {
		return err
	}
	fmt.Printf("[%s] %s: %s\n", time.Now().Format("15:04"), a.Name, reply)
	if hasQuietWord(cfg, reply) {
		st.Muted[a.Name] = true
		fmt.Printf("%s 闭麦（回复包含闭麦词）\n", a.Name)
	}
	if cfg.Room.ReshelfRounds > 0 && st.Rounds%cfg.Room.ReshelfRounds == 0 && st.ReshelfAt != st.Rounds {
		if err := doReshelf(cfg, taskDir, room, st); err != nil {
			fmt.Printf("换代失败: %v\n", err)
		}
	}
	if err := saveRoomState(st); err != nil {
		return err
	}
	_, err = routeRoom(cfg, taskDir, room, a.Name, reply, parseMentions(cfg, reply), depth+1)
	return err
}

// wakeAgentAPI 向 Antigravity 会话注入新消息；回复异步，由 room sync 回收。
func wakeAgentAPI(cfg *Config, taskDir, room string, a *AgentConfig, speaker, content string) error {
	hub, _ := findLiveHub()
	if hub == nil {
		return fmt.Errorf("Antigravity hub 离线，无法唤醒 %s", a.Name)
	}
	st, err := loadRoomState(taskDir, room)
	if err != nil {
		return err
	}
	if pending, ok := st.Pending[a.Name]; ok && (pending.State == "sending" || pending.State == "waiting") {
		return fmt.Errorf("%s 在此房间仍有待处理回复；先运行 room sync，确认空闲后再 @ 继续", a.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	convID := st.ConvIDs[a.Name]
	freshConversation := convID == ""
	sharedContext, err := roomPromptContext(taskDir, room)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("房间新消息：[%s] %s: %s\n回复请以 @寻址，同意/STOP 则闭麦。\n\n%s", time.Now().Format("15:04"), speaker, content, sharedContext)
	if convID == "" {
		title := "agentbus-room-" + strings.ToLower(room) + "-" + strings.ToLower(a.Name)
		initPrompt := fmt.Sprintf("你正以成员 %s 的身份参与群聊房间 %s。\n%s\n回复请以 @成员名 寻址；回复 同意 或 STOP 表示闭麦。只输出回复内容本身。", a.Name, room, msg)
		out, err := buildAgentAPICmd(ctx, a, hub, "new-conversation", "--title="+title, initPrompt).CombinedOutput()
		if err != nil {
			return fmt.Errorf("新建会话失败: %v %s", err, truncate(string(out), 200))
		}
		m := conversationIDRe.FindString(string(out))
		if m == "" {
			return fmt.Errorf("新建会话输出中未找到会话 ID: %s", truncate(string(out), 200))
		}
		convID = m
		st.ConvIDs[a.Name] = convID
		if err := saveRoomState(st); err != nil {
			return err
		}
	}
	beforeSteps := 0
	beforeReplyHash := ""
	if freshConversation {
		beforeSteps = -1
	} else {
		if data, err := callLanguageServer(hub.HTTPPort, hub.CSRFToken, "GetAllCascadeTrajectories", map[string]any{}, 5*time.Second); err == nil {
			for _, tr := range parseTrajectories(data) {
				if tr.ID == convID {
					beforeSteps, _ = strconv.Atoi(tr.StepCount)
					break
				}
			}
		}
		if markdown, err := trajectoryMarkdown(hub.HTTPPort, hub.CSRFToken, convID); err == nil {
			beforeReplyHash = roomTextHash(markdown)
		}
	}
	st.Rounds++
	st.Pending[a.Name] = roomPending{ConversationID: convID, StartedAt: time.Now().Format(time.RFC3339), BeforeSteps: beforeSteps, BeforeReplyHash: beforeReplyHash, State: "sending"}
	if err := saveRoomState(st); err != nil {
		return err
	}
	if !freshConversation {
		out, err := buildAgentAPICmd(ctx, a, hub, "send-message", convID, msg).CombinedOutput()
		if err != nil {
			pending := st.Pending[a.Name]
			pending.State = "failed"
			st.Pending[a.Name] = pending
			_ = saveRoomState(st)
			return fmt.Errorf("注入消息失败: %v %s", err, truncate(string(out), 200))
		}
	}
	pending := st.Pending[a.Name]
	pending.State = "waiting"
	st.Pending[a.Name] = pending
	if err := saveRoomState(st); err != nil {
		return err
	}
	fmt.Printf("已注入会话 %s（回复处理中；完成后运行 agentbus room sync %s）\n", convID, room)
	return nil
}

var conversationHeadingRe = regexp.MustCompile(`^(#{2,6})\s+(.+?)\s*#*\s*$`)

func roomTextHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func latestAgentReply(markdown string) (string, error) {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	type section struct {
		start, end int
		role       string
	}
	var sections []section
	for i, line := range lines {
		m := conversationHeadingRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		label := strings.ToLower(strings.TrimSpace(m[2]))
		label = strings.TrimSuffix(label, ":")
		role := ""
		switch label {
		case "user", "user input", "prompt":
			role = "user"
		case "assistant", "assistant response", "planner response", "model response", "agent response":
			role = "agent"
		}
		if role == "" {
			continue
		}
		if len(sections) > 0 {
			sections[len(sections)-1].end = i
		}
		sections = append(sections, section{start: i + 1, end: len(lines), role: role})
	}
	latestAgent, latestUser := -1, -1
	for i, s := range sections {
		if s.role == "agent" {
			latestAgent = i
		}
		if s.role == "user" {
			latestUser = i
		}
	}
	if latestAgent < 0 || latestAgent < latestUser {
		return "", fmt.Errorf("导出中没有找到最新用户输入之后的助手回复")
	}
	s := sections[latestAgent]
	reply := strings.TrimSpace(strings.Join(lines[s.start:s.end], "\n"))
	if reply == "" {
		return "", fmt.Errorf("最新助手回复为空")
	}
	return reply, nil
}

// syncRoom polls Antigravity state, exports the finished conversation, appends
// only the new assistant turn, then applies room @ routing and quiet words.
func syncRoom(cfg *Config, taskDir, room string) error {
	st, err := loadRoomState(taskDir, room)
	if err != nil {
		return err
	}
	active := false
	for _, p := range st.Pending {
		if p.State == "waiting" || p.State == "sending" || p.State == "idle-unparsed" || p.State == "delivering" {
			active = true
			break
		}
	}
	if !active {
		fmt.Println("没有等待观测的 Antigravity 回复")
		return nil
	}
	hub, _ := findLiveHub()
	if hub == nil {
		return fmt.Errorf("Antigravity hub 离线，暂时无法同步房间状态")
	}
	data, err := callLanguageServer(hub.HTTPPort, hub.CSRFToken, "GetAllCascadeTrajectories", map[string]any{}, 5*time.Second)
	if err != nil {
		return fmt.Errorf("读取 Antigravity 会话状态失败: %w", err)
	}
	byID := map[string]Trajectory{}
	for _, tr := range parseTrajectories(data) {
		byID[tr.ID] = tr
	}
	type completedReply struct{ member, reply, hash string }
	var completed []completedReply
	for member, p := range st.Pending {
		if p.State != "waiting" && p.State != "sending" && p.State != "idle-unparsed" && p.State != "delivering" {
			continue
		}
		if p.State == "delivering" {
			completed = append(completed, completedReply{member, p.ReplyText, p.ReplyHash})
			continue
		}
		if p.State != "idle-unparsed" {
			tr, ok := byID[p.ConversationID]
			if !ok || !strings.Contains(strings.ToUpper(tr.Status), "IDLE") {
				continue
			}
			steps, parseErr := strconv.Atoi(tr.StepCount)
			if parseErr != nil || steps <= p.BeforeSteps {
				continue
			}
		}
		if p.BeforeReplyHash == "" && p.BeforeSteps >= 0 {
			p.State = "idle-unparsed"
			st.Pending[member] = p
			fmt.Printf("%s: 会话已空闲，但缺少基线转写，无法安全识别新增回复\n", member)
			continue
		}
		markdown, err := trajectoryMarkdown(hub.HTTPPort, hub.CSRFToken, p.ConversationID)
		if err != nil {
			p.State = "idle-unparsed"
			st.Pending[member] = p
			fmt.Printf("%s: 会话空闲，转写导出失败: %v\n", member, err)
			continue
		}
		if p.BeforeReplyHash != "" && roomTextHash(markdown) == p.BeforeReplyHash {
			p.State = "idle-unparsed"
			st.Pending[member] = p
			fmt.Printf("%s: 会话空闲，但转写没有变化\n", member)
			continue
		}
		reply, err := latestAgentReply(markdown)
		if err != nil {
			p.State = "idle-unparsed"
			st.Pending[member] = p
			fmt.Printf("%s: 会话空闲，但无法解析最新回复: %v\n", member, err)
			continue
		}
		p.State = "delivering"
		p.ReplyText = reply
		p.ReplyHash = roomTextHash(reply)
		st.Pending[member] = p
		completed = append(completed, completedReply{member, reply, p.ReplyHash})
	}
	if err := saveRoomState(st); err != nil {
		return err
	}
	for _, result := range completed {
		transcript, _ := readTranscript(taskDir, room)
		marker := "<!-- agentbus-reply:" + result.hash + " -->"
		if !strings.Contains(transcript, marker) {
			if err := appendTranscript(taskDir, room, result.member, result.reply+"\n\n"+marker); err != nil {
				return err
			}
		}
		fmt.Printf("[%s] %s: %s\n", time.Now().Format("15:04"), result.member, result.reply)
		current, err := loadRoomState(taskDir, room)
		if err != nil {
			return err
		}
		pending := current.Pending[result.member]
		pending.State = "idle"
		pending.CompletedAt = time.Now().Format(time.RFC3339)
		pending.ReplyText = ""
		current.Pending[result.member] = pending
		quiet := hasQuietWord(cfg, result.reply)
		if quiet {
			current.Muted[result.member] = true
		}
		if err := saveRoomState(current); err != nil {
			return err
		}
		if quiet {
			sysNote(taskDir, room, result.member+" 闭麦（回复包含闭麦词）")
		}
		if cfg.Room.ReshelfRounds > 0 && current.Rounds%cfg.Room.ReshelfRounds == 0 && current.ReshelfAt != current.Rounds {
			if err := doReshelf(cfg, taskDir, room, current); err != nil {
				fmt.Printf("换代失败: %v\n", err)
			}
		}
		if _, err := routeRoom(cfg, taskDir, room, result.member, result.reply, parseMentions(cfg, result.reply), 1); err != nil {
			return err
		}
	}
	for member, p := range st.Pending {
		switch p.State {
		case "waiting", "sending":
			fmt.Printf("%s: 仍在运行或尚无新步骤\n", member)
		case "failed":
			fmt.Printf("%s: 消息注入失败，可检查客户端后重新发言\n", member)
		case "idle-unparsed":
			fmt.Printf("%s: 会话空闲，但回复未能自动回写；检查会话导出后重试\n", member)
		case "delivering":
			fmt.Printf("%s: 回复正在回写转写\n", member)
		case "idle":
			fmt.Printf("%s: 回复已回写房间\n", member)
		}
	}
	return nil
}

func watchRoom(cfg *Config, taskDir, room string) error {
	deadline := time.Now().Add(15 * time.Minute)
	for {
		if err := syncRoom(cfg, taskDir, room); err != nil {
			return err
		}
		st, err := loadRoomState(taskDir, room)
		if err != nil {
			return err
		}
		active := false
		for member, p := range st.Pending {
			switch p.State {
			case "waiting", "sending", "delivering":
				active = true
			case "idle-unparsed":
				return fmt.Errorf("%s 的会话已空闲，但回复解析/导出失败；请检查 Antigravity 会话后运行 room sync 重试", member)
			case "failed":
				return fmt.Errorf("%s 的房间消息注入失败；请检查客户端并重新发言", member)
			}
		}
		if !active {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待房间回复超时（15 分钟）；成员仍在运行，可稍后再次运行 room watch")
		}
		time.Sleep(3 * time.Second)
	}
}

// doReshelf 到达换代轮次时：话事人写摘要，并为在线 agentapi 成员新建会话注入摘要。
func doReshelf(cfg *Config, taskDir, room string, st *roomState) error {
	speaker := cfg.Room.Speaker
	if strings.TrimSpace(speaker) == "" {
		sysNote(taskDir, room, "到达换代轮次，但未配置 room.speaker，跳过换代")
		st.ReshelfAt = st.Rounds
		return saveRoomState(st)
	}
	a := cfg.findAgent(speaker)
	if a == nil {
		sysNote(taskDir, room, fmt.Sprintf("话事人 %s 未配置，跳过换代", speaker))
		st.ReshelfAt = st.Rounds
		return saveRoomState(st)
	}
	if a.Driver != driverOneshot {
		sysNote(taskDir, room, fmt.Sprintf("话事人 %s 不是 oneshot-cli 驱动，无法自动写摘要，跳过换代", a.Name))
		st.ReshelfAt = st.Rounds
		return saveRoomState(st)
	}
	summaryPrompt := fmt.Sprintf("请为群聊房间 %s 写一段不超过 200 字的讨论摘要，只输出摘要内容。\n完整讨论见 %s。", room, roomTranscriptPath(taskDir, room))
	summary, err := runOneshotSync(a, summaryPrompt, taskDir, 10*time.Minute)
	summary = strings.TrimSpace(summary)
	if err != nil || summary == "" {
		sysNote(taskDir, room, "讨论摘要获取失败，保留原会话（下个换代点再试）")
		return nil
	}
	sysNote(taskDir, room, "讨论换代，摘要: "+summary)
	if hub, _ := findLiveHub(); hub != nil {
		for i := range cfg.Agents {
			agent := &cfg.Agents[i]
			if strings.EqualFold(agent.Name, a.Name) || !isRoomMember(st, agent.Name) || agent.Driver != driverAgentAPI {
				continue
			}
			title := fmt.Sprintf("agentbus-room-%s-%s-r%d", strings.ToLower(room), strings.ToLower(agent.Name), st.ReshelfAt+1)
			inject := fmt.Sprintf("房间 %s 讨论已换代，以下为既往讨论摘要：\n%s\n完整历史见 %s。后续消息继续注入。", room, summary, roomTranscriptPath(taskDir, room))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			out, err := buildAgentAPICmd(ctx, agent, hub, "new-conversation", "--title="+title, inject).CombinedOutput()
			cancel()
			if err != nil {
				fmt.Printf("换代为新成员 %s 建会话失败，跳过: %v\n", agent.Name, err)
				continue
			}
			if m := conversationIDRe.FindString(string(out)); m != "" {
				st.ConvIDs[agent.Name] = m
			}
		}
	}
	st.Summary = summary
	st.ReshelfAt = st.Rounds
	return saveRoomState(st)
}

// runOneshotSync 同步跑一次 oneshot 成员命令，返回去掉首尾空白的 stdout。
func runOneshotSync(a *AgentConfig, prompt, workspace string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	vars := map[string]string{"prompt": prompt, "workspace": workspace, "task": ""}
	cmd, err := buildOneshotCmdCtx(ctx, a, vars)
	if err != nil {
		return "", err
	}
	cmd.Dir = workspace
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	out := strings.TrimSpace(stdout.String())
	if runErr != nil {
		return "", fmt.Errorf("%v; stderr: %s", runErr, truncate(strings.TrimSpace(stderr.String()), 200))
	}
	return out, nil
}

// findRoomState 在 collab_dir 全部任务目录里查找房间。
func findRoomState(cfg *Config, room string) (*roomRef, error) {
	matches, err := filepath.Glob(filepath.Join(cfg.CollabDir, "*", "rooms", room+".state.json"))
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("房间不存在: %s（可用 --task 指定任务目录，或 agentbus room ls 查看）", room)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("多个任务都有房间 %s，请加 --task <任务目录>", room)
	}
	match := matches[0]
	taskDir := filepath.Dir(filepath.Dir(match))
	st, err := loadRoomState(taskDir, room)
	if err != nil {
		return nil, err
	}
	return &roomRef{Task: st.Task, Room: room, TaskDir: taskDir, State: st}, nil
}

// findRoomStateIn 在指定任务目录里查找房间。
func findRoomStateIn(taskDir, room string) (*roomRef, error) {
	st, err := loadRoomState(taskDir, room)
	if err != nil {
		return nil, err
	}
	return &roomRef{Task: st.Task, Room: room, TaskDir: taskDir, State: st}, nil
}

// listRooms 列出 collab_dir 下全部房间，按最近更新排序。
func listRooms(cfg *Config) ([]roomRef, error) {
	matches, err := filepath.Glob(filepath.Join(cfg.CollabDir, "*", "rooms", "*.md"))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []roomRef
	for _, m := range matches {
		room := strings.TrimSuffix(filepath.Base(m), ".md")
		taskDir := filepath.Dir(filepath.Dir(m))
		key := strings.ToLower(taskDir) + "|" + strings.ToLower(room)
		if seen[key] {
			continue
		}
		seen[key] = true
		st, err := loadRoomState(taskDir, room)
		if err != nil {
			continue
		}
		out = append(out, roomRef{Task: st.Task, Room: room, TaskDir: taskDir, State: st})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].State.Updated > out[j].State.Updated })
	return out, nil
}

// parseRoomFlags 解析 --task / --from 与位置参数（支持 --task=值 写法）。
func parseRoomFlags(args []string) (task, from string, positional []string) {
	from = "user"
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.HasPrefix(a, "--task="):
			task = strings.TrimPrefix(a, "--task=")
		case strings.HasPrefix(a, "-task="):
			task = strings.TrimPrefix(a, "-task=")
		case a == "--task" || a == "-task":
			if i+1 < len(args) {
				i++
				task = args[i]
			}
		case strings.HasPrefix(a, "--from="):
			from = strings.TrimPrefix(a, "--from=")
		case strings.HasPrefix(a, "-from="):
			from = strings.TrimPrefix(a, "-from=")
		case a == "--from" || a == "-from":
			if i+1 < len(args) {
				i++
				from = args[i]
			}
		default:
			positional = append(positional, a)
		}
	}
	return task, from, positional
}

// runRoom 处理 room create / join / post / ls 子命令。
func runRoom(cfgFlag string, args []string) error {
	cfg, err := loadConfigAt(cfgFlag)
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return fmt.Errorf("缺少 room 子命令：create / join / post / ls")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "create":
		task, _, positional := parseRoomFlags(rest)
		if strings.TrimSpace(task) == "" {
			return fmt.Errorf("room create 需要 --task <任务目录>")
		}
		if len(positional) == 0 {
			return fmt.Errorf("room create 需要房间名: room create --task <任务目录> <房名>")
		}
		return roomCreate(cfg, task, positional[0])
	case "join":
		task, _, positional := parseRoomFlags(rest)
		if len(positional) < 2 {
			return fmt.Errorf("用法: room join <房名> <成员> [--task <任务目录>]")
		}
		room, member := positional[0], positional[1]
		if strings.TrimSpace(task) == "" {
			ref, err := findRoomState(cfg, room)
			if err != nil {
				return err
			}
			task = ref.TaskDir
		}
		return roomJoin(cfg, task, room, member)
	case "post":
		task, from, positional := parseRoomFlags(rest)
		if len(positional) == 0 {
			return fmt.Errorf("用法: room post <房名> [@目标成员] <消息...> [--task <任务目录>] [--from <发言人>]")
		}
		room := positional[0]
		positional = positional[1:]
		var extraTargets []string
		if len(positional) > 0 && strings.HasPrefix(positional[0], "@") {
			extraTargets = positional[:1]
			positional = positional[1:]
		}
		content := strings.Join(positional, " ")
		var taskDir string
		if strings.TrimSpace(task) == "" {
			ref, err := findRoomState(cfg, room)
			if err != nil {
				return err
			}
			taskDir = ref.TaskDir
		} else {
			d, err := resolveTaskDir(task)
			if err != nil {
				return err
			}
			if _, err := findRoomStateIn(d, room); err != nil {
				return err
			}
			taskDir = d
		}
		return roomPost(cfg, taskDir, room, from, content, extraTargets)
	case "ls":
		rooms, err := listRooms(cfg)
		if err != nil {
			return err
		}
		if len(rooms) == 0 {
			fmt.Println("（没有房间）")
			return nil
		}
		for _, r := range rooms {
			status := "开放"
			if r.State.Closed {
				status = "闭麦"
			}
			var pending []string
			for member, p := range r.State.Pending {
				if p.State == "sending" || p.State == "waiting" {
					pending = append(pending, member+":等待回复")
				} else if p.State == "idle" {
					pending = append(pending, member+":已回写")
				} else if p.State == "idle-unparsed" {
					pending = append(pending, member+":需检查")
				}
			}
			sort.Strings(pending)
			fmt.Printf("%s/%s 成员=[%s] 轮次=%d/%d %s 待处理=[%s] 更新=%s\n", filepath.Base(r.TaskDir), r.Room, strings.Join(r.State.Members, ", "), r.State.Rounds, r.State.Budget, status, strings.Join(pending, ", "), r.State.Updated)
		}
		return nil
	case "sync":
		watch := false
		filtered := make([]string, 0, len(rest))
		for _, arg := range rest {
			if arg == "--watch" {
				watch = true
				continue
			}
			filtered = append(filtered, arg)
		}
		task, _, positional := parseRoomFlags(filtered)
		if len(positional) != 1 {
			return fmt.Errorf("用法: room sync <房名> [--task <任务目录>] [--watch]")
		}
		room := positional[0]
		var taskDir string
		if strings.TrimSpace(task) == "" {
			ref, err := findRoomState(cfg, room)
			if err != nil {
				return err
			}
			taskDir = ref.TaskDir
		} else {
			taskDir, err = resolveTaskDir(task)
			if err != nil {
				return err
			}
		}
		if watch {
			return watchRoom(cfg, taskDir, room)
		}
		return syncRoom(cfg, taskDir, room)
	default:
		return fmt.Errorf("未知 room 子命令: %s（支持 create / join / post / ls / sync）", sub)
	}
}
func parseConvergeArgs(args []string) (room, taskArg, speaker string, dryRun bool, err error) {
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.HasPrefix(a, "--task="):
			taskArg = strings.TrimPrefix(a, "--task=")
		case strings.HasPrefix(a, "-task="):
			taskArg = strings.TrimPrefix(a, "-task=")
		case a == "--task" || a == "-task":
			if i+1 >= len(args) {
				return "", "", "", false, fmt.Errorf("--task 缺少值")
			}
			i++
			taskArg = args[i]
		case strings.HasPrefix(a, "--speaker="):
			speaker = strings.TrimPrefix(a, "--speaker=")
		case strings.HasPrefix(a, "-speaker="):
			speaker = strings.TrimPrefix(a, "-speaker=")
		case a == "--speaker" || a == "-speaker":
			if i+1 >= len(args) {
				return "", "", "", false, fmt.Errorf("--speaker 缺少值")
			}
			i++
			speaker = args[i]
		case a == "--dry-run":
			dryRun = true
		case strings.HasPrefix(a, "-") && a != "-":
			return "", "", "", false, fmt.Errorf("未知参数: %s", a)
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) == 0 {
		return "", "", "", false, fmt.Errorf("缺少房间名: agentbus converge <房名> [--task <任务目录>] [--speaker <成员>] [--dry-run]")
	}
	if len(positional) > 1 {
		return "", "", "", false, fmt.Errorf("多余参数: %s", positional[1])
	}
	return positional[0], taskArg, speaker, dryRun, nil
}
func runConverge(cfgFlag, room, taskArg, speakerArg string, dryRun bool) error {
	cfg, err := loadConfigAt(cfgFlag)
	if err != nil {
		return err
	}
	var taskDir string
	if strings.TrimSpace(taskArg) != "" {
		taskDir, err = resolveTaskDir(taskArg)
		if err != nil {
			return err
		}
	} else {
		ref, err := findRoomState(cfg, room)
		if err != nil {
			return err
		}
		taskDir = ref.TaskDir
	}
	plans, err := filepath.Glob(filepath.Join(taskDir, "方案-*.md"))
	if err != nil {
		return err
	}
	sort.Strings(plans)
	if len(plans) == 0 {
		return fmt.Errorf("没有 方案-*.md，无法收敛（先让成员各自提交方案）")
	}
	speaker := speakerArg
	if strings.TrimSpace(speaker) == "" {
		speaker = cfg.Room.Speaker
	}
	if strings.TrimSpace(speaker) == "" {
		return fmt.Errorf("未指定话事人：用 --speaker <成员> 或在 config.json 配 room.speaker")
	}
	a := cfg.findAgent(speaker)
	if a == nil {
		return fmt.Errorf("未配置的成员: %s", speaker)
	}
	if a.Driver == driverWatcher {
		return fmt.Errorf("成员 %s 是 file-watcher 在线成员，不能承担收敛汇总（需要命令行驱动）", a.Name)
	}
	finalPath := filepath.Join(taskDir, "终稿.md")
	var bullets []string
	for _, p := range plans {
		bullets = append(bullets, "- "+p)
	}
	prompt := fmt.Sprintf("汇总以下各成员方案，产出终稿。\n产出只写: %s\n方案文件:\n%s要求: 交叉验证各家结论，指出分歧，终稿需给出明确取舍。\n不得修改其他文件。", finalPath, strings.Join(bullets, "\n")+"\n")
	ts := time.Now().Format("20060102-150405.000000000")
	entry := &LedgerEntry{
		ID:        ts + "-converge-" + strings.ToLower(room),
		Member:    a.Name,
		Driver:    a.Driver,
		Task:      filepath.Join(taskDir, "方案汇总-"+room+".md"),
		TaskName:  "方案汇总-" + room,
		Workspace: taskDir,
		Status:    "dispatching",
		StartedAt: time.Now().Format(time.RFC3339),
	}
	if !dryRun {
		if err := reserveLedgerEntry(entry); err != nil {
			return fmt.Errorf("无法预留收敛台账记录，未启动话事人: %w", err)
		}
	}
	var result *LedgerEntry
	switch a.Driver {
	case driverOneshot:
		result = dispatchViaOneshot(a, entry, taskDir, prompt, dryRun)
	case driverAgentAPI:
		result = dispatchViaAgentAPI(a, entry, prompt, "agentbus-converge-"+strings.ToLower(room), dryRun)
	default:
		return fmt.Errorf("未知驱动: %s", a.Driver)
	}
	if result == nil {
		return fmt.Errorf("收敛驱动没有返回派单结果")
	}
	if result.Status == "failed" {
		return fmt.Errorf("收敛派单失败: %s", result.Error)
	}
	if dryRun {
		fmt.Printf("\n收敛预览: 成员=%s 状态=%s\n", result.Member, result.Status)
		return nil
	}
	sysNote(taskDir, room, "话事人 "+a.Name+" 开始收敛汇总")
	if err := writeStateMD(entry.Task); err != nil {
		return fmt.Errorf("收敛派单已记录，但刷新状态文件失败: %w", err)
	}
	fmt.Printf("\n收敛派单: id=%s 成员=%s 状态=%s\n", result.ID, result.Member, result.Status)
	return nil
}
