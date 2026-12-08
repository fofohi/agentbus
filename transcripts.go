package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// scanTranscriptSessions 扫描 Cursor/Codex 式转录目录（agent-transcripts），
// 返回按最后活动排序的会话摘要行。文件 2 分钟内有写入视为"活跃"（可能在运行中）。
func scanTranscriptSessions() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	repos, _ := filepath.Glob(filepath.Join(home, ".cursor", "projects", "*"))
	type hit struct {
		line string
		mod  time.Time
	}
	var hits []hit
	for _, repo := range repos {
		matches, _ := filepath.Glob(filepath.Join(repo, "agent-transcripts", "*", "*.jsonl"))
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil {
				continue
			}
			sessionID := filepath.Base(filepath.Dir(m))
			fresh := ""
			if time.Since(info.ModTime()) < 2*time.Minute {
				fresh = "（活跃）"
			}
			hits = append(hits, hit{
				line: fmt.Sprintf("%s/%s  %s  %dB %s", filepath.Base(repo), sessionID, info.ModTime().Format("15:04:05"), info.Size(), fresh),
				mod:  info.ModTime(),
			})
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].mod.After(hits[j].mod) })
	var out []string
	for i, h := range hits {
		if i >= 10 {
			break
		}
		out = append(out, h.line)
	}
	return out
}
