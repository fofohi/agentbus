package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseDispatchArgsMemberFirst(t *testing.T) {
	member, flagArgs, err := parseDispatchArgs([]string{"fakecursor", "--task", "需求.md", "--dry-run"})
	if err != nil {
		t.Fatalf("意外错误: %v", err)
	}
	if member != "fakecursor" {
		t.Errorf("成员解析错误: got %q", member)
	}
	want := []string{"--task", "需求.md", "--dry-run"}
	if !reflect.DeepEqual(flagArgs, want) {
		t.Errorf("flagArgs = %v, want %v", flagArgs, want)
	}
}

func TestParseDispatchArgsFlagFirst(t *testing.T) {
	member, flagArgs, err := parseDispatchArgs([]string{"--task=需求.md", "fakecursor", "--model", "flash"})
	if err != nil {
		t.Fatalf("意外错误: %v", err)
	}
	if member != "fakecursor" {
		t.Errorf("成员解析错误: got %q", member)
	}
	want := []string{"--task=需求.md", "--model", "flash"}
	if !reflect.DeepEqual(flagArgs, want) {
		t.Errorf("flagArgs = %v, want %v", flagArgs, want)
	}
}

func TestParseDispatchArgsExtraRejected(t *testing.T) {
	if _, _, err := parseDispatchArgs([]string{"fakecursor", "extra"}); err == nil {
		t.Fatal("多余参数应报错")
	}
}

func TestTokenizeTemplateKeepsMultiLinePromptIntact(t *testing.T) {
	vars := map[string]string{
		"prompt":    "第一行\n第二行",
		"workspace": "D:\\work",
	}
	got := tokenizeTemplate("agent -p {{prompt}} {{workspace}}", vars)
	want := []string{"agent", "-p", "第一行\n第二行", "D:\\work"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestTokenizeTemplateQuotedLiteral(t *testing.T) {
	vars := map[string]string{"task": "需求.md"}
	got := tokenizeTemplate("agent -p \"hello world\" {{task}}", vars)
	want := []string{"agent", "-p", "hello world", "需求.md"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestParseTrajectoriesCurrentAntigravityHubShape(t *testing.T) {
	data := []byte(`{"trajectorySummaries":{"conversation-123":{"summary":"agentbus-room-cli-writeback-antigravity","stepCount":2,"trajectoryId":"internal-trajectory-456","status":"CASCADE_RUN_STATUS_IDLE","lastModifiedTime":"2026-12-06T15:10:20Z"}}}`)
	got := parseTrajectories(data)
	if len(got) != 1 {
		t.Fatalf("got %d trajectories, want 1", len(got))
	}
	if got[0].ID != "conversation-123" {
		t.Errorf("conversation ID = %q, want map key conversation-123", got[0].ID)
	}
	if got[0].Title != "agentbus-room-cli-writeback-antigravity" {
		t.Errorf("title = %q", got[0].Title)
	}
	if got[0].Status != "CASCADE_RUN_STATUS_IDLE" {
		t.Errorf("status = %q", got[0].Status)
	}
	if got[0].StepCount != "2" {
		t.Errorf("step count = %q, want 2", got[0].StepCount)
	}
}

func TestRoomPromptContextIncludesSharedTranscript(t *testing.T) {
	taskDir := t.TempDir()
	if err := appendTranscript(taskDir, "shared", "cursor", "CURSOR结论：房间上下文已收到"); err != nil {
		t.Fatal(err)
	}
	got, err := roomPromptContext(taskDir, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, roomTranscriptPath(taskDir, "shared")) {
		t.Errorf("prompt context omits the shared transcript path: %s", got)
	}
	if !strings.Contains(got, "cursor: CURSOR结论：房间上下文已收到") {
		t.Errorf("prompt context omits the existing member reply: %s", got)
	}
}

func TestBuildAgentAPICmdUnwrapsBatchAndPreservesMultilineArgument(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "language_server.exe")
	wrapper := filepath.Join(dir, "agentapi.bat")
	content := "@echo off\r\n\"" + executable + "\" agentapi %*\r\n"
	if err := os.WriteFile(wrapper, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	multiline := "第一行\n第二行"
	cmd := buildAgentAPICmd(context.Background(), &AgentConfig{Entry: wrapper}, &HubInfo{HTTPPort: 17415, CSRFToken: "test-token"}, "send-message", "conversation-id", multiline)
	if cmd.Path != executable {
		t.Errorf("command path = %q, want %q", cmd.Path, executable)
	}
	if len(cmd.Args) != 5 || cmd.Args[4] != multiline {
		t.Errorf("multiline content was not preserved as one argument: %#v", cmd.Args)
	}
}

func TestReapStaleEntriesMarksDeadPidExited(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTBUS_STATE_DIR", dir)
	old := pidAliveFor
	pidAliveFor = func(pid int) bool { return pid == os.Getpid() }
	defer func() { pidAliveFor = old }()
	entries := []LedgerEntry{
		{ID: "dead", Member: "m", Status: "running", PID: 999999},
		{ID: "live", Member: "m", Status: "running", PID: os.Getpid()},
		{ID: "done", Member: "m", Status: "finished", PID: 999999},
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ledger.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	reapStaleEntries()

	out, err := loadLedger()
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]LedgerEntry{}
	for _, e := range out {
		byID[e.ID] = e
	}
	if byID["dead"].Status != "exited" || byID["dead"].FinishedAt == "" {
		t.Errorf("死 PID 应被标记 exited: %+v", byID["dead"])
	}
	if byID["live"].Status != "running" {
		t.Errorf("存活 PID 不应被改动: %+v", byID["live"])
	}
	if byID["done"].Status != "finished" {
		t.Errorf("已结束条目不应被改动: %+v", byID["done"])
	}
}
