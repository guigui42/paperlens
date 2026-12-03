package main

import (
	"fmt"
	"os"

	"github.com/guigui42/paperlens/internal/copilot"
	_ "github.com/guigui42/paperlens/internal/copilotbundle"
)

// newAgent builds the SDK v2 agent: label "shared" is Option A (one in-process
// runtime), "spawned" is Option B (one runtime process per search).
func newAgent(token, model, effort, root, label string) (benchAgent, error) {
	a := &copilot.Agent{Path: os.Getenv("COPILOT_CLI_PATH"), Token: token, Model: model, Effort: effort, Root: root}
	switch label {
	case "shared":
	case "spawned":
		a.Spawned = true
	default:
		return nil, fmt.Errorf("unknown v2 variant %q", label)
	}
	return a, nil
}
