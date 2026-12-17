package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"pancakes-harness/internal/router"
)

const taskPrefix = "cactus:"

var taskToolName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)

// Ask Task for its resolved list, including any namespaced includes. Only
// explicitly exported tasks have a schema and can become execution bindings.
func taskCatalog(path string) (router.Catalog, error) {
	info, err := os.Stat(path)
	if err != nil {
		return router.Catalog{}, err
	}
	if !info.Mode().IsRegular() {
		return router.Catalog{}, errors.New("router-taskfile requires a local file")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, "task", "--taskfile", path, "--list", "--json").Output()
	if err != nil {
		return router.Catalog{}, fmt.Errorf("list taskfile: %w", err)
	}
	return parseTaskCatalog(data)
}

func parseTaskCatalog(data []byte) (router.Catalog, error) {
	var list struct {
		Tasks []struct{ Name, Desc, Summary string }
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return router.Catalog{}, err
	}
	var catalog router.Catalog
	for _, task := range list.Tasks {
		name, exported := strings.CutPrefix(task.Name, taskPrefix)
		if !exported {
			continue
		}
		if !taskToolName.MatchString(name) || strings.TrimSpace(task.Desc) == "" {
			return router.Catalog{}, fmt.Errorf("invalid Cactus task name or description for %q", task.Name)
		}
		var spec router.ToolSpec
		if err := json.Unmarshal([]byte(task.Summary), &spec); err != nil {
			return router.Catalog{}, fmt.Errorf("parse %q summary: %w", task.Name, err)
		}
		var schema struct {
			Type       string
			Properties map[string]json.RawMessage
			Required   []string
		}
		if err := json.Unmarshal(spec.Parameters, &schema); err != nil || schema.Type != "object" {
			return router.Catalog{}, fmt.Errorf("%q requires an object parameter schema", task.Name)
		}
		for _, key := range schema.Required {
			if _, ok := schema.Properties[key]; !ok {
				return router.Catalog{}, fmt.Errorf("%q requires undefined property %q", task.Name, key)
			}
		}
		spec.Name, spec.Description = name, task.Desc
		catalog.Tools = append(catalog.Tools, spec)
	}
	if len(catalog.Tools) == 0 {
		return router.Catalog{}, errors.New("no cactus: tasks with descriptions in taskfile")
	}
	return catalog, catalog.Validate()
}
