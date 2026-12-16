package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gusimo/gohomeassistant/internal/logbus"
	"github.com/gusimo/gohomeassistant/internal/project"
)

// MCP (Model Context Protocol) lets a coding agent such as Claude Code work
// on the projects: edit files, build, and read what the code did. It is the
// stateless subset of the streamable HTTP transport: every POST is one
// JSON-RPC message, answered with JSON.

const mcpInstructions = `GoHomeAssistant runs Home Assistant automations written in Go. Every project is a Go program (package main) that uses "gohomeassistant.local/sdk" (imported as ha) and "gohomeassistant.local/ent", the typed entities and services generated from this Home Assistant, with service parameters in "gohomeassistant.local/ent/p".

Example:

	ent.BinarySensor.FrontDoor.OnChange(func(ch ha.StateChange) {
		if ent.BinarySensor.FrontDoor.IsOn() {
			ent.Light.Hall.TurnOn(p.LightTurnOn{BrightnessPct: 80})
		}
	})

main calls ha.MustConnect() first and ha.Default().Run() last. Handlers get ch.Old and ch.New (either may be nil), with .State and .Attributes.

Writing a file rebuilds and restarts the project; if it doesn't compile, the previous version keeps running. Work like this: pick a project with list_projects or make one with create_project, read its files, find the Go names of entities with search_entities and of services and their parameters with search_services, write_file, then build to see compiler errors, then logs and traces to see what the code did. A trace is one handler run with its trigger, log lines, service calls and errors.`

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	call        func(s *Server, ctx context.Context, a mcpArgs) (string, error)
}

// mcpArgs are the arguments of a tool call.
type mcpArgs struct {
	Project    string `json:"project"`
	Path       string `json:"path"`
	Content    string `json:"content"`
	Query      string `json:"query"`
	Level      string `json:"level"`
	Before     int64  `json:"before"`
	Limit      int    `json:"limit"`
	OnlyFailed bool   `json:"only_failed"`
}

func schema(required []string, props map[string]any) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

var (
	propProject = map[string]any{"type": "string", "description": "Project name, as returned by list_projects"}
	propPath    = map[string]any{"type": "string", "description": "File path inside the project, e.g. main.go or lights/hall.go"}
	propQuery   = map[string]any{"type": "string", "description": "Only entries that contain this text (case-insensitive)"}
	propBefore  = map[string]any{"type": "integer", "description": "Only entries older than the entry with this seq (for paging back)"}
	propLimit   = map[string]any{"type": "integer", "description": "Maximum number of entries, default 50, at most 500"}
)

var mcpTools = []mcpTool{
	{
		Name:        "list_projects",
		Description: "List the projects with their state: building, running, the compiler output of the last build if it failed, restarts after crashes.",
		InputSchema: schema(nil, map[string]any{}),
		call: func(s *Server, _ context.Context, _ mcpArgs) (string, error) {
			b, err := json.MarshalIndent(s.mgr.Statuses(), "", "  ")
			return string(b), err
		},
	},
	{
		Name:        "create_project",
		Description: "Create a project: a Go module with a main.go to start from (read it first), in its own git repository. It is built and started right away.",
		InputSchema: schema([]string{"project"}, map[string]any{
			"project": map[string]any{"type": "string", "description": "Name of the new project: lower-case letters, digits, - and _, e.g. lights"},
		}),
		call: func(s *Server, ctx context.Context, a mcpArgs) (string, error) {
			body, _ := json.Marshal(map[string]string{"name": a.Project})
			if _, err := s.api(ctx, "POST", "/api/projects", string(body)); err != nil {
				return "", err
			}
			return "created project " + a.Project + " with go.mod and main.go", nil
		},
	},
	{
		Name:        "list_files",
		Description: "List the files of a project with their sizes.",
		InputSchema: schema([]string{"project"}, map[string]any{"project": propProject}),
		call: func(s *Server, ctx context.Context, a mcpArgs) (string, error) {
			return s.api(ctx, "GET", "/api/projects/"+url.PathEscape(a.Project)+"/files", "")
		},
	},
	{
		Name:        "read_file",
		Description: "Read a file of a project.",
		InputSchema: schema([]string{"project", "path"}, map[string]any{"project": propProject, "path": propPath}),
		call: func(s *Server, ctx context.Context, a mcpArgs) (string, error) {
			return s.api(ctx, "GET", filePathURL(a), "")
		},
	},
	{
		Name:        "write_file",
		Description: "Create or replace a file of a project with the given content. The project is rebuilt and restarted right away; call build afterwards to wait for the result.",
		InputSchema: schema([]string{"project", "path", "content"}, map[string]any{
			"project": propProject, "path": propPath,
			"content": map[string]any{"type": "string", "description": "The complete new content of the file"},
		}),
		call: func(s *Server, ctx context.Context, a mcpArgs) (string, error) {
			if _, err := s.api(ctx, "PUT", filePathURL(a), a.Content); err != nil {
				return "", err
			}
			return "saved " + a.Path + "; the project is being rebuilt", nil
		},
	},
	{
		Name:        "delete_file",
		Description: "Delete a file of a project. The project is rebuilt.",
		InputSchema: schema([]string{"project", "path"}, map[string]any{"project": propProject, "path": propPath}),
		call: func(s *Server, ctx context.Context, a mcpArgs) (string, error) {
			if _, err := s.api(ctx, "DELETE", filePathURL(a), ""); err != nil {
				return "", err
			}
			return "deleted " + a.Path + "; the project is being rebuilt", nil
		},
	},
	{
		Name:        "build",
		Description: "Build a project and wait for the result: the compiler errors, or that it runs, followed by what the project logged since. Use it after writing files.",
		InputSchema: schema([]string{"project"}, map[string]any{"project": propProject}),
		call:        (*Server).mcpBuild,
	},
	{
		Name:        "logs",
		Description: "Log lines, oldest first: output of the projects and messages of GoHomeAssistant itself (builds, crashes, panics in handlers, failed service calls). They are kept on disk and reach back days. Each line starts with its seq.",
		InputSchema: schema(nil, map[string]any{
			"project": map[string]any{"type": "string", "description": "Only this project; omit for all projects and GoHomeAssistant itself"},
			"level":   map[string]any{"type": "string", "enum": []string{"DEBUG", "INFO", "WARN", "ERROR"}, "description": "Minimum level, default DEBUG"},
			"query":   propQuery, "before": propBefore, "limit": propLimit,
		}),
		call: func(s *Server, _ context.Context, a mcpArgs) (string, error) {
			f, err := a.filter()
			if err != nil {
				return "", err
			}
			return formatLogs(s.bus.Query(f)), nil
		},
	},
	{
		Name:        "traces",
		Description: "Execution traces, oldest first, as JSON lines: one per handler run, with its trigger (entity and state change, or event), source position, duration, and steps (log lines, service calls with data, duration and error, panics). Use it to see why an automation did or didn't do something.",
		InputSchema: schema(nil, map[string]any{
			"project":     map[string]any{"type": "string", "description": "Only this project; omit for all"},
			"only_failed": map[string]any{"type": "boolean", "description": "Only runs with a panic or a failed service call"},
			"query":       propQuery, "before": propBefore, "limit": propLimit,
		}),
		call: func(s *Server, _ context.Context, a mcpArgs) (string, error) {
			if a.OnlyFailed {
				a.Level = "ERROR"
			}
			f, err := a.filter()
			if err != nil {
				return "", err
			}
			f.Traces = true
			var sb strings.Builder
			for _, e := range s.bus.Query(f) {
				fmt.Fprintf(&sb, `{"seq":%d,"project":%q,"trace":%s}`+"\n", e.Seq, e.Project, e.Trace)
			}
			if sb.Len() == 0 {
				return "no traces", nil
			}
			return sb.String(), nil
		},
	},
	{
		Name:        "search_entities",
		Description: "Find entities of this Home Assistant. Returns one line per entity: the Go expression to use in code (e.g. ent.Light.Kitchen), the entity id, the current state and the name.",
		InputSchema: schema([]string{"query"}, map[string]any{
			"query": map[string]any{"type": "string", "description": "Part of the entity id, the name or the Go expression, e.g. \"kitchen\" or \"light.\"; all words must match"},
			"limit": map[string]any{"type": "integer", "description": "Maximum number of entities, default 50"},
		}),
		call: (*Server).mcpEntities,
	},
	{
		Name:        "search_services",
		Description: "Find services (actions) of this Home Assistant and how to call them from Go. Up to 5 matches are shown in full: the method on entities (e.g. ent.Light.Kitchen.TurnOn), the call for any target (ent.Svc.Light.TurnOn) and the fields of the parameter type (p.LightTurnOn) with their Go types and descriptions. More matches are listed by name and description only.",
		InputSchema: schema([]string{"query"}, map[string]any{
			"query": map[string]any{"type": "string", "description": "The full name of a service, e.g. \"light.turn_on\", or words from its name or description, e.g. \"light.\" or \"notify\"; all words must match"},
			"limit": map[string]any{"type": "integer", "description": "Maximum number of services listed by name, default 100"},
		}),
		call: (*Server).mcpServices,
	},
}

func filePathURL(a mcpArgs) string {
	parts := strings.Split(a.Path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "/api/projects/" + url.PathEscape(a.Project) + "/files/" + strings.Join(parts, "/")
}

func (a mcpArgs) filter() (logbus.Filter, error) {
	f := logbus.Filter{Before: a.Before, Limit: a.Limit, Text: a.Query, Level: slog.LevelDebug}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	f.Limit = min(f.Limit, 500)
	if a.Project != "" {
		f.Project = &a.Project
	}
	if a.Level != "" {
		if err := f.Level.UnmarshalText([]byte(a.Level)); err != nil {
			return f, fmt.Errorf("unknown level %q", a.Level)
		}
	}
	return f, nil
}

func formatLogs(entries []logbus.Entry) string {
	if len(entries) == 0 {
		return "no log lines"
	}
	var sb strings.Builder
	for _, e := range entries {
		project := e.Project
		if project == "" {
			project = "host"
		}
		fmt.Fprintf(&sb, "%d %s %s [%s] %s", e.Seq, e.Time.Local().Format("2006-01-02 15:04:05"), e.Level, project, e.Msg)
		for k, v := range e.Attrs {
			if k != "project" {
				fmt.Fprintf(&sb, " %s=%s", k, v)
			}
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// api runs a request against the REST API the web UI uses, so the tools
// follow the same rules (path checks, atomic writes, rebuilds).
func (s *Server) api(ctx context.Context, method, target, body string) (string, error) {
	rec := httptest.NewRecorder()
	s.mcpAPI.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, method, target, strings.NewReader(body)))
	out := strings.TrimSpace(rec.Body.String())
	switch {
	case rec.Code >= 400:
		return "", fmt.Errorf("%s", out)
	case rec.Code >= 300: // the router redirects paths with "..", "//" etc.
		return "", fmt.Errorf("invalid path")
	}
	return out, nil
}

func (s *Server) status(name string) (project.Status, bool) {
	for _, st := range s.mgr.Statuses() {
		if st.Name == name {
			return st, true
		}
	}
	return project.Status{}, false
}

// mcpBuildTimeout is long enough for a first build with cold caches.
const mcpBuildTimeout = 3 * time.Minute

func (s *Server) mcpBuild(ctx context.Context, a mcpArgs) (string, error) {
	before, ok := s.status(a.Project)
	if !ok {
		return "", fmt.Errorf("no project %q", a.Project)
	}
	var seq int64
	if h := s.bus.History(); len(h) > 0 {
		seq = h[len(h)-1].Seq
	}
	// A build that is already running may have started before the last
	// change: wait for the one after it.
	want := before.Builds + 1
	if before.Building {
		want++
	}
	s.mgr.Trigger(a.Project)
	ctx, cancel := context.WithTimeout(ctx, mcpBuildTimeout)
	defer cancel()
	st := before
	for st.Builds < want {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the build is still running after %s; see list_projects", mcpBuildTimeout)
		case <-time.After(50 * time.Millisecond):
		}
		if st, ok = s.status(a.Project); !ok {
			return "", fmt.Errorf("project %q was removed", a.Project)
		}
	}
	if st.BuildError != "" {
		msg := "build failed"
		if st.Running {
			msg += " (the previous version keeps running)"
		}
		return "", fmt.Errorf("%s:\n%s", msg, st.BuildError)
	}
	// Give the program a moment to start (or crash).
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
	st, _ = s.status(a.Project)
	var recent []logbus.Entry
	for _, e := range s.bus.History() {
		if e.Seq > seq && e.Project == a.Project {
			recent = append(recent, e)
		}
	}
	state := "running"
	if !st.Running {
		state = "but NOT running: the program exited right after its start, the log lines below say why"
	}
	return fmt.Sprintf("build ok, %s (restarts after crashes: %d)\n\n%s", state, st.Restarts, formatLogs(recent)), nil
}

func (s *Server) mcpEntities(ctx context.Context, a mcpArgs) (string, error) {
	raw, err := s.api(ctx, "GET", "/api/entities", "")
	if err != nil {
		return "", err
	}
	var all []struct {
		ID    string `json:"entity_id"`
		Ref   string `json:"ref"`
		State string `json:"state"`
		Attrs struct {
			Name string `json:"friendly_name"`
		} `json:"attributes"`
	}
	if err := json.Unmarshal([]byte(raw), &all); err != nil {
		return "", err
	}
	if a.Limit <= 0 {
		a.Limit = 50
	}
	words := strings.Fields(strings.ToLower(a.Query))
	var sb strings.Builder
	n := 0
	for _, e := range all {
		hay := strings.ToLower(e.ID + " " + e.Ref + " " + e.Attrs.Name)
		match := true
		for _, w := range words {
			match = match && strings.Contains(hay, w)
		}
		if !match {
			continue
		}
		if n++; n > a.Limit {
			continue
		}
		ref := e.Ref
		if ref == "" {
			ref = "(not generated yet)"
		}
		fmt.Fprintf(&sb, "%s\t%s\t%s\t%s\n", ref, e.ID, e.State, e.Attrs.Name)
	}
	switch {
	case n == 0:
		return "no entity matches", nil
	case n > a.Limit:
		fmt.Fprintf(&sb, "... and %d more; narrow the query\n", n-a.Limit)
	}
	return sb.String(), nil
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// mcpVersions are the protocol revisions this subset is valid for, newest
// first.
var mcpVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

// MCPHandler serves the MCP endpoint at /mcp/<secret>. The secret in the
// path is the credential: the endpoint has the same power as the web UI.
func (s *Server) MCPHandler(secret string) http.Handler {
	api := http.NewServeMux()
	s.routes(api)
	s.mcpAPI = api
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.URL.Path), []byte("/mcp/"+secret)) != 1 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req rpcRequest
		body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 2*maxFileSize))
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": nil, "error": rpcError{-32700, "parse error"}})
			return
		}
		if req.ID == nil { // a notification
			w.WriteHeader(http.StatusAccepted)
			return
		}
		res := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if result, err := s.mcpCall(r.Context(), req); err != nil {
			res["error"] = err
		} else {
			res["result"] = result
		}
		writeJSON(w, res)
	})
}

func (s *Server) mcpCall(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		version := mcpVersions[0]
		for _, v := range mcpVersions {
			if v == p.ProtocolVersion {
				version = v
			}
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "gohomeassistant", "version": "1"},
			"instructions":    mcpInstructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": mcpTools}, nil
	case "tools/call":
		var p struct {
			Name      string  `json:"name"`
			Arguments mcpArgs `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{-32602, err.Error()}
		}
		for _, t := range mcpTools {
			if t.Name != p.Name {
				continue
			}
			text, err := t.call(s, ctx, p.Arguments)
			if err != nil {
				text = err.Error()
			}
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": err != nil}, nil
		}
		return nil, &rpcError{-32602, "unknown tool " + p.Name}
	}
	return nil, &rpcError{-32601, "method not found: " + req.Method}
}

// MCPSecret returns the secret of the MCP endpoint, creating it in file on
// first use. Delete the file to get a new one.
func MCPSecret(file string) (string, error) {
	if b, err := os.ReadFile(file); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(b)
	return secret, os.WriteFile(file, []byte(secret+"\n"), 0o600)
}
