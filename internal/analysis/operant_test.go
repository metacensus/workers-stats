package analysis

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

func TestOneShot(t *testing.T) {
	require.True(t, Analyzer(AnalyzePythonName, PythonSandbox, mcv1.AnalysisSandbox_StatsPython, Models{}).OneShot)
	require.True(t, Analyzer(AnalyzeRName, RSandbox, mcv1.AnalysisSandbox_StatsR, Models{}).OneShot)
	require.False(t, Answerer(AnswerPythonName, PythonSandbox, Models{}).OneShot, "the spec answerer sleeps and wakes")
}

func TestPrepareWarm(t *testing.T) {
	require.True(t, Answerer(AnswerPythonName, PythonSandbox, Models{}).PrepareWarm, "a warm wake restages the latest spec and messages")
	require.True(t, Answerer(AnswerRName, RSandbox, Models{}).PrepareWarm, "a warm wake restages the latest spec and messages")
	require.False(t, Analyzer(AnalyzePythonName, PythonSandbox, mcv1.AnalysisSandbox_StatsPython, Models{}).PrepareWarm, "a one-shot Operant never wakes")
}

func TestAfterOrFault_Quit(t *testing.T) {
	tests := []struct {
		name    string
		postErr error
		refusal bool // a non-retryable ApplicationError, which the library ignores on a quit
		posts   int  // 0 where the test env retries the post
	}{
		{name: "success - a quit posts the Analysis Failed and ends with a refusal", refusal: true, posts: 1},
		{name: "error - a post the API refuses ends with a refusal", postErr: temporal.NewNonRetryableApplicationError("409 finished: no", "finished", nil), refusal: true, posts: 1},
		{name: "error - a post that fails retryably fails the workflow", postErr: errors.New("post unavailable")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			var posted []*mcv1.AnalysisUpdateRequest
			register(env, PostAnalysisName, func(_ context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
				posted = append(posted, in)
				return &mcv1.Analysis{}, tt.postErr
			})

			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return afterOrFault(ctx, charter, &operant.Result[*mcv1.AnalysisUpdateRequest]{Quit: "the question has no answer"}, nil)
			})
			err := env.GetWorkflowError()

			require.Error(t, err)
			var app *temporal.ApplicationError
			require.Equal(t, tt.refusal, errors.As(err, &app) && app.NonRetryable(), "error %v", err)
			if tt.posts > 0 {
				require.Len(t, posted, tt.posts)
			} else {
				require.NotEmpty(t, posted)
			}
			for _, p := range posted {
				require.Equal(t, mcv1.Analysis_Failed, p.GetStatus())
				require.Equal(t, notTheSpec, p.GetError())
				require.Equal(t, charter.GetAnalysisId(), p.GetAnalysisId())
			}
		})
	}
}
