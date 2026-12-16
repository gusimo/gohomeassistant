package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gusimo/gohomeassistant/internal/codegen"
	"github.com/gusimo/gohomeassistant/internal/ha"
	"github.com/gusimo/gohomeassistant/internal/hatest"
	"github.com/gusimo/gohomeassistant/internal/logbus"
	"github.com/gusimo/gohomeassistant/internal/project"
)

// mcpClient calls tools like a coding agent does.
type mcpClient struct {
	t   *testing.T
	url string
	id  int
}

func (c *mcpClient) rpc(method string, params any) map[string]json.RawMessage {
	c.t.Helper()
	c.id++
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params})
	res, err := http.Post(c.url, "application/json", strings.NewReader(string(body)))
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	var msg struct {
		Result map[string]json.RawMessage
		Error  *rpcError
	}
	if err := json.NewDecoder(res.Body).Decode(&msg); err != nil || msg.Error != nil {
		c.t.Fatalf("%s: status %d, decode %v, error %+v", method, res.StatusCode, err, msg.Error)
	}
	return msg.Result
}

// tool returns the text of a tool call and whether it is an error.
func (c *mcpClient) tool(name string, args map[string]any) (string, bool) {
	c.t.Helper()
	res := c.rpc("tools/call", map[string]any{"name": name, "arguments": args})
	var content []struct{ Text string }
	json.Unmarshal(res["content"], &content)
	if len(content) != 1 {
		c.t.Fatalf("%s: content %s", name, res["content"])
	}
	return content[0].Text, string(res["isError"]) == "true"
}

func TestMCP(t *testing.T) {
	root := t.TempDir()
	root, _ = filepath.EvalSymlinks(root)
	demo := filepath.Join(root, "projects", "demo")
	os.MkdirAll(filepath.Join(demo, ".git"), 0o755)
	os.WriteFile(filepath.Join(demo, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644)
	os.WriteFile(filepath.Join(demo, "main.go"), []byte("package main\n\nimport \"time\"\n\nfunc main() { println(\"version one\"); time.Sleep(time.Hour) }\n"), 0o644)
	os.WriteFile(filepath.Join(demo, ".git", "config"), []byte("secret"), 0o644)

	bus, err := logbus.Open(filepath.Join(root, "logs"), 100)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(logbus.NewHandler(slog.NewTextHandler(io.Discard, nil), bus))
	mgr, err := project.NewManager(project.Config{Root: filepath.Join(root, "projects"), BuildDir: filepath.Join(root, "build"), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { mgr.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	secret, err := MCPSecret(filepath.Join(root, "mcp_secret"))
	if err != nil || len(secret) != 32 {
		t.Fatalf("secret %q: %v", secret, err)
	}
	if again, _ := MCPSecret(filepath.Join(root, "mcp_secret")); again != secret {
		t.Fatalf("secret changed: %q, %q", secret, again)
	}
	fake := hatest.New()
	defer fake.Close()
	fake.SetState("light.kitchen", "on")
	fake.SetState("light.hall", "off")
	fake.SetState("switch.kitchen_plug", "off")
	client := ha.New(fake.URL(), hatest.Token, log)
	go client.Run(ctx)
	web := New(mgr, bus, "1.24", log)
	web.HA = client
	web.Refs = func() map[string]string { return map[string]string{"light.kitchen": "ent.Light.Kitchen"} }
	web.EntDir = filepath.Join(root, "ent")
	srv := httptest.NewServer(web.MCPHandler(secret))
	defer srv.Close()

	// Only the secret path answers; the REST API and the UI are not served.
	for _, path := range []string{"/mcp/" + strings.Repeat("0", 32), "/mcp/", "/api/projects", "/"} {
		if code, _ := do(t, "POST", srv.URL+path, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); code != 404 {
			t.Errorf("POST %s: %d, want 404", path, code)
		}
	}
	c := &mcpClient{t: t, url: srv.URL + "/mcp/" + secret}
	if code, _ := do(t, "GET", c.url, ""); code != 405 {
		t.Errorf("GET: %d, want 405", code)
	}
	if code, _ := do(t, "POST", c.url, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); code != 202 {
		t.Errorf("notification: %d, want 202", code)
	}

	init := c.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if string(init["protocolVersion"]) != `"2025-06-18"` {
		t.Errorf("protocol version %s", init["protocolVersion"])
	}
	var tools []struct {
		Name        string
		InputSchema struct{ Type string }
	}
	json.Unmarshal(c.rpc("tools/list", nil)["tools"], &tools)
	if len(tools) != 11 || tools[0].InputSchema.Type != "object" {
		t.Fatalf("tools: %+v", tools)
	}

	// The loop of an agent: read, break, see the error, fix, see the output.
	if text, isErr := c.tool("read_file", map[string]any{"project": "demo", "path": "main.go"}); isErr || !strings.Contains(text, "version one") {
		t.Fatalf("read_file: %q", text)
	}
	if text, isErr := c.tool("build", map[string]any{"project": "demo"}); isErr || !strings.HasPrefix(text, "build ok, running") || !strings.Contains(text, "version one") {
		t.Fatalf("first build: %q", text)
	}
	if text, isErr := c.tool("write_file", map[string]any{"project": "demo", "path": "main.go", "content": "package main\n\nfunc main() { undefinedThing() }\n"}); isErr {
		t.Fatalf("write_file: %q", text)
	}
	text, isErr := c.tool("build", map[string]any{"project": "demo"})
	if !isErr || !strings.Contains(text, "main.go:3") || !strings.Contains(text, "undefinedThing") || !strings.Contains(text, "previous version keeps running") {
		t.Fatalf("broken build: %q", text)
	}
	if text, _ := c.tool("list_projects", nil); !strings.Contains(text, "undefinedThing") {
		t.Fatalf("list_projects: %q", text)
	}
	c.tool("write_file", map[string]any{"project": "demo", "path": "lib/two.go", "content": "package lib\n\nconst Version = \"version two\"\n"})
	c.tool("write_file", map[string]any{"project": "demo", "path": "main.go", "content": "package main\n\nimport (\n\t\"demo/lib\"\n\t\"time\"\n)\n\nfunc main() { println(lib.Version); time.Sleep(time.Hour) }\n"})
	if text, isErr := c.tool("build", map[string]any{"project": "demo"}); isErr || !strings.HasPrefix(text, "build ok, running") || !strings.Contains(text, "version two") {
		t.Fatalf("fixed build: %q", text)
	}
	if text, _ := c.tool("list_files", map[string]any{"project": "demo"}); !strings.Contains(text, "lib/two.go") || strings.Contains(text, ".git") {
		t.Fatalf("list_files: %q", text)
	}

	// Logs come from disk and can be filtered.
	if text, _ := c.tool("logs", map[string]any{"project": "demo", "query": "VERSION"}); !strings.Contains(text, "version one") || !strings.Contains(text, "version two") || strings.Contains(text, "build ok") {
		t.Fatalf("logs: %q", text)
	}
	if text, _ := c.tool("logs", map[string]any{"level": "ERROR"}); !strings.Contains(text, "build failed") || strings.Contains(text, "version one") {
		t.Fatalf("error logs: %q", text)
	}
	if text, isErr := c.tool("logs", map[string]any{"level": "LOUD"}); !isErr {
		t.Fatalf("unknown level: %q", text)
	}
	bus.PublishTrace("demo", bus.History()[0].Time, true, true, json.RawMessage(`{"name":"light.hall","failed":true}`))
	bus.PublishTrace("demo", bus.History()[0].Time, false, true, json.RawMessage(`{"name":"light.kitchen"}`))
	if text, _ := c.tool("traces", map[string]any{"only_failed": true}); !strings.Contains(text, "light.hall") || strings.Contains(text, "light.kitchen") {
		t.Fatalf("failed traces: %q", text)
	}
	if text, _ := c.tool("traces", nil); !strings.Contains(text, "light.kitchen") {
		t.Fatalf("traces: %q", text)
	}

	// A new project starts from the template, in its own repository.
	if text, isErr := c.tool("create_project", map[string]any{"project": "lights"}); isErr {
		t.Fatalf("create_project: %q", text)
	}
	if text, _ := c.tool("read_file", map[string]any{"project": "lights", "path": "main.go"}); !strings.Contains(text, "ha.MustConnect()") {
		t.Fatalf("main.go of the new project: %q", text)
	}
	if text, _ := c.tool("list_projects", nil); !strings.Contains(text, `"name": "lights"`) {
		t.Fatalf("list_projects after create_project: %q", text)
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "lights", ".git")); err != nil {
		t.Errorf("new project is not a git repository: %v", err)
	}
	for _, name := range []string{"lights", "Lights", "../x", ""} {
		if text, isErr := c.tool("create_project", map[string]any{"project": name}); !isErr {
			t.Errorf("create_project %q: %q", name, text)
		}
	}

	// Entities come with the Go expression to use.
	entities := func(args map[string]any) string {
		t.Helper()
		for range 100 { // until the client is connected
			if text, isErr := c.tool("search_entities", args); !isErr {
				return text
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("search_entities keeps failing")
		return ""
	}
	if text := entities(map[string]any{"query": "LIGHT kitchen"}); text != "ent.Light.Kitchen\tlight.kitchen\ton\t\n" {
		t.Fatalf("search_entities: %q", text)
	}
	if text := entities(map[string]any{"query": "", "limit": 2}); strings.Count(text, "\n") != 3 || !strings.Contains(text, "and 1 more") {
		t.Fatalf("limited search_entities: %q", text)
	}
	if text := entities(map[string]any{"query": "garage"}); text != "no entity matches" {
		t.Fatalf("search_entities without match: %q", text)
	}

	// Services come as the generated code offers them.
	if text, isErr := c.tool("search_services", map[string]any{"query": "light"}); !isErr || !strings.Contains(text, "not generated yet") {
		t.Fatalf("search_services before generation: %q", text)
	}
	var states []codegen.State
	var services codegen.Services
	json.Unmarshal([]byte(`[{"entity_id":"light.kitchen","attributes":{}},{"entity_id":"switch.plug","attributes":{}}]`), &states)
	json.Unmarshal([]byte(`{
		"light":{
			"turn_on":{"name":"Turn on","description":"Turns on one or more lights.","fields":{
				"brightness_pct":{"description":"Brightness in percent.","selector":{"number":{"min":0,"max":100}}},
				"advanced":{"fields":{"effect":{"required":true,"selector":{"text":{}}}}}},
				"target":{"entity":[{"domain":["light"]}]}},
			"turn_off":{"name":"Turn off","fields":{},"target":{"entity":[{"domain":["light"]}]}},
			"toggle":{"fields":{},"target":{"entity":[{"domain":["light"]}]}}},
		"homeassistant":{
			"turn_on":{"name":"Generic turn on","fields":{},"target":{"entity":[{}]}},
			"turn_off":{"fields":{},"target":{"entity":[{}]}},
			"toggle":{"fields":{},"target":{"entity":[{}]}},
			"restart":{"name":"Restart","fields":{}}},
		"notify":{"notify":{"description":"Sends a notification.","fields":{"message":{"required":true,"selector":{"text":{}}}}}}}`), &services)
	files, _, err := codegen.Generate(states, services)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(web.EntDir, "p"), 0o755)
	os.WriteFile(filepath.Join(web.EntDir, "ent.go"), files.Ent, 0o644)
	os.WriteFile(filepath.Join(web.EntDir, "p", "p.go"), files.Params, 0o644)

	text, _ = c.tool("search_services", map[string]any{"query": "light.turn_on"})
	for _, want := range []string{
		"light.turn_on: Turn on. Turns on one or more lights\n",
		"method of light entities: <entity>.TurnOn(p.LightTurnOn{...})",
		"on any target: ent.Svc.Light.TurnOn(ha.Target{",
		"BrightnessPct float64 // ",
		"Brightness in percent",
		"Effect string // ",
		"Extra map[string]any",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("search_services light.turn_on lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "turn_off") || strings.Contains(text, "homeassistant.turn_on") {
		t.Errorf("the full name should match one service only:\n%s", text)
	}
	if text, _ := c.tool("search_services", map[string]any{"query": "restart"}); !strings.Contains(text, "call: ent.Svc.Homeassistant.Restart(p.HomeassistantRestart{...})") || !strings.Contains(text, "only has Extra") {
		t.Errorf("service without target:\n%s", text)
	}
	// Many matches: names only.
	text, _ = c.tool("search_services", map[string]any{"query": "t"})
	if strings.Count(text, "\n") < 8 || !strings.Contains(text, "notify.notify\tSends a notification\n") || strings.Contains(text, "Fields of") {
		t.Errorf("list of services:\n%s", text)
	}
	if text, _ := c.tool("search_services", map[string]any{"query": "t", "limit": 2}); !strings.Contains(text, "and 6 more") {
		t.Errorf("limited list of services:\n%s", text)
	}
	if text, _ := c.tool("search_services", map[string]any{"query": "vacuum"}); text != "no service matches" {
		t.Errorf("search_services without match: %q", text)
	}

	// The same limits as the web UI.
	for _, args := range []map[string]any{
		{"project": "demo", "path": "../../outside.txt"},
		{"project": "demo", "path": ".git/config"},
		{"project": "../projects/demo", "path": "main.go"},
		{"project": "nope", "path": "main.go"},
	} {
		if text, isErr := c.tool("read_file", args); !isErr {
			t.Errorf("read_file %v: %q", args, text)
		}
		args["content"] = "x"
		if text, isErr := c.tool("write_file", args); !isErr {
			t.Errorf("write_file %v: %q", args, text)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "outside.txt")); err == nil {
		t.Error("wrote outside the project")
	}
	if text, isErr := c.tool("delete_file", map[string]any{"project": "demo", "path": "go.mod"}); !isErr {
		t.Errorf("delete go.mod: %q", text)
	}
	if text, isErr := c.tool("delete_file", map[string]any{"project": "demo", "path": "lib/two.go"}); isErr {
		t.Errorf("delete_file: %q", text)
	}
	if text, isErr := c.tool("build", map[string]any{"project": "nope"}); !isErr {
		t.Errorf("build of unknown project: %q", text)
	}
}
