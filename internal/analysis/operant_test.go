package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"

	operant "github.com/metacensus/library-agents/lib/operant/v1"
)

// Register panics on a definition its workflow cannot run: a template
// naming a field the Analysis lacks among them.
func TestOperantRegisters(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	require.NotPanics(t, func() { operant.Register(env, Operant()) })
}
