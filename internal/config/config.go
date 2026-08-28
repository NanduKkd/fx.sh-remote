package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

type Project struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func (p Project) Exists() bool {
	st, err := os.Stat(p.Path)
	return err == nil && st.IsDir()
}

type Config struct {
	ZenAPIKey string    `json:"zen_api_key"`
	Model     string    `json:"model"`
	TargetURL string    `json:"target_url"`
	Workspace string    `json:"workspace"`
	FXBin     string    `json:"fx_bin"`
	Projects  []Project `json:"projects,omitempty"`
}

func (c *Config) HasProject(path string) bool {
	for _, p := range c.Projects {
		if p.Path == path {
			return true
		}
	}
	return false
}

func (c *Config) AddProject(name, path string) {
	if c.HasProject(path) {
		return
	}
	c.Projects = append(c.Projects, Project{Name: name, Path: path})
}

func Home() string {
	h, _ := os.UserHomeDir()
	return h
}

func Path() string {
	return filepath.Join(Home(), ".fx-caller", "config.json")
}

func Defaults() *Config {
	return &Config{
		Model:     "x-preview-f-free",
		TargetURL: "https://opencode.ai/zen/v1",
		Workspace: Home(),
		FXBin:     filepath.Join(Home(), ".local", "bin", "fx"),
	}
}

func Load() (*Config, error) {
	c := Defaults()
	if b, err := os.ReadFile(Path()); err == nil {
		_ = json.Unmarshal(b, c)
	}
	if v := os.Getenv("OPENCODE_API_KEY"); v != "" {
		c.ZenAPIKey = v
	}
	if c.ZenAPIKey == "" {
		if b, err := os.ReadFile(filepath.Join(Home(), ".zen_key")); err == nil {
			c.ZenAPIKey = strings.TrimSpace(string(b))
		}
	}
	if v := os.Getenv("FXCALLER_WORKSPACE"); v != "" {
		c.Workspace = v
	}
	if v := os.Getenv("FX_BIN"); v != "" {
		c.FXBin = v
	}
	return c, nil
}

func Save(c *Config) error {
	dir := filepath.Dir(Path())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := Path() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, Path())
}
