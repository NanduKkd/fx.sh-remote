package api

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"fxcaller/internal/config"
	"fxcaller/internal/fx"
	"fxcaller/internal/shim"
)

type Server struct {
	cfg    *config.Config
	runner *fx.Runner
	webFS  fs.FS
	models []string

	sinkMu sync.Mutex
	sink   chan<- fx.Event
}

func New(cfg *config.Config, web embed.FS) (*Server, error) {
	dist, err := fs.Sub(web, "web/dist")
	if err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, webFS: dist}, nil
}

func (s *Server) startShimAndRunner() error {
	sh := shim.New(s.cfg.TargetURL, s.cfg.ZenAPIKey, s.cfg.Model)
	sh.OnToolEvent = s.onToolEvent
	port, err := sh.Start()
	if err != nil {
		return err
	}
	s.runner = &fx.Runner{
		FXBin:     s.cfg.FXBin,
		Model:     s.cfg.Model,
		Workspace: s.cfg.Workspace,
		ShimPort:  port,
	}
	return nil
}

// onToolEvent bridges tool activity observed by the shim into the SSE stream
// of whichever chat request is currently running (if any).
func (s *Server) onToolEvent(te shim.ToolEvent) {
	ev := fx.Event{
		Type:     "tool_" + te.Phase,
		ToolID:   te.ID,
		ToolName: te.Name,
		Args:     te.Args,
		Status:   te.Status,
		Output:   te.Output,
	}
	s.sinkMu.Lock()
	sink := s.sink
	s.sinkMu.Unlock()
	if sink == nil {
		return
	}
	select {
	case sink <- ev:
	default: // never block or deadlock the shim's HTTP handler
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/models", s.handleModels)
	mux.HandleFunc("POST /api/settings", s.handleSettings)
	mux.HandleFunc("GET /api/projects", s.handleProjects)
	mux.HandleFunc("POST /api/projects", s.handleCreateProject)
	mux.HandleFunc("POST /api/projects/select", s.handleSelectProject)
	mux.HandleFunc("GET /api/sessions", s.handleSessions)
	mux.HandleFunc("GET /api/session/{id}", s.handleSession)
	mux.HandleFunc("POST /api/chat", s.handleChat)
	mux.HandleFunc("POST /api/cancel", s.handleCancel)
	mux.Handle("/", s.handleStatic())
	return mux
}

// handleStatic serves the embedded SPA. Hashed assets are immutable;
// index.html must always be revalidated so deploys reach clients.
func (s *Server) handleStatic() http.Handler {
	fileServer := http.FileServer(http.FS(s.webFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("cache-control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("cache-control", "no-cache")
		}
		fileServer.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"status":    "ok",
		"model":     s.cfg.Model,
		"workspace": s.cfg.Workspace,
		"has_key":   s.cfg.ZenAPIKey != "",
		"busy":      s.runner != nil && s.runner.Busy(),
	})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if s.models == nil {
		req, _ := http.NewRequestWithContext(r.Context(), "GET",
			strings.TrimRight(s.cfg.TargetURL, "/")+"/models", nil)
		if s.cfg.ZenAPIKey != "" {
			req.Header.Set("authorization", "Bearer "+s.cfg.ZenAPIKey)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer res.Body.Close()
		var doc struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.NewDecoder(res.Body).Decode(&doc); err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		s.models = nil
		for _, m := range doc.Data {
			s.models = append(s.models, m.ID)
		}
	}
	writeJSON(w, map[string]any{"models": s.models, "selected": s.cfg.Model})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model     string `json:"model"`
		ZenAPIKey string `json:"zen_api_key"`
		Workspace string `json:"workspace"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	restartNeeded := false
	if body.Model != "" && body.Model != s.cfg.Model && !s.runner.Busy() {
		s.cfg.Model = body.Model
		s.models = nil
		restartNeeded = true
	}
	if body.ZenAPIKey != "" {
		s.cfg.ZenAPIKey = body.ZenAPIKey
		restartNeeded = true
	}
	if body.Workspace != "" {
		s.cfg.Workspace = body.Workspace
		restartNeeded = true
	}
	if restartNeeded || s.runner == nil {
		if err := s.startShimAndRunner(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	if err := config.Save(s.cfg); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "model": s.cfg.Model})
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	type projectInfo struct {
		config.Project
		Active  bool `json:"active"`
		Missing bool `json:"missing"`
	}
	out := make([]projectInfo, 0, len(s.cfg.Projects))
	for _, p := range s.cfg.Projects {
		out = append(out, projectInfo{Project: p, Active: p.Path == s.cfg.Workspace, Missing: !p.Exists()})
	}
	writeJSON(w, map[string]any{"projects": out, "workspace": s.cfg.Workspace})
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
		Root string `json:"root"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" || strings.ContainsAny(name, "/\\\x00") {
		http.Error(w, "invalid project name", 400)
		return
	}
	root := strings.TrimSpace(body.Root)
	if root == "" {
		root = filepath.Join(config.Home(), "projects")
	}
	root = filepath.Clean(root)
	dir := filepath.Join(root, name)
	if _, err := os.Stat(dir); err == nil {
		http.Error(w, "folder already exists: "+dir, 409)
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.cfg.AddProject(name, dir)
	s.cfg.Workspace = dir
	if err := config.Save(s.cfg); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if s.runner == nil || !s.runner.Busy() {
		if err := s.startShimAndRunner(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	writeJSON(w, map[string]any{"ok": true, "name": name, "path": dir})
}

func (s *Server) handleSelectProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	path := filepath.Clean(strings.TrimSpace(body.Path))
	st, err := os.Stat(path)
	if err != nil || !st.IsDir() {
		http.Error(w, "not a directory: "+path, 400)
		return
	}
	if s.runner.Busy() {
		http.Error(w, "cannot switch project while fx is running", 409)
		return
	}
	name := filepath.Base(path)
	s.cfg.AddProject(name, path)
	s.cfg.Workspace = path
	if err := config.Save(s.cfg); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if err := s.startShimAndRunner(); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "workspace": s.cfg.Workspace})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	out, err := fx.ListSessions(s.cfg.FXBin, s.cfg.Workspace)
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("content-type", "application/json")
	w.Write(out)
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	out, err := fx.GetSession(s.cfg.FXBin, s.cfg.Workspace, id)
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("content-type", "application/json")
	w.Write(out)
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Prompt   string `json:"prompt"`
		ResumeID string `json:"resume_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil || strings.TrimSpace(body.Prompt) == "" {
		http.Error(w, "prompt required", 400)
		return
	}
	if s.runner == nil {
		if err := s.startShimAndRunner(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("content-type", "text/event-stream")
	w.Header().Set("cache-control", "no-cache")
	w.Header().Set("x-accel-buffering", "no")

	events := make(chan fx.Event, 256)
	ctx := r.Context()

	s.sinkMu.Lock()
	s.sink = events
	s.sinkMu.Unlock()
	defer func() {
		s.sinkMu.Lock()
		if s.sink == events {
			s.sink = nil
		}
		s.sinkMu.Unlock()
	}()

	go s.runner.Run(ctx, body.Prompt, body.ResumeID, events)

	for {
		select {
		case <-ctx.Done():
			s.runner.Cancel()
			return
		case ev := <-events:
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
			if ev.Type == "done" || ev.Type == "error" {
				return
			}
		}
	}
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"cancelled": s.runner.Cancel()})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
