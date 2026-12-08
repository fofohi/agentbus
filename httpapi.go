package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// dispatchRequest 是 POST /dispatch 的请求体。
type dispatchRequest struct {
	Member    string `json:"member"`
	Task      string `json:"task"`
	Workspace string `json:"workspace"`
	Model     string `json:"model"`
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// runServe 启动 HTTP 接口：/health /dispatch /sessions /rooms。
func runServe(cfgFlag, addr string) error {
	cfg, err := loadConfigAt(cfgFlag)
	if err != nil {
		return err
	}
	reapStaleEntries()
	if addr == "" {
		addr = fmt.Sprintf("127.0.0.1:%d", cfg.HTTP.Port)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "time": time.Now().Format(time.RFC3339)})
	})
	mux.HandleFunc("/dispatch", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req dispatchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		entry, err := dispatchTask(cfg, req.Member, req.Task, req.Workspace, req.Model, false)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, entry)
	})
	mux.HandleFunc("/sessions", func(w http.ResponseWriter, r *http.Request) {
		reapStaleEntries()
		entries, err := loadLedger()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, entries)
	})
	mux.HandleFunc("/rooms", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rooms, err := listRooms(cfg)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, rooms)
	})
	mux.HandleFunc("/rooms/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		for _, p := range parts {
			if p == ".." {
				http.Error(w, "bad room path", http.StatusBadRequest)
				return
			}
		}
		switch {
		case len(parts) == 3 && r.Method == http.MethodGet:
			taskDir := filepath.Join(cfg.CollabDir, parts[1])
			st, err := loadRoomState(taskDir, parts[2])
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			transcript, _ := readTranscript(taskDir, parts[2])
			writeJSON(w, map[string]any{"state": st, "transcript": transcript})
		case len(parts) == 4 && parts[3] == "messages" && r.Method == http.MethodPost:
			taskDir := filepath.Join(cfg.CollabDir, parts[1])
			var req struct {
				From    string `json:"from"`
				Content string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			from := req.From
			if strings.TrimSpace(from) == "" {
				from = "api"
			}
			if err := roomPost(cfg, taskDir, parts[1], from, req.Content, nil); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			st, _ := loadRoomState(taskDir, parts[1])
			writeJSON(w, map[string]any{"ok": true, "state": st})
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	})
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("无法监听 %s: %w", addr, err)
	}
	fmt.Println("AgentBus HTTP 监听 http://" + addr)
	return http.Serve(ln, mux)
}
