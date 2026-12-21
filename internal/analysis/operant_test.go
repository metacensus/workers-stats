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

func TestAnalyzer_OneShot(t *testing.T) {
	tests := []struct {
		name string
		def  operant.Operant[*mcv1.AnalysisGetRequest, *mcv1.AnalysisUpdateRequest]
		want bool
	}{
		{name: "success - the Python Analyzer ends once its Analysis is final", def: Analyzer(AnalyzePythonName, PythonSandbox, mcv1.AnalysisSandbox_StatsPython), want: true},
		{name: "success - the R Analyzer ends once its Analysis is final", def: Analyzer(AnalyzeRName, RSandbox, mcv1.AnalysisSandbox_StatsR), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.def.OneShot)
		})
	}
}

func TestAnswerer_NotOneShot(t *testing.T) {
	require.False(t, Answerer(AnswerPythonName, PythonSandbox).OneShot, "the spec answerer sleeps and wakes")
}

func TestAfterOrFault_Quit(t *testing.T) {
	errPost := errors.New("post unavailable")
	tests := []struct {
		name    string
		postErr error
		refusal bool // the error is a non-retryable ApplicationError, which the library ignores on a quit
		failed  int
	}{
		{name: "success - a quit posts the Analysis Failed and ends with a refusal", refusal: true, failed: 1},
		{name: "error - a quit whose post fails ends with an error that is no refusal", postErr: errPost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			var posted []*mcv1.AnalysisUpdateRequest
			register(env, PostAnalysisName, func(_ context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
				posted = append(posted, in)
				return &mcv1.Analysis{}, tt.postErr
			})

			// A nil handle: a quit after lost relets holds none, and the quit path never reads it.
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return afterOrFault(ctx, charter, &operant.Result[*mcv1.AnalysisUpdateRequest]{Quit: "the question has no answer"}, nil)
			})
			err := env.GetWorkflowError()

			require.Error(t, err)
			var app *temporal.ApplicationError
			isRefusal := errors.As(err, &app) && app.NonRetryable()
			require.Equal(t, tt.refusal, isRefusal, "error %v", err)
			require.NotEmpty(t, posted)
			for _, p := range posted {
				require.Equal(t, mcv1.Analysis_Failed, p.GetStatus())
				require.Equal(t, notTheSpec, p.GetError())
				require.Equal(t, charter.GetAnalysisId(), p.GetAnalysisId())
			}
			if tt.failed > 0 {
				require.Len(t, posted, tt.failed)
			}
		})
	}
}
