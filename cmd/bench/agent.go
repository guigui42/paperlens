package main

import (
	"fmt"
	"os"

	"github.com/guigui42/paperlens/internal/copilot"
	_ "github.com/guigui42/paperlens/internal/copilotbundle"
)

// newAgent builds the SDK v2 agent: one shared in-process runtime.
func newAgent(token, model, effort, root, label string) (benchAgent, error) {
	if label != "shared" {
		return nil, fmt.Errorf("unknown v2 variant %q", label)
	}
	return &copilot.Agent{Path: os.Getenv("COPILOT_CLI_PATH"), Token: token, Model: model, Effort: effort, Root: root}, nil
}
