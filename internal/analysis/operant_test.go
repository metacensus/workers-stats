package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"

	operant "github.com/metacensus/library-agents/lib/operant/v1"
)

func TestOperantRegisters(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	require.NotPanics(t, func() { operant.Register(env, Operant()) })
}
