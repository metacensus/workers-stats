package runchat

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/metacensus/library-agents/lib/workers/config"
)

// recording registers each workflow and keeps its name.
type recording struct {
	worker.WorkflowRegistry
	names []string
}

func (r *recording) RegisterWorkflowWithOptions(w any, options workflow.RegisterOptions) {
	r.names = append(r.names, options.Name)
	r.WorkflowRegistry.RegisterWorkflowWithOptions(w, options)
}

// Register panics on a template mistake; the test fails on the panic.
func TestRegister(t *testing.T) {
	var s testsuite.WorkflowTestSuite
	w := &recording{WorkflowRegistry: s.NewTestWorkflowEnvironment()}

	Register(w, &config.Config{})

	require.ElementsMatch(t, []string{ConverseName, AnswerName}, w.names)
}
