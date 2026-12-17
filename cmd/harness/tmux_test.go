package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pancakes-harness/internal/backend"
	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/hermes"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/router"
	"pancakes-harness/internal/runtime"
	"pancakes-harness/internal/tools"
)

type tmuxWorkspace struct {
	dir     string
	socket  string
	catalog router.Catalog
	runner  *tools.Runner
}

func newTmuxWorkspace(t *testing.T) tmuxWorkspace {
	t.Helper()
	t.Setenv("PANCAKES_TMUX_NOTIFY", "")
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("run in nix develop for tmux")
	}
	dir, err := filepath.EvalSymlinks(taskWorkspace(t))
	if err != nil {
		t.Fatal(err)
	}
	// Replace the expensive jobs with deterministic interactive, failing,
	// and successful processes. Running the actual test job would recurse.
	for _, name := range []string{"Taskfile.yml", "Taskfile.tmux.yml", "scripts/tmux_tool.py", "scripts/pancakes.tmux.conf"} {
		data, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		body := strings.NewReplacer(
			"go test -race -p 1 ./...", "python3 -c 'print(open(\"answer\").read())'",
			"go vet ./...", "exit 42",
			"go run ./cmd/demo-cli", "cat",
		).Replace(string(data))
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "answer"), []byte("fixture ready"), 0600); err != nil {
		t.Fatal(err)
	}
	socket := fmt.Sprintf("pancakes-%.10x", sha256.Sum256([]byte(dir)))
	t.Cleanup(func() {
		// Clean up only this fixture's private server, even on a failed assertion.
		_ = exec.Command("tmux", "-L", socket, "kill-server").Run()
	})
	cfg := launcherConfig{routerTaskfile: filepath.Join(dir, "Taskfile.tmux.yml")}
	catalog, err := taskCatalog(cfg.routerTaskfile)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := buildRunner(cfg, router.New(router.Config{
		Catalog: catalog, Planner: hermes.NewForTest(""), ToolCaller: router.ReplayToolCaller{Path: filepath.Join(dir, "caller.json")},
	}))
	if err != nil {
		t.Fatal(err)
	}
	return tmuxWorkspace{dir, socket, catalog, runner}
}

func (w tmuxWorkspace) run(t *testing.T, op string, args map[string]any) string {
	t.Helper()
	resp := w.runner.Run(context.Background(), tools.Request{Tool: "tmux_" + op, CallID: "tmux-test", Args: args, TimeoutMS: 10000})
	if !resp.OK || resp.CallID != "tmux-test" || len(resp.Summary) > 1024 || resp.Summary == "" {
		t.Fatalf("%s %v: %+v error=%v", op, args, resp, resp.Error)
	}
	return resp.Summary
}

func TestTmuxLifecycle(t *testing.T) {
	w := newTmuxWorkspace(t)
	if got := w.run(t, "list", map[string]any{}); got != "No workspace panes." {
		t.Fatal(got)
	}
	if got := w.run(t, "new_session", map[string]any{"name": "one", "job": "test"}); got != "$0 @0 %0" {
		t.Fatal(got)
	}
	hooks, err := exec.Command("tmux", "-L", w.socket, "show-hooks", "-g", "pane-died").Output()
	if err != nil || strings.Contains(string(hooks), "notify-send") {
		t.Fatalf("expected notifications off by default: %s %v", hooks, err)
	}
	capture := map[string]any{"pane": "%0", "wait_seconds": 3, "lines": 1}
	if got := w.run(t, "capture", capture); strings.TrimRight(got, " ") != "%0 exited=0\nfixture ready" {
		t.Fatalf("completed pane: %q", got)
	}
	if err := os.WriteFile(filepath.Join(w.dir, "answer"), []byte(strings.Repeat("雪", 500)+" done"), 0600); err != nil {
		t.Fatal(err)
	}
	w.run(t, "rerun", map[string]any{"pane": "%0"})
	if got := w.run(t, "capture", capture); !strings.Contains(got, "[earlier output omitted]") || !strings.HasSuffix(strings.TrimRight(got, " "), "雪 done") || strings.Contains(got, "�") {
		t.Fatalf("rerun tail: %q", got)
	}
	if got := w.run(t, "new_window", map[string]any{"session": "$0", "job": "vet"}); got != "$0 @1 %1" {
		t.Fatal(got)
	}
	if got := w.run(t, "capture", map[string]any{"pane": "%1", "wait_seconds": 3}); !strings.HasPrefix(got, "%1 exited=") || strings.HasPrefix(got, "%1 exited=0") {
		t.Fatalf("failed job: %q", got)
	}
	w.run(t, "rename", map[string]any{"target": "$0", "name": "renamed"})
	w.run(t, "rename", map[string]any{"target": "@1", "name": "checks"})
	w.run(t, "select", map[string]any{"pane": "%1"})
	if got := w.run(t, "list", map[string]any{}); !strings.Contains(got, "$0 @1 %1 renamed/checks 80x24 active exited=") {
		t.Fatal(got)
	}
	w.run(t, "close", map[string]any{"target": "@1"})
	if got := w.run(t, "list", map[string]any{}); strings.Contains(got, "@1") || !strings.Contains(got, "@0") {
		t.Fatal(got)
	}
	w.run(t, "close", map[string]any{"target": "$0"})
	if got := w.run(t, "list", map[string]any{}); got != "No workspace panes." {
		t.Fatal(got)
	}
}

func TestTmuxBaguaBorders(t *testing.T) {
	w := newTmuxWorkspace(t)
	w.run(t, "new_session", map[string]any{"name": "forge", "job": "demo"})
	tmux := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("tmux", append([]string{"-u", "-L", w.socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v %s", args, err, out)
		}
		return string(out)
	}
	assertBorder := func(pane, glyph, caption string) {
		t.Helper()
		border := tmux("display-message", "-p", "-t", pane, "#{E:pane-border-format}")
		if !strings.Contains(border, glyph) || !strings.Contains(border, caption) || !strings.Contains(border, pane) {
			t.Errorf("expected %s %s on %s, got %q", glyph, caption, pane, border)
		}
	}
	assertBorder("%0", "☳", "[demo running]")
	tmux("select-pane", "-d", "-t", "%0")
	assertBorder("%0", "☴", "[demo input paused]")
	tmux("copy-mode", "-t", "%0")
	assertBorder("%0", "☲", "[reading demo]")

	w.run(t, "split", map[string]any{"pane": "%0", "direction": "right", "job": "test"})
	w.run(t, "rename", map[string]any{"target": "@0", "name": "checks"})
	got := w.run(t, "capture", map[string]any{"pane": "%1", "wait_seconds": 3, "lines": 1})
	if strings.TrimSpace(got) != "%1 exited=0\nfixture ready" {
		t.Fatalf("unexpected tool output: %q", got)
	}
	assertBorder("%1", "☰", "[test passed] — exit 0")
	w.run(t, "new_window", map[string]any{"session": "$0", "job": "vet"})
	w.run(t, "capture", map[string]any{"pane": "%2", "wait_seconds": 3})
	assertBorder("%2", "☶", "[vet failed] — exit ")
}

func TestTmuxCaptureWaitsForExitCode(t *testing.T) {
	w := newTmuxWorkspace(t)
	// tmux reports pane_dead as soon as the terminal closes, even when
	// the process still has cleanup to do before returning its exit code.
	const cleanup = `
import os, signal, time
signal.signal(signal.SIGHUP, signal.SIG_IGN)
os.closerange(0, 256)
time.sleep(0.8)
os._exit(43)
`
	cmd := exec.Command("tmux", "-L", w.socket, "-f", "scripts/pancakes.tmux.conf",
		"new-session", "-d", "python3", "-c", cleanup)
	cmd.Dir = w.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start cleanup job: %s %v", out, err)
	}
	got := w.run(t, "capture", map[string]any{"pane": "%0", "wait_seconds": 3})
	if !strings.HasPrefix(got, "%0 exited=43\n") {
		t.Fatalf("missing final status: %q", got)
	}
}

func TestTmuxCaptureWhitespace(t *testing.T) {
	w := newTmuxWorkspace(t)
	// tmux 3.2 pads short rows, so use a line wider than its initial allocation.
	line := strings.Repeat("x", 30) + "  "
	if err := os.WriteFile(filepath.Join(w.dir, "answer"), []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	w.run(t, "new_session", map[string]any{"name": "spaces", "job": "test"})
	got := w.run(t, "capture", map[string]any{"pane": "%0", "wait_seconds": 3, "lines": 1})
	if !strings.HasPrefix(got, "%0 exited=0\n"+line) {
		t.Fatalf("lost trailing spaces: %q", got)
	}
}

func TestTmuxCapturePaddedRows(t *testing.T) {
	w := newTmuxWorkspace(t)
	var lines []string
	for i := 1; i <= 100; i++ {
		lines = append(lines, fmt.Sprintf("row-%03d", i))
	}
	// Older tmux versions pad these rows to 20 cells. Explicitly padded
	// input exercises the same overflow path on newer versions.
	for _, padding := range []string{"", strings.Repeat(" ", 13)} {
		content := strings.Join(lines, padding+"\n") + padding
		if err := os.WriteFile(filepath.Join(w.dir, "answer"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if padding == "" {
			w.run(t, "new_session", map[string]any{"name": "rows", "job": "test"})
		} else {
			w.run(t, "rerun", map[string]any{"pane": "%0"})
		}
		got := w.run(t, "capture", map[string]any{"pane": "%0", "wait_seconds": 3, "lines": 100})
		if !strings.HasSuffix(got, strings.Join(lines, "\n")) || strings.Contains(got, "[earlier output omitted]") {
			t.Fatalf("expected all 100 lines, got %q", got)
		}
		if padding != "" && !strings.Contains(got, "[trailing spaces omitted]") {
			t.Fatal("missing whitespace omission marker")
		}
	}
}

func TestTmuxInteractivePanes(t *testing.T) {
	w := newTmuxWorkspace(t)
	w.run(t, "new_session", map[string]any{"name": "session", "job": "demo"})
	for i, direction := range []string{"right", "down"} {
		got := w.run(t, "split", map[string]any{"pane": "%0", "job": "demo", "direction": direction})
		if got != fmt.Sprintf("$0 @0 %%%d", i+1) {
			t.Fatal(got)
		}
	}
	before := w.run(t, "list", map[string]any{})
	w.run(t, "resize", map[string]any{"pane": "%0", "direction": "right", "cells": 3})
	if after := w.run(t, "list", map[string]any{}); after == before {
		t.Fatal("layout did not change")
	}
	const literal = "Enter ; 雪 $(echo x);"
	w.run(t, "send", map[string]any{"pane": "%2", "text": literal, "enter": true})
	start := time.Now()
	out := w.run(t, "capture", map[string]any{"pane": "%2", "wait_seconds": 1})
	if strings.Count(out, literal) != 2 || !strings.HasPrefix(out, "%2 running") || time.Since(start) < time.Second {
		t.Fatalf("expected tty echo and cat output after wait: %q", out)
	}
	if got := w.run(t, "capture", map[string]any{"pane": "%0"}); strings.Contains(got, literal) {
		t.Fatal(got)
	}
	w.run(t, "send", map[string]any{"pane": "%2", "text": "\U0001F469\u200d\U0001F4BB", "enter": true})
	w.run(t, "interrupt", map[string]any{"pane": "%2"})
	if got := w.run(t, "capture", map[string]any{"pane": "%2", "wait_seconds": 3}); strings.Contains(got, " running") {
		t.Fatalf("still running: %s", got)
	}
	w.run(t, "close", map[string]any{"target": "%2"})
	if got := w.run(t, "list", map[string]any{}); strings.Contains(got, "%2") || !strings.Contains(got, "%1") {
		t.Fatal(got)
	}
}

func TestTmuxIsolationAndValidation(t *testing.T) {
	a, b := newTmuxWorkspace(t), newTmuxWorkspace(t)
	for _, w := range []tmuxWorkspace{a, b} {
		if got := w.run(t, "new_session", map[string]any{"name": "same", "job": "demo"}); got != "$0 @0 %0" {
			t.Fatal(got)
		}
	}
	for _, tc := range []struct {
		op   string
		args map[string]any
	}{
		{"new_session", map[string]any{"name": "same", "job": "demo"}},
		{"new_session", map[string]any{"name": "bad:name", "job": "test"}},
		{"new_window", map[string]any{"session": "$0", "job": "release"}},
		{"split", map[string]any{"pane": "%0", "job": "test", "direction": "invalid"}},
		{"rerun", map[string]any{"pane": "%0"}},
		{"send", map[string]any{"pane": "%0", "text": "line\nbreak"}},
		{"send", map[string]any{"pane": "%0", "text": "hi", "enter": "false"}},
		{"close", map[string]any{"target": "same"}},
		{"close", map[string]any{"target": "%0; kill-server"}},
		{"rename", map[string]any{"target": "%0", "name": "other"}},
		{"resize", map[string]any{"pane": "%0", "direction": "up", "cells": 1.5}},
		{"list", map[string]any{"offset": -1}},
		{"capture", map[string]any{"pane": "%99"}},
		{"capture", map[string]any{"pane": "%0", "wait_seconds": 6}},
		{"capture", map[string]any{"pane": "%0", "lines": true}},
		{"capture", map[string]any{"pane": "%0", "socket": "other"}},
	} {
		resp := a.runner.Run(context.Background(), tools.Request{Tool: "tmux_" + tc.op, CallID: "invalid", Args: tc.args})
		if resp.OK || resp.Error == nil || resp.Error.Type != tools.ErrorTypeTool {
			t.Errorf("expected tool error for %+v: %+v %v", tc, resp, resp.Error)
		}
	}
	a.run(t, "close", map[string]any{"target": "$0"})
	if got := b.run(t, "list", map[string]any{}); !strings.Contains(got, "same/demo") {
		t.Fatalf("second workspace affected: %s", got)
	}
}

func TestTmuxNotifications(t *testing.T) {
	w := newTmuxWorkspace(t)
	for _, icon := range []string{"heaven.png", "mountain.png"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "scripts", icon))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.dir, "scripts", icon), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a desktop with no notification daemon. Record the arguments
	// and fail so we can also check that the pane's result survives.
	logPath := filepath.Join(w.dir, "notifications")
	script := "#!" + sh + `
test -s "$6" || exit 2
printf '%s|%s|%s|%s|%s|%s|%s|%s|%s\n' "$@" >> "$NOTIFICATION_LOG"
exit 1
`
	if err := os.WriteFile(filepath.Join(w.dir, "notify-send"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", w.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NOTIFICATION_LOG", logPath)
	t.Setenv("PANCAKES_TMUX_NOTIFY", "1")
	w.run(t, "new_session", map[string]any{"name": "jobs", "job": "test"})
	assertLog := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			got, err := os.ReadFile(logPath)
			if string(got) == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("notification log %q (%v), want %q", got, err, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	success := "-a|pancakes-harness|-u|normal|-i|" + w.dir + "/scripts/heaven.png|--|☰ [test passed] — exit 0|jobs · pane %0\n"
	assertLog(success)
	w.run(t, "rerun", map[string]any{"pane": "%0"})
	assertLog(success + success)
	w.run(t, "split", map[string]any{"pane": "%0", "job": "vet", "direction": "down"})
	out := w.run(t, "capture", map[string]any{"pane": "%1", "wait_seconds": 3})
	status, _, _ := strings.Cut(out, "\n")
	code, ok := strings.CutPrefix(status, "%1 exited=")
	if !ok || code == "0" || code == "" {
		t.Fatalf("unexpected failed job status: %q", out)
	}
	failure := "-a|pancakes-harness|-u|critical|-i|" + w.dir + "/scripts/mountain.png|--|☶ [vet failed] — exit " + code + "|jobs · pane %1\n"
	assertLog(success + success + failure)
	if got := w.run(t, "capture", map[string]any{"pane": "%0"}); !strings.Contains(got, "fixture ready") {
		t.Fatalf("missing output after notifier failure: %q", got)
	}
}

func TestTmuxJobInputScope(t *testing.T) {
	w := newTmuxWorkspace(t)
	w.run(t, "new_session", map[string]any{"name": "one", "job": "demo"})
	// Simulate an operator opening an unrelated interactive pane after attaching.
	if out, err := exec.Command("tmux", "-L", w.socket, "split-window", "-d", "-t", "%0", "cat", "-u").CombinedOutput(); err != nil {
		t.Fatalf("operator pane: %s %v", out, err)
	}
	checkBlocked := func(pane string) {
		t.Helper()
		resp := w.runner.Run(context.Background(), tools.Request{Tool: "tmux_send", CallID: "input",
			Args: map[string]any{"pane": pane, "text": "hello"}})
		if resp.OK || resp.Error == nil || resp.Error.Type != tools.ErrorTypeTool {
			t.Fatalf("expected input blocked on %s: %+v", pane, resp)
		}
	}
	checkBlocked("%1")
	if err := exec.Command("tmux", "-L", w.socket, "set-window-option", "-t", "@0", "synchronize-panes", "on").Run(); err != nil {
		t.Fatal(err)
	}
	checkBlocked("%0")
}

func TestTmuxListPages(t *testing.T) {
	w := newTmuxWorkspace(t)
	w.run(t, "new_session", map[string]any{"name": strings.Repeat("x", 32), "job": "vet"})
	for i := 1; i < 18; i++ {
		w.run(t, "new_window", map[string]any{"session": "$0", "job": "vet"})
	}
	first := w.run(t, "list", map[string]any{})
	rows, marker, found := strings.Cut(first, "\n[more panes; offset=")
	if !found {
		t.Fatalf("missing continuation: %s", first)
	}
	offset := len(strings.Split(rows, "\n"))
	if marker != fmt.Sprintf("%d]", offset) {
		t.Fatalf("unexpected continuation %s for %d rows", marker, offset)
	}
	second := w.run(t, "list", map[string]any{"offset": offset})
	all := strings.Split(rows+"\n"+second, "\n")
	if len(all) != 18 {
		t.Fatalf("got %d rows", len(all))
	}
	for i, row := range all {
		if !strings.HasPrefix(row, fmt.Sprintf("$0 @%d %%%d ", i, i)) {
			t.Fatalf("unexpected pane at offset %d: %s", i, row)
		}
	}
}

func TestTmuxRouterTurn(t *testing.T) {
	w := newTmuxWorkspace(t)
	if len(w.catalog.Tools) != 16 || !w.runner.HasTool("grep") || w.runner.HasTool("tmux:attach") {
		t.Fatalf("unexpected catalog: %+v", w.catalog.Tools)
	}
	for _, spec := range w.catalog.Tools {
		if strings.HasPrefix(spec.Name, "tmux_") && spec.ReadOnly != (spec.Name == "tmux_list" || spec.Name == "tmux_capture") {
			t.Fatalf("incorrect write policy: %+v", spec)
		}
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"tool\":\"tmux_new_session\",\"task\":\"start test in session one\",\"p\":0.95,\"margin\":0.8,\"return_summary\":true}"}}]}`)
	}))
	defer upstream.Close()
	replay := filepath.Join(w.dir, "caller.json")
	writeCall := func(body string) {
		t.Helper()
		if err := os.WriteFile(replay, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeCall(`{"function_calls":[{"name":"tmux_new_session","arguments":{"job":"test","name":"one"}}]}`)
	cfg := router.Config{Catalog: w.catalog, Planner: hermes.NewForTest(upstream.URL), ToolCaller: router.ReplayToolCaller{Path: replay}}
	ctx := context.Background()
	verdict := router.Verdict{Status: "selected", Pick: router.LaneRunTool, Probability: 1, Margin: 1}
	blocked, err := router.New(cfg).Bind(ctx, "start test in session one", "tmux_new_session", verdict, true)
	if err != nil || blocked.Action != router.ActionConfirm {
		t.Fatalf("write gate: %+v %v", blocked, err)
	}
	cfg.Policy.AllowWrite = true
	db := backend.NewMemoryBackend()
	s, err := runtime.StartSession(runtime.Config{SessionID: "tmux", Backend: db, ModelAdapter: model.MockAdapter{}, ToolRunner: w.runner, Router: router.New(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	started, err := s.HandleUserTurn(ctx, "main", "start test in session one")
	if err != nil || started.Answer != "$0 @0 %0" {
		t.Fatalf("start: %+v %v", started, err)
	}
	writeCall(`{"function_calls":[{"name":"tmux_capture","arguments":{"pane":"%0","wait_seconds":3,"lines":1}}]}`)
	read, err := s.HandleUserTurn(ctx, "main", "/tool tmux_capture last line of %0")
	if err != nil || strings.TrimRight(read.Answer, " ") != "%0 exited=0\nfixture ready" || read.PacketEnvelopeBytes != 0 {
		t.Fatalf("read: %+v %v", read, err)
	}
	events, err := db.ListEventsBySession(ctx, "tmux")
	if err != nil {
		t.Fatal(err)
	}
	var summaries []string
	for _, event := range events {
		if event.Kind == eventlog.KindToolResult {
			summaries = append(summaries, fmt.Sprint(event.Meta["summary"]))
		}
	}
	if len(summaries) != 2 || summaries[0] != started.Answer || summaries[1] != read.Answer {
		t.Fatalf("tool receipts: %q", summaries)
	}
}
