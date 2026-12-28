package analysis

import (
	"os"
	"testing"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestListCalls(t *testing.T) {
	want, err := os.ReadFile("../../stats/fixtures/calls.json")
	require.NoError(t, err)
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(ListCalls, workflow.RegisterOptions{Name: ListCallsName})

	env.ExecuteWorkflow(ListCallsName)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var got []byte
	require.NoError(t, env.GetWorkflowResult(&got))
	require.Equal(t, want, got)
	// Strictly, as the contract's list: a field it does not define fails.
	require.NoError(t, protojson.Unmarshal(got, &mcv1.AnalysisCallList{}))
}
