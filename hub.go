package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// HubInfo 是 Antigravity language server 的 hub 描述文件内容。
type HubInfo struct {
	File      string `json:"-"`
	PID       int    `json:"pid"`
	HTTPPort  int    `json:"httpPort"`
	CSRFToken string `json:"csrfToken"`
}

// scanHubFiles 扫描 antigravity 的 daemon/hub_*.json（含 antigravity-ide 变体目录）。
func scanHubFiles() []HubInfo {
	var matches []string
	for _, dir := range []string{
		filepath.Join(antigravityHome(), "daemon"),
		filepath.Join(filepath.Dir(antigravityHome()), "antigravity-ide", "daemon"),
	} {
		m, _ := filepath.Glob(filepath.Join(dir, "hub_*.json"))
		matches = append(matches, m...)
	}
	var out []HubInfo
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var h HubInfo
		if json.Unmarshal(data, &h) != nil {
			continue
		}
		h.File = m
		if h.PID > 0 && h.HTTPPort > 0 {
			out = append(out, h)
		}
	}
	return out
}

// tasklistLine 返回指定 pid 的 tasklist CSV 行；命令本身失败（如权限受限）时 ok=false。
func tasklistLine(pid int) (string, bool) {
	out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH", "/FO", "CSV").Output()
	if err != nil {
		return "", false
	}
	return string(out), true
}

// pidAlive 判断进程是否存活。tasklist 不可用时无法判定，返回 true，
// 由调用方的后续探测（如 hub RPC 探活）兜底。
func pidAlive(pid int) bool {
	line, ok := tasklistLine(pid)
	if !ok {
		return true
	}
	return strings.Contains(line, fmt.Sprintf("\"%d\",", pid))
}

// pidAliveNamed 额外校验进程映像名，防止 pid 被其他进程复用后误判存活。
func pidAliveNamed(pid int, image string) bool {
	line, ok := tasklistLine(pid)
	if !ok {
		return true
	}
	if !strings.Contains(line, fmt.Sprintf("\"%d\",", pid)) {
		return false
	}
	return strings.Contains(strings.ToLower(line), strings.ToLower(image))
}

// callLanguageServer 调 Antigravity language server 的 HTTP 接口（带 CSRF token）。
func callLanguageServer(port int, token, method string, body any, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d/exa.language_server_pb.LanguageServerService/%s", port, method)
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-codeium-csrf-token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return data, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(data), 200))
	}
	return data, nil
}

// trajectoryMarkdown exports a conversation using Antigravity's local,
// undocumented UI RPC. Response payloads are validated instead of silently
// treating an unknown response shape as an empty conversation.
func trajectoryMarkdown(port int, token, conversationID string) (string, error) {
	data, err := callLanguageServer(port, token, "ConvertTrajectoryToMarkdown", map[string]string{"conversationId": conversationID}, 15*time.Second)
	if err != nil {
		return "", err
	}
	var response struct {
		Markdown string `json:"markdown"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", fmt.Errorf("会话 Markdown 响应解析失败: %w", err)
	}
	if strings.TrimSpace(response.Markdown) == "" {
		return "", fmt.Errorf("会话导出为空")
	}
	return response.Markdown, nil
}

// findLiveHub 返回第一个（进程存活且接口可达的）hub；all 是全部扫到的 hub 文件。
func findLiveHub() (hub *HubInfo, all []HubInfo) {
	candidates := scanHubFiles()
	for i := range candidates {
		h := &candidates[i]
		if !pidAliveNamed(h.PID, "language_server") {
			continue
		}
		if _, err := callLanguageServer(h.HTTPPort, h.CSRFToken, "GetAllCascadeTrajectories", map[string]any{}, 3*time.Second); err == nil {
			return h, candidates
		}
	}
	return nil, candidates
}

// Trajectory 是从 GetAllCascadeTrajectories 返回里宽松解析出的会话信息。
type Trajectory struct {
	ID           string
	Title        string
	Status       string
	StepCount    string
	LastActivity string
	Workspace    string
}

func walkObjects(v any, fn func(map[string]any)) {
	switch t := v.(type) {
	case map[string]any:
		fn(t)
		for _, val := range t {
			walkObjects(val, fn)
		}
	case []any:
		for _, val := range t {
			walkObjects(val, fn)
		}
	}
}

// strField 在 map 里按候选名（忽略大小写）取第一个非空字符串/数字字段。
func strField(m map[string]any, names ...string) string {
	for _, name := range names {
		for k, v := range m {
			if !strings.EqualFold(k, name) {
				continue
			}
			switch t := v.(type) {
			case string:
				if t != "" {
					return t
				}
			case float64:
				if t != 0 {
					return strconv.FormatFloat(t, 'f', -1, 64)
				}
			}
		}
	}
	return ""
}

// parseTrajectories 从任意嵌套 JSON 里找出像会话轨迹的对象（有标题或有 id+状态）。
func parseTrajectories(data []byte) []Trajectory {
	var root any
	if json.Unmarshal(data, &root) != nil {
		return nil
	}
	// The current Antigravity hub returns trajectorySummaries as a map keyed by
	// conversation ID. The nested trajectoryId is a different internal ID, so
	// preserve the map key for room sync's conversation lookup.
	if rootMap, ok := root.(map[string]any); ok {
		for name, value := range rootMap {
			if !strings.EqualFold(name, "trajectorySummaries") {
				continue
			}
			summaries, ok := value.(map[string]any)
			if !ok {
				break
			}
			out := make([]Trajectory, 0, len(summaries))
			for conversationID, value := range summaries {
				fields, ok := value.(map[string]any)
				if !ok {
					continue
				}
				out = append(out, Trajectory{
					ID:           conversationID,
					Title:        strField(fields, "summary", "title", "cascadeTitle", "conversationTitle"),
					Status:       strField(fields, "status", "state", "conversationStatus"),
					StepCount:    strField(fields, "stepCount", "steps", "numSteps"),
					LastActivity: strField(fields, "lastActivityTimestamp", "lastActivity", "updatedAt", "modifiedTime"),
					Workspace:    strField(fields, "workspace", "workspacePath", "cwd", "rootPath"),
				})
			}
			return out
		}
	}
	var out []Trajectory
	seen := map[string]bool{}
	walkObjects(root, func(m map[string]any) {
		title := strField(m, "title", "summary", "cascadeTitle", "conversationTitle")
		status := strField(m, "status", "state", "conversationStatus")
		id := strField(m, "id", "conversationId", "cascadeId", "trajectoryId")
		if title == "" && id == "" {
			return
		}
		key := id + "|" + title
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, Trajectory{
			ID:           id,
			Title:        title,
			Status:       status,
			StepCount:    strField(m, "stepCount", "steps", "numSteps"),
			LastActivity: strField(m, "lastActivityTimestamp", "lastActivity", "updatedAt", "modifiedTime"),
			Workspace:    strField(m, "workspace", "workspacePath", "cwd", "rootPath"),
		})
	})
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
