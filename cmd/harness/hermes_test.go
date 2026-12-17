package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHermesLauncher(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	schema := write("tools.json", `[{"name":"host_name","read_only":true}]`)
	commands := write("commands.json", `{"host_name":{"path":"hostname-adapter","args":["--json"]}}`)
	args := []string{"-router-mode", "hermes", "-router-tools", schema, "-router-commands", commands, "-router-needle-engine", "needle3", "-router-needle-weights", "weights"}
	emptyEnv := func(string) string { return "" }
	cfg, _, err := parseConfig(append(args, "hostname"), strings.NewReader(""), emptyEnv)
	if err != nil || cfg.hermesPaid || cfg.modelTimeout != 90*time.Second {
		t.Fatalf("unexpected one-shot defaults: paid=%t timeout=%v err=%v", cfg.hermesPaid, cfg.modelTimeout, err)
	}
	r, err := buildRouter(cfg)
	if err != nil || !r.Planning() || r.Status().ToolCaller != "needle3" {
		t.Fatalf("router setup: %v", err)
	}
	runner, err := buildRunner(cfg, r)
	if err != nil || !runner.HasTool("host_name") {
		t.Fatalf("command setup: %v", err)
	}
	for _, bad := range []string{`{"unknown":{"path":"unknown"}}`, `{"host_name":{"path":" "}}`} {
		cfg.routerCommands = write("bad.json", bad)
		if _, err := buildRunner(cfg, r); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if _, err := buildRunner(cfg, nil); err == nil {
		t.Fatal("accepted command map without a router")
	}
	env := map[string]string{envRouterMode: "hermes", envHermesPaid: "true", envRouterCommands: commands}
	serve, err := parseServeConfig([]string{"-model-timeout", "15s"}, func(name string) string { return env[name] })
	if err != nil || !serve.launcher.hermesPaid || serve.launcher.modelTimeout != 15*time.Second || serve.launcher.routerCommands != commands {
		t.Fatalf("serve settings lost: %v", err)
	}
}
