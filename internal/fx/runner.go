package fx

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type Event struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	Line      string `json:"line,omitempty"`
	ExitCode  int    `json:"exit_code,omitempty"`
	Error     string `json:"error,omitempty"`
	ToolID    string `json:"tool_id,omitempty"`
	ToolName  string `json:"tool_name,omitempty"`
	Args      string `json:"args,omitempty"`
	Status    string `json:"status,omitempty"`
	Output    string `json:"output,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// sessionRef is one entry of `fx sessions --json`, trimmed to what we need.
type sessionRef struct {
	ID          string `json:"id"`
	UpdatedAtMs int64  `json:"updated_at_ms"`
}

type Runner struct {
	FXBin     string
	Model     string
	Workspace string
	ShimPort  int

	mu      sync.Mutex
	current *exec.Cmd
	cancel  context.CancelFunc
}

var ErrBusy = fmt.Errorf("a request is already running")

func (r *Runner) env() []string {
	e := os.Environ()
	return append(e,
		"AI_GATEWAY_API_KEY=dummy",
		"FX_AUTO_UPGRADE=0",
		"FX_MODEL="+r.Model,
		"FX_E2E_GATEWAY_CHAT_URL="+fmt.Sprintf("http://127.0.0.1:%d/v3/ai/language-model", r.ShimPort),
		"FX_E2E_GATEWAY_MODELS_URL="+fmt.Sprintf("http://127.0.0.1:%d/coding-agent/v1/models", r.ShimPort),
		"FX_E2E_GATEWAY_CREDITS_URL="+fmt.Sprintf("http://127.0.0.1:%d/coding-agent/v1/credits", r.ShimPort),
	)
}

func (r *Runner) Run(ctx context.Context, prompt, resumeID string, events chan<- Event) {
	r.mu.Lock()
	if r.current != nil {
		r.mu.Unlock()
		events <- Event{Type: "error", Error: ErrBusy.Error()}
		return
	}
	args := []string{"ask", "--yolo"}
	if resumeID != "" {
		args = append(args, "--resume", resumeID)
	}
	args = append(args, "--", prompt)
	cctx, cancel := context.WithCancel(ctx)
	startedAtMs := time.Now().UnixMilli()
	cmd := exec.CommandContext(cctx, r.FXBin, args...)
	cmd.Env = r.env()
	cmd.Dir = r.Workspace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r.current = cmd
	r.cancel = cancel
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		r.current = nil
		r.cancel = nil
		r.mu.Unlock()
		cancel()
	}()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		events <- Event{Type: "error", Error: err.Error()}
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		events <- Event{Type: "error", Error: err.Error()}
		return
	}
	if err := cmd.Start(); err != nil {
		events <- Event{Type: "error", Error: err.Error()}
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				events <- Event{Type: "delta", Text: string(buf[:n])}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if line != "" {
				events <- Event{Type: "status", Line: line}
			}
		}
	}()
	wg.Wait()
	exitCode := 0
	if err := cmd.Wait(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}

	// Report which session this turn belongs to so clients can keep
	// messaging the same conversation without an explicit resume id.
	// When resuming we already know it; otherwise adopt the latest
	// session, but only if fx actually touched it during this run.
	sid := resumeID
	if sid == "" && exitCode == 0 {
		if ref, ok := latestSession(r.FXBin, r.Workspace); ok && ref.UpdatedAtMs >= startedAtMs-2000 {
			sid = ref.ID
		}
	}
	if sid != "" {
		events <- Event{Type: "session", SessionID: sid}
	}
	events <- Event{Type: "done", ExitCode: exitCode}
}

func (r *Runner) Cancel() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.Process == nil {
		return false
	}
	_ = syscall.Kill(-r.current.Process.Pid, syscall.SIGKILL)
	return true
}

func (r *Runner) Busy() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current != nil
}

func ListSessions(fxbin, workspace string) (json.RawMessage, error) {
	out, err := runJSON(fxbin, workspace, "sessions", "--json")
	if err != nil {
		return nil, err
	}
	return out, nil
}

func GetSession(fxbin, workspace, id string) (json.RawMessage, error) {
	return runJSON(fxbin, workspace, "session", "--id", id, "--json")
}

func latestSession(fxbin, workspace string) (sessionRef, bool) {
	out, err := runJSON(fxbin, workspace, "sessions", "--json")
	if err != nil {
		return sessionRef{}, false
	}
	var doc struct {
		Sessions []sessionRef `json:"sessions"`
		Rows     []sessionRef `json:"rows"`
	}
	alt := struct {
		Data []sessionRef `json:"data"`
	}{}
	if json.Unmarshal(out, &doc) == nil {
		if len(doc.Sessions) > 0 && doc.Sessions[0].ID != "" {
			return doc.Sessions[0], true
		}
		if len(doc.Rows) > 0 && doc.Rows[0].ID != "" {
			return doc.Rows[0], true
		}
	}
	if json.Unmarshal(out, &alt) == nil && len(alt.Data) > 0 && alt.Data[0].ID != "" {
		return alt.Data[0], true
	}
	var arr []sessionRef
	if json.Unmarshal(out, &arr) == nil && len(arr) > 0 && arr[0].ID != "" {
		return arr[0], true
	}
	return sessionRef{}, false
}

func runJSON(fxbin, workspace string, args ...string) (json.RawMessage, error) {
	cmd := exec.Command(fxbin, args...)
	cmd.Dir = workspace
	cmd.Env = append(os.Environ(), "FX_AUTO_UPGRADE=0")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

var _ = io.Discard
