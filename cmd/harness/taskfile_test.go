package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"pancakes-harness/internal/backend"
	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/hermes"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/router"
	"pancakes-harness/internal/runtime"
	"pancakes-harness/internal/tools"
)

func TestTaskCatalog(t *testing.T) {
	data := []byte(`{"tasks":[{"name":"release","desc":"publish"},{"name":"cactus:read","desc":"read file","summary":"{\"parameters\":{\"type\":\"object\"}}"}]}`)
	catalog, err := parseTaskCatalog(data)
	if err != nil || len(catalog.Tools) != 1 {
		t.Fatalf("catalog: %+v %v", catalog, err)
	}
	spec := catalog.Tools[0]
	if spec.Name != "read" || spec.Description != "read file" || spec.ReadOnly || string(spec.Parameters) != `{"type":"object"}` {
		t.Fatalf("unexpected exported schema: %+v", spec)
	}
	for _, bad := range []string{
		`{"tasks":[{"name":"release"}]}`,
		`{"tasks":[{"name":"cactus:read","desc":"read","summary":"invalid"}]}`,
		strings.Replace(string(data), "object", "array", 1),
		strings.Replace(string(data), "parameters", "missing", 1),
		strings.Replace(string(data), "cactus:read", "cactus:read=other", 1),
	} {
		if _, err := parseTaskCatalog([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	for _, args := range [][]string{
		{"-router-mode", "local"},
		{"-router-mode", "hermes", "-router-commands", "commands.json"},
		{"-router-mode", "hermes", "-router-tools", "tools.json"},
	} {
		if _, err := parseLauncherFlags(append(args, "-router-taskfile", "Taskfile.yml"), func(string) string { return "" }); err == nil {
			t.Errorf("accepted conflicting flags %v", args)
		}
	}
}

// Use the shipped Taskfile in an isolated workspace, including its real
// adapter. CI and the Nix check supply Go Task.
func taskWorkspace(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("task"); err != nil {
		t.Skip("run in nix develop for Go Task")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "workspace")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Taskfile.yml", "scripts/cactus_tool.py"} {
		data, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestTaskfileOperations(t *testing.T) {
	dir := taskWorkspace(t)
	const file = "file with 'quotes' & spaces.txt"
	const literal = "-n '[a-z]' $(touch sentinel)"
	content := "first\n" + literal + "\nlast\n"
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "large"), []byte(strings.Repeat("雪", 500)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "binary"), []byte("\x00Atlas\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseServeConfig([]string{
		"-router-mode", "hermes", "-router-taskfile", filepath.Join(dir, "Taskfile.yml"),
		"-router-needle-engine", "needle3", "-router-needle-weights", "weights",
	}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	r, err := buildRouter(cfg.launcher)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := buildRunner(cfg.launcher, r)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status().ToolCount != 4 || r.HasTool("release") || runner.HasTool("build") {
		t.Fatalf("exported tasks: %v", r.ToolNames())
	}
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		want       string
	}{
		{"literal grep", "grep", map[string]any{"path": file, "pattern": literal}, "2:" + literal},
		{"no match", "grep", map[string]any{"path": file, "pattern": "absent"}, "No matches."},
		{"batch grep", "grep", map[string]any{"path": file, "additional_paths": []string{"binary"}, "pattern": "Atlas"}, fmt.Sprintf("%q: No matches.\n\"binary\": Binary file matches.", file)},
		{"batch invalid path", "grep", map[string]any{"path": file, "additional_paths": []string{"link"}, "pattern": literal}, ""},
		{"batch invalid type", "grep", map[string]any{"path": file, "additional_paths": "binary", "pattern": literal}, ""},
		{"batch too large", "grep", map[string]any{"path": file, "additional_paths": strings.Fields(strings.Repeat("binary ", 8)), "pattern": literal}, ""},
		{"batch unsupported", "wc", map[string]any{"path": file, "additional_paths": []string{"binary"}}, ""},
		{"binary match", "grep", map[string]any{"path": "binary", "pattern": "Atlas"}, "Binary file matches."},
		{"binary no match", "grep", map[string]any{"path": "binary", "pattern": "absent"}, "No matches."},
		{"head", "head", map[string]any{"path": file, "lines": 1}, "first"},
		{"decimal count", "head", map[string]any{"path": file, "lines": json.Number("1.0")}, "first"},
		{"exponent count", "tail", map[string]any{"path": file, "lines": json.Number("1e0")}, "last"},
		{"fractional count", "tail", map[string]any{"path": file, "lines": json.Number("1.00000000000000001")}, ""},
		{"default lines", "head", map[string]any{"path": file}, strings.TrimSuffix(content, "\n")},
		{"tail", "tail", map[string]any{"path": file, "lines": 1}, "last"},
		{"line count", "wc", map[string]any{"path": file}, "3"},
		{"missing file", "grep", map[string]any{"path": "missing", "pattern": "x"}, ""},
		{"missing argument", "grep", map[string]any{"path": file}, ""},
		{"non-string pattern", "grep", map[string]any{"path": file, "pattern": false}, ""},
		{"string count", "head", map[string]any{"path": file, "lines": "1"}, ""},
		{"boolean count", "tail", map[string]any{"path": file, "lines": true}, ""},
		{"extra argument", "wc", map[string]any{"path": file, "command": "build"}, ""},
		{"outside workspace", "head", map[string]any{"path": "../outside"}, ""},
		{"outside symlink", "head", map[string]any{"path": "link"}, ""},
		{"out of range", "tail", map[string]any{"path": file, "lines": 51}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := runner.Run(context.Background(), tools.Request{Tool: tc.tool, CallID: "test", Args: tc.args})
			if resp.CallID != "test" || resp.OK != (tc.want != "") || resp.Summary != tc.want {
				t.Fatalf("got %+v error %v", resp, resp.Error)
			}
			if !resp.OK && (resp.Error == nil || resp.Error.Type != tools.ErrorTypeTool) {
				t.Fatalf("expected a structured tool failure, got %+v", resp.Error)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(dir, "sentinel")); !os.IsNotExist(err) {
		t.Fatal("pattern was interpreted as a command")
	}
	resp := runner.Run(context.Background(), tools.Request{Tool: "head", CallID: "large", Args: map[string]any{"path": "large"}})
	if !resp.OK || len(resp.Summary) > 1024 || resp.Result["omitted"] != true || !strings.HasSuffix(resp.Summary, "[more output omitted]") {
		t.Fatalf("expected explicit bounded summary, got %+v", resp)
	}
	resp = runner.Run(context.Background(), tools.Request{Tool: "grep", CallID: "batch", Args: map[string]any{
		"path": "large", "additional_paths": []string{file}, "pattern": "雪",
	}})
	if !resp.OK || len(resp.Summary) > 1024 || resp.Result["omitted"] != true || !strings.Contains(resp.Summary, "[more output omitted]") || !strings.HasSuffix(resp.Summary, "No matches.") {
		t.Fatalf("expected room for both files, got %+v", resp)
	}
	for _, tc := range []struct{ tool, adapter, want string }{
		{"release", "raise SystemExit(1)", tools.ErrorTypeExec},
		{"wc", "raise SystemExit(7)", tools.ErrorTypeExec},
		{"wc", "print('invalid response')", tools.ErrorTypeSchema},
		{"wc", `print('{"ok":true,"call_id":"wrong","summary":"ok","result":{},"artifacts":[]}')`, tools.ErrorTypeSchema},
	} {
		if err := os.WriteFile(filepath.Join(dir, "scripts", "cactus_tool.py"), []byte(tc.adapter), 0600); err != nil {
			t.Fatal(err)
		}
		resp := runner.Run(context.Background(), tools.Request{Tool: tc.tool, CallID: "failure", Args: map[string]any{"path": file}})
		if resp.OK || resp.CallID != "failure" || resp.Error == nil || resp.Error.Type != tc.want {
			t.Fatalf("%s: expected %s, got %+v", tc.tool, tc.want, resp)
		}
	}
}

func TestSingleReadLanes(t *testing.T) {
	dir := taskWorkspace(t)
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("one\nAtlas\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var decisions, bindings atomic.Int32
	models := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/decision":
			decisions.Add(1)
			var input struct {
				Questions map[string]struct{ Criteria map[string]string }
			}
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			for label, description := range input.Questions["lane"].Criteria {
				if strings.HasPrefix(description, "head:") {
					fmt.Fprintf(w, `{"status":"selected","pick":%q,"probability":0.95,"margin":0.7}`, label)
					return
				}
			}
			t.Error("missing head choice")
		case "/bind":
			bindings.Add(1)
			var input struct {
				Prompt string
				Tools  []router.ToolSpec
			}
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Tools) != 1 || input.Tools[0].Name != "head" || input.Prompt != "first line of notes.txt" {
				t.Errorf("unexpected binding %+v", input)
			}
			fmt.Fprint(w, `{"function_calls":[{"name":"head","arguments":{"path":"notes.txt","lines":1}}]}`)
		default:
			t.Error("unexpected endpoint")
		}
	}))
	defer models.Close()
	cfg, err := parseServeConfig([]string{
		"-router-mode", "hermes", "-router-taskfile", filepath.Join(dir, "Taskfile.yml"),
		"-hermes-decision", "http", "-router-decision-endpoint", models.URL + "/decision",
		"-router-caller-endpoint", models.URL + "/bind",
	}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	r, err := buildRouter(cfg.launcher)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := buildRunner(cfg.launcher, r)
	if err != nil {
		t.Fatal(err)
	}
	db := backend.NewMemoryBackend()
	s, err := runtime.StartSession(runtime.Config{SessionID: "s", Backend: db, ModelAdapter: model.MockAdapter{}, ToolRunner: runner, Router: r})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, question := range []string{"/tool head first line of notes.txt", "first line of notes.txt"} {
		result, err := s.HandleUserTurn(ctx, "main", question)
		if err != nil || result.Answer != "one" || result.PacketEnvelopeBytes != 0 {
			t.Fatalf("single read: %+v %v", result, err)
		}
	}
	disabled := false
	rd, err := r.Route(ctx, router.RouteInput{Question: "/tool head first line of notes.txt", AllowTools: &disabled})
	if err != nil || rd.Action != router.ActionDecline || decisions.Load() != 1 || bindings.Load() != 2 {
		t.Fatalf("disabled route %+v, decisions=%d bindings=%d err=%v", rd, decisions.Load(), bindings.Load(), err)
	}
	events, err := db.ListEventsBySession(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == eventlog.KindPacketSent || event.Kind == eventlog.KindResponseReceived {
			t.Fatalf("unexpected planner receipt %+v", event)
		}
	}
}

func TestHermesTaskfileTurns(t *testing.T) {
	for _, tc := range []struct{ tool, question, args, want string }{
		{"grep", "find Atlas in notes.txt", `{"path":"notes.txt","pattern":"Atlas"}`, "2:Atlas is blue"},
		{"grep", "find Atlas in notes.txt and log.txt", `{"path":"notes.txt","additional_paths":["log.txt"],"pattern":"Atlas"}`, "\"notes.txt\": 2:Atlas is blue\n\"log.txt\": 1:Atlas started"},
		{"grep", "find a single space in notes.txt", `{"path":"notes.txt","pattern":" "}`, "2:Atlas is blue"},
		{"head", "read first 1 line of notes.txt", `{"path":"notes.txt","lines":1}`, "one"},
		{"head", "read first line of code.txt", `{"path":"code.txt","lines":1}`, "\treturn 1  "},
		{"tail", "read last line of code.txt", `{"path":"code.txt","lines":1}`, "  "},
		{"tail", "read last 1 line of notes.txt", `{"path":"notes.txt","lines":1}`, "Atlas is blue"},
		{"wc", "count lines in notes.txt", `{"path":"notes.txt"}`, "2"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			checkTaskTurn(t, tc.tool, tc.question, tc.args, tc.want)
		})
	}
}

func checkTaskTurn(t *testing.T, tool, question, args, want string) {
	t.Helper()
	dir := taskWorkspace(t)
	for name, body := range map[string]string{
		"notes.txt":   "one\nAtlas is blue\n",
		"code.txt":    "\treturn 1  \n  \n",
		"log.txt":     "Atlas started\n",
		"needle.json": fmt.Sprintf(`{"function_calls":[{"name":%q,"arguments":%s}]}`, tool, args),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.Messages) != 1 {
			t.Error("expected one message")
			return
		}
		input := body.Messages[0].Content
		if !strings.Contains(input, tool) || strings.Contains(input, "properties") || strings.Contains(input, "release") {
			t.Errorf("unexpected planner input %s", input)
		}
		step := fmt.Sprintf(`{"tool":%q,"task":%q,"p":0.95,"margin":0.8,"return_summary":true}`, tool, question)
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, step)
	}))
	defer upstream.Close()
	cfg := launcherConfig{routerTaskfile: filepath.Join(dir, "Taskfile.yml")}
	catalog, err := taskCatalog(cfg.routerTaskfile)
	if err != nil {
		t.Fatal(err)
	}
	r := router.New(router.Config{
		Catalog:    catalog,
		Planner:    hermes.NewForTest(upstream.URL),
		ToolCaller: router.ReplayToolCaller{Path: filepath.Join(dir, "needle.json")},
	})
	runner, err := buildRunner(cfg, r)
	if err != nil {
		t.Fatal(err)
	}
	db := backend.NewMemoryBackend()
	s, err := runtime.StartSession(runtime.Config{
		SessionID: "s", Backend: db, ModelAdapter: model.MockAdapter{},
		ToolRunner: runner, Router: r,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	result, err := s.HandleUserTurn(ctx, "main", question)
	if err != nil || result.Answer != want {
		t.Fatalf("result %+v, err %v", result, err)
	}
	events, err := db.ListEventsBySession(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == eventlog.KindToolResult && e.Meta["summary"] == result.Answer {
			return
		}
	}
	t.Fatalf("missing %s result on event spine", tool)
}
