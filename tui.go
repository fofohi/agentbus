//go:build windows

package main

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// ── kernel32 控制台接口（纯标准库，Windows 专用） ─────────────────────────

var (
	kernel32DLL                    = syscall.NewLazyDLL("kernel32.dll")
	procReadConsoleInputW          = kernel32DLL.NewProc("ReadConsoleInputW")
	procGetStdHandle               = kernel32DLL.NewProc("GetStdHandle")
	procSetConsoleCursorPosition   = kernel32DLL.NewProc("SetConsoleCursorPosition")
	procGetConsoleScreenBufferInfo = kernel32DLL.NewProc("GetConsoleScreenBufferInfo")
	procSetConsoleCursorInfo       = kernel32DLL.NewProc("SetConsoleCursorInfo")
	procWriteConsoleW              = kernel32DLL.NewProc("WriteConsoleW")
)

const (
	vkBackspace = 0x08
	vkTab       = 0x09
	vkEnter     = 0x0D
	vkEscape    = 0x1B
	vkUp        = 0x26
	vkDown      = 0x28
)

type coord struct{ X, Y int16 }

type smallRect struct{ Left, Top, Right, Bottom int16 }

type consoleScreenBufferInfo struct {
	Size           coord
	CursorPosition coord
	Attributes     uint16
	Window         smallRect
	MaximumSize    coord
}

type keyEventRecord struct {
	KeyDown         uint32
	RepeatCount     uint16
	VirtualKeyCode  uint16
	ScanCode        uint16
	ControlKeyState uint32
	UnicodeChar     uint16
	Attributes      uint16
}

type inputRecord struct {
	EventType uint16
	_         uint16
	Key       keyEventRecord
}

type keyPress struct {
	vk uint16
	ch rune
}

func stdHandle() (syscall.Handle, bool) {
	r, _, _ := procGetStdHandle.Call(^uintptr(10)) // STD_OUTPUT_HANDLE
	if r == 0 || r == ^uintptr(0) {
		return 0, false
	}
	return syscall.Handle(r), true
}

func consoleSize(h syscall.Handle) (w, ht int) {
	var info consoleScreenBufferInfo
	r, _, _ := procGetConsoleScreenBufferInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		return 80, 24
	}
	return int(info.Window.Right-info.Window.Left) + 1, int(info.Window.Bottom-info.Window.Top) + 1
}

func setCursor(h syscall.Handle, x, y int) {
	procSetConsoleCursorPosition.Call(uintptr(h), uintptr(uint16(x))|uintptr(uint16(y))<<16)
}

func writeConsoleStr(h syscall.Handle, s string) {
	if s == "" {
		return
	}
	u, err := syscall.UTF16FromString(s)
	if err != nil {
		return
	}
	var written uint32
	procWriteConsoleW.Call(uintptr(h), uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)-1), uintptr(unsafe.Pointer(&written)), 0)
}

func setCursorVisible(h syscall.Handle, visible bool) {
	type cursorInfo struct {
		Size    uint32
		Visible int32
	}
	v := int32(0)
	if visible {
		v = 1
	}
	procSetConsoleCursorInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&cursorInfo{Size: 100, Visible: v})))
}

// readKeys 后台持续读取控制台输入事件，把按键送入通道。
func readKeys(h syscall.Handle, ch chan<- keyPress) {
	const batch = 64
	buf := make([]inputRecord, batch)
	var got uint32
	for {
		r, _, _ := procReadConsoleInputW.Call(uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(batch), uintptr(unsafe.Pointer(&got)))
		if r == 0 {
			return
		}
		for i := uint32(0); i < got; i++ {
			rec := &buf[i]
			if rec.EventType != 1 || rec.Key.KeyDown == 0 {
				continue
			}
			ch <- keyPress{vk: rec.Key.VirtualKeyCode, ch: rune(rec.Key.UnicodeChar)}
		}
	}
}

// ── TUI 应用 ────────────────────────────────────────────────────────────────

const (
	tabDispatch = 0
	tabObserve  = 1
	tabRoom     = 2
)

var tabNames = [3]string{"派单台", "观测台", "房间"}

type asyncResult struct {
	text   string
	reload bool
}

type tuiApp struct {
	cfg    *Config
	tab    int
	sel    int
	status string

	ledger    []LedgerEntry
	trajs     []Trajectory
	hub       *HubInfo
	hubAt     time.Time
	alive     map[int]bool
	sessions  []string
	refreshed time.Time

	rooms     []roomRef
	roomView  bool
	roomLines []string
	roomSel   int
	roomRef_  *roomRef

	input         string
	inputMode     int // 0 关 1=派单任务路径 2=房间发言 3=确认派单
	pendingMember string
	pendingTask   string

	results chan asyncResult
}

func runTUI(cfgFlag string) error {
	cfg, err := loadConfigAt(cfgFlag)
	if err != nil {
		return err
	}
	h, ok := stdHandle()
	if !ok {
		return fmt.Errorf("无法获取控制台句柄，请在终端里运行 agentbus tui")
	}
	w, ht := consoleSize(h)
	app := &tuiApp{cfg: cfg, results: make(chan asyncResult, 8), alive: map[int]bool{}}
	app.refresh(true)

	keys := make(chan keyPress, 256)
	go readKeys(h, keys)
	setCursorVisible(h, false)
	defer func() {
		setCursorVisible(h, true)
		setCursor(h, 0, ht-1)
		writeConsoleStr(h, "\r\n")
	}()

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		app.render(h, w, ht)
		select {
		case kp := <-keys:
			if app.handleKey(kp) {
				return nil
			}
		case res := <-app.results:
			app.status = res.text
			if res.reload {
				app.refresh(true)
			}
		case <-ticker.C:
			app.refresh(false)
		}
	}
}

// refresh 拉取台账、hub 实时会话、转录与房间列表；full 跳过节流。
func (a *tuiApp) refresh(full bool) {
	if !full && time.Since(a.refreshed) < 4*time.Second {
		return
	}
	reapStaleEntries()
	entries, _ := loadLedger()
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].StartedAt > entries[j].StartedAt })
	a.ledger = entries
	if time.Since(a.hubAt) > 30*time.Second || a.hubAt.IsZero() {
		hub, _ := findLiveHub()
		a.hub, a.hubAt = hub, time.Now()
	}
	a.trajs = nil
	if a.hub != nil {
		data, err := callLanguageServer(a.hub.HTTPPort, a.hub.CSRFToken, "GetAllCascadeTrajectories", map[string]any{}, 4*time.Second)
		if err == nil {
			a.trajs = parseTrajectories(data)
		}
	}
	a.sessions = scanTranscriptSessions()
	if rooms, err := listRooms(a.cfg); err == nil {
		a.rooms = rooms
	}
	a.refreshed = time.Now()
}

func (a *tuiApp) handleKey(kp keyPress) (quit bool) {
	if a.inputMode != 0 {
		switch {
		case kp.vk == vkEscape:
			a.inputMode = 0
			a.input = ""
			a.status = "已取消"
		case kp.vk == vkBackspace:
			if rs := []rune(a.input); len(rs) > 0 {
				a.input = string(rs[:len(rs)-1])
			}
		case kp.vk == vkEnter:
			a.confirmInput()
		case kp.ch >= 0x20 && kp.ch != 0x7f:
			a.input += string(kp.ch)
		}
		return false
	}
	switch {
	case kp.vk == vkEscape:
		if a.tab == tabRoom && a.roomView {
			a.roomView = false
			return false
		}
		return true
	case kp.ch == 'q':
		return true
	case kp.ch == '1':
		a.tab = tabDispatch
	case kp.ch == '2':
		a.tab = tabObserve
	case kp.ch == '3':
		a.tab = tabRoom
	case kp.vk == vkTab:
		a.tab = (a.tab + 1) % 3
	case kp.ch == 'r':
		a.refresh(true)
		a.status = "已刷新"
	case kp.vk == vkUp:
		a.moveSel(-1)
	case kp.vk == vkDown:
		a.moveSel(1)
	case kp.vk == vkEnter:
		a.activate()
	}
	return false
}

func (a *tuiApp) moveSel(d int) {
	if a.tab == tabRoom && a.roomView {
		a.roomSel += d
		if a.roomSel < 0 {
			a.roomSel = 0
		}
		if a.roomSel >= len(a.roomLines) {
			a.roomSel = len(a.roomLines) - 1
		}
		return
	}
	a.sel += d
	if a.sel < 0 {
		a.sel = 0
	}
	if max := a.maxSelection(); a.sel > max {
		a.sel = max
	}
}

func (a *tuiApp) maxSelection() int {
	switch a.tab {
	case tabDispatch:
		return len(a.enabledAgents()) - 1
	case tabObserve:
		return len(a.ledger) - 1
	default:
		if a.roomView {
			return len(a.roomLines) - 1
		}
		return len(a.rooms) - 1
	}
}

// activate 对当前页签选中行执行动作。
func (a *tuiApp) activate() {
	switch a.tab {
	case tabDispatch:
		agents := a.enabledAgents()
		if a.sel >= len(agents) {
			return
		}
		a.inputMode = 1
		a.input = ""
		a.pendingMember = agents[a.sel].Name
		a.status = "输入任务文件路径（回车确认，Esc 取消）"
	case tabObserve:
		if a.sel >= 0 && a.sel < len(a.ledger) {
			e := a.ledger[a.sel]
			a.status = "详情: agentbus status " + e.ID
			if e.LogPath != "" {
				a.status += "  日志: " + e.LogPath
			}
		}
	case tabRoom:
		if !a.roomView {
			if a.sel >= len(a.rooms) {
				return
			}
			ref := a.rooms[a.sel]
			a.roomRef_ = &ref
			a.roomView = true
			a.roomSel = 0
			a.loadRoomLines()
			return
		}
		a.inputMode = 2
		a.input = ""
		a.status = "输入发言（@成员名 点名唤醒；回车发送，Esc 取消）"
	}
}

func (a *tuiApp) confirmInput() {
	mode, text := a.inputMode, strings.TrimSpace(a.input)
	a.inputMode = 0
	a.input = ""
	if text == "" {
		return
	}
	switch mode {
	case 1:
		a.pendingTask = text
		a.inputMode = 3
		a.status = fmt.Sprintf("将派单给 %s，消耗其 1 次请求。回车确认，Esc 取消", a.pendingMember)
	case 2:
		ref := a.roomRef_
		cfg := a.cfg
		taskDir, room := ref.TaskDir, ref.Room
		go func() {
			err := roomPost(cfg, taskDir, room, "tui", text, nil)
			msg := "已发送"
			if err != nil {
				msg = "发送失败: " + truncate(err.Error(), 120)
			}
			a.results <- asyncResult{text: msg, reload: true}
		}()
	case 3:
		member, task := a.pendingMember, a.pendingTask
		cfg := a.cfg
		go func() {
			entry, err := dispatchTask(cfg, member, task, "", "", false)
			if err != nil {
				a.results <- asyncResult{text: "派单失败: " + truncate(err.Error(), 120)}
				return
			}
			a.results <- asyncResult{text: fmt.Sprintf("已派单 %s → %s (%s)", member, entry.ID, entry.Status), reload: true}
		}()
	}
}

func (a *tuiApp) enabledAgents() []*AgentConfig {
	var out []*AgentConfig
	for i := range a.cfg.Agents {
		ag := &a.cfg.Agents[i]
		if ag.Enabled && ag.Driver != driverWatcher {
			out = append(out, ag)
		}
	}
	return out
}

func (a *tuiApp) loadRoomLines() {
	if a.roomRef_ == nil {
		return
	}
	transcript, err := readTranscript(a.roomRef_.TaskDir, a.roomRef_.Room)
	if err != nil {
		a.roomLines = []string{"转写读取失败: " + err.Error()}
		return
	}
	a.roomLines = strings.Split(strings.TrimRight(transcript, "\n"), "\n")
	a.roomSel = len(a.roomLines) - 1
	if a.roomSel < 0 {
		a.roomSel = 0
	}
}

func (a *tuiApp) aliveLabel(pid int) string {
	if v, ok := a.alive[pid]; ok {
		if v {
			return "运行中"
		}
		return "已退出"
	}
	v := pidAlive(pid)
	a.alive[pid] = v
	if v {
		return "运行中"
	}
	return "已退出"
}

// ── 渲染 ────────────────────────────────────────────────────────────────────

func (a *tuiApp) render(h syscall.Handle, w, ht int) {
	if ht < 4 {
		return
	}
	var lines []string
	lines = append(lines, a.tabBar(w))
	switch a.tab {
	case tabDispatch:
		lines = append(lines, a.renderDispatch(w)...)
	case tabObserve:
		lines = append(lines, a.renderObserve(w)...)
	case tabRoom:
		lines = append(lines, a.renderRoom(w)...)
	}
	if a.inputMode != 0 {
		label := "任务路径"
		switch a.inputMode {
		case 2:
			label = "发言"
		case 3:
			label = "确认"
		}
		lines = append(lines, fmt.Sprintf(" %s> %s", label, a.input))
	}
	if len(lines) > ht {
		lines = lines[:ht]
	}
	for len(lines) < ht-1 {
		lines = append(lines, "")
	}
	if a.status != "" {
		lines[ht-2] = " " + a.status
	}
	lines[ht-1] = " 1派单台 2观测台 3房间 | ↑↓选择 Tab切页 Enter执行 r刷新 q退出"

	setCursor(h, 0, 0)
	for i, line := range lines {
		writeConsoleStr(h, padRunes(truncateRunes(line, w), w))
		if i < ht-1 {
			writeConsoleStr(h, "\r\n")
		}
	}
}

func (a *tuiApp) tabBar(w int) string {
	var b strings.Builder
	b.WriteString(" AgentBus")
	for i, name := range tabNames {
		mark := "  "
		if i == a.tab {
			mark = "▶ "
		}
		b.WriteString(mark + fmt.Sprintf("%d %s", i+1, name))
	}
	if a.hub != nil {
		b.WriteString("  [hub 在线]")
	} else {
		b.WriteString("  [hub 离线]")
	}
	return b.String()
}

func (a *tuiApp) renderDispatch(w int) []string {
	var out []string
	out = append(out, " 可派单成员（回车输入任务路径派单）:")
	agents := a.enabledAgents()
	if len(agents) == 0 {
		out = append(out, "  (无已启用成员，先运行 agentbus init)")
	}
	for i, ag := range agents {
		cursor := "  "
		if i == a.sel {
			cursor = "▶ "
		}
		out = append(out, fmt.Sprintf("%s%-14s %-12s %s", cursor, ag.Name, ag.Driver, ag.Note))
	}
	out = append(out, "")
	out = append(out, " 最近派单:")
	if len(a.ledger) == 0 {
		out = append(out, "  (无记录)")
	}
	for _, e := range a.ledger[:min(len(a.ledger), 8)] {
		out = append(out, fmt.Sprintf("  %-8s %-12s %-10s %s", e.ID, e.Member, e.Status, e.TaskName))
	}
	return out
}

func (a *tuiApp) renderObserve(w int) []string {
	var out []string
	out = append(out, " 派单台账:")
	if len(a.ledger) == 0 {
		out = append(out, "  (无记录)")
	}
	for i, e := range a.ledger[:min(len(a.ledger), 10)] {
		cursor := "  "
		if i == a.sel {
			cursor = "▶ "
		}
		alive := ""
		if e.PID > 0 {
			alive = a.aliveLabel(e.PID)
		}
		out = append(out, fmt.Sprintf("%s%-10s %-12s %-10s %-6s %s", cursor, e.ID, e.Member, e.Status, alive, e.TaskName))
	}
	out = append(out, "")
	if a.hub != nil {
		out = append(out, fmt.Sprintf(" Antigravity 实时会话 (%d):", len(a.trajs)))
		for _, t := range a.trajs[:min(len(a.trajs), 6)] {
			out = append(out, fmt.Sprintf("  [%s] %s 步数=%s", t.Status, t.Title, t.StepCount))
		}
	} else {
		out = append(out, " Antigravity 实时会话: hub 离线（请打开 Antigravity）")
	}
	if len(a.sessions) > 0 {
		out = append(out, "")
		out = append(out, " Cursor/Codex 转录:")
		for _, s := range a.sessions[:min(len(a.sessions), 5)] {
			out = append(out, "  "+s)
		}
	}
	return out
}

func (a *tuiApp) renderRoom(w int) []string {
	var out []string
	if !a.roomView {
		out = append(out, " 房间列表（回车进入查看/发言）:")
		if len(a.rooms) == 0 {
			out = append(out, "  (无房间，先 agentbus room create --task <目录> <房名>)")
		}
		for i, r := range a.rooms[:min(len(a.rooms), 10)] {
			cursor := "  "
			if i == a.sel {
				cursor = "▶ "
			}
			status := "开放"
			rounds, budget, members := 0, 0, ""
			if r.State != nil {
				if r.State.Closed {
					status = "闭麦"
				}
				rounds, budget = r.State.Rounds, r.State.Budget
				members = strings.Join(r.State.Members, ",")
			}
			out = append(out, fmt.Sprintf("%s%s/%s [%s] %d/%d %s", cursor, filepath.Base(r.TaskDir), r.Room, members, rounds, budget, status))
		}
		return out
	}
	ref := a.roomRef_
	out = append(out, fmt.Sprintf(" 房间 %s（转写 %d 行，↑↓滚动，Enter 发言，Esc 返回）", ref.Room, len(a.roomLines)))
	start := 0
	if a.roomSel > 9 {
		start = a.roomSel - 9
	}
	for i := start; i < len(a.roomLines) && i < start+11; i++ {
		mark := "  "
		if i == a.roomSel {
			mark = "▶ "
		}
		out = append(out, mark+a.roomLines[i])
	}
	return out
}

// ── 小工具 ──────────────────────────────────────────────────────────────────

func padRunes(s string, w int) string {
	if w <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) >= w {
		return string(rs[:w])
	}
	return s + strings.Repeat(" ", w-len(rs))
}

func truncateRunes(s string, w int) string {
	if w <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= w {
		return s
	}
	if w == 1 {
		return "…"
	}
	return string(rs[:w-1]) + "…"
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
