package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	driverAgentAPI = "agentapi"     // Antigravity: 经 agentapi CLI 派单
	driverOneshot  = "oneshot-cli"  // 通用: 一次性命令行驱动（codex / cursor-agent 等）
	driverWatcher  = "file-watcher" // 在线成员: 无 CLI，靠观察工作区文件（M2）
)

// AgentConfig 一个本地成员的配置。新增成员 = 往 agents 里加一项，无需重新编译。
type AgentConfig struct {
	Name     string            `json:"name"`
	Driver   string            `json:"driver"`
	Enabled  bool              `json:"enabled"`
	Entry    string            `json:"entry,omitempty"`    // 可执行文件（agentapi / oneshot-cli）
	Template string            `json:"template,omitempty"` // oneshot-cli 命令模板，占位符 {{prompt}} {{workspace}} {{task}}
	Models   []string          `json:"models,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Note     string            `json:"note,omitempty"`
}

type HTTPConfig struct {
	Port int `json:"port"`
}

// RoomConfig 房间收敛参数（设计摘要 §5）。
type RoomConfig struct {
	Budget        int      `json:"budget"`
	ReshelfRounds int      `json:"reshelf_rounds"`
	QuietWords    []string `json:"quiet_words,omitempty"`
	Speaker       string   `json:"speaker,omitempty"`
}

type Config struct {
	CollabDir        string            `json:"collab_dir"` // 协作根目录（存放任务文件夹的"协作"目录）
	HTTP             HTTPConfig        `json:"http"`
	WorkspaceAliases map[string]string `json:"workspace_aliases,omitempty"`
	Agents           []AgentConfig     `json:"agents"`
	Room             RoomConfig        `json:"room"`
}

// stateDir 存放 config.json / ledger.json / 日志，可用环境变量 AGENTBUS_STATE_DIR 覆盖。
func stateDir() (string, error) {
	if v := os.Getenv("AGENTBUS_STATE_DIR"); v != "" {
		return filepath.Abs(v)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".agentbus"), nil
}

func defaultConfigPath() (string, error) {
	sd, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(sd, "config.json"), nil
}

func ledgerPath() (string, error) {
	sd, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(sd, "ledger.json"), nil
}

func logsDir() (string, error) {
	sd, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(sd, "logs"), nil
}

// resolveConfigPath 解析 --config：给了就用，没给用默认路径。
func resolveConfigPath(flagPath string) (string, error) {
	if flagPath != "" {
		return filepath.Abs(flagPath)
	}
	return defaultConfigPath()
}

func loadConfigAt(flagPath string) (*Config, error) {
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("配置不存在: %s\n请先运行: agentbus init", path)
		}
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("配置解析失败 %s: %w", path, err)
	}
	if c.HTTP.Port == 0 {
		c.HTTP.Port = 17415
	}
	if c.Room.Budget <= 0 {
		c.Room.Budget = 6
	}
	if c.Room.ReshelfRounds <= 0 {
		c.Room.ReshelfRounds = 10
	}
	if len(c.Room.QuietWords) == 0 {
		c.Room.QuietWords = []string{"STOP", "同意", "✅"}
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("配置校验失败 %s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	if c.HTTP.Port < 1 || c.HTTP.Port > 65535 {
		return fmt.Errorf("http.port 必须在 1 到 65535 之间")
	}
	seen := map[string]bool{}
	for _, a := range c.Agents {
		name := strings.TrimSpace(a.Name)
		if name == "" {
			return fmt.Errorf("agents 中存在空成员名")
		}
		key := strings.ToLower(name)
		if seen[key] {
			return fmt.Errorf("成员名重复: %s", name)
		}
		seen[key] = true
		switch a.Driver {
		case driverAgentAPI, driverOneshot, driverWatcher:
		default:
			return fmt.Errorf("成员 %s 使用未知驱动 %q", name, a.Driver)
		}
		if !a.Enabled {
			continue
		}
		if strings.TrimSpace(a.Entry) == "" && a.Driver != driverWatcher {
			return fmt.Errorf("已启用成员 %s 未配置 entry", name)
		}
		if a.Driver == driverOneshot && strings.TrimSpace(a.Template) == "" {
			return fmt.Errorf("已启用 oneshot 成员 %s 未配置 template", name)
		}
	}
	return nil
}

func saveConfig(path string, c *Config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

func (c *Config) findAgent(name string) *AgentConfig {
	for i := range c.Agents {
		if strings.EqualFold(c.Agents[i].Name, name) {
			return &c.Agents[i]
		}
	}
	return nil
}
