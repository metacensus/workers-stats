package analysis

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

func TestFailUnsealed(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantType string
		wantFail string
		wantLog  string
	}{
		{
			name:     "error - a lease denied as not sealed posts a fault",
			err:      temporal.NewNonRetryableApplicationError("sandbox lease denied: sandbox not sealed: tcp 1.1.1.1:443 got out (type: SandboxNotSealed, retryable: false)", "SandboxLeaseDenied", nil),
			wantType: "AnalysisFailed",
			wantFail: notTheSpec,
			wantLog:  "the stats sandbox is not sealed: tcp 1.1.1.1:443 got out",
		},
		{
			name:     "error - a lease denied for another reason fails as it was",
			err:      temporal.NewNonRetryableApplicationError("sandbox lease denied: seal probe did not run: ", "SandboxLeaseDenied", nil),
			wantType: "SandboxLeaseDenied",
		},
		{
			name:     "error - another error naming the seal fails as it was",
			err:      temporal.NewNonRetryableApplicationError("sandbox not sealed: tcp 1.1.1.1:443 got out", "SandboxNotSealed", nil),
			wantType: "SandboxNotSealed",
		},
		{
			name: "success - a run that ends well posts nothing",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logged bytes.Buffer
			suite := &testsuite.WorkflowTestSuite{}
			suite.SetLogger(log.NewStructuredLogger(slog.New(slog.NewJSONHandler(&logged, nil))))
			env := suite.NewTestWorkflowEnvironment()
			var posted []*mcv1.AnalysisUpdateRequest
			register(env, PostAnalysisName, func(_ context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
				posted = append(posted, in)
				return &mcv1.Analysis{}, nil
			})
			sealed{env}.RegisterWorkflowWithOptions(func(workflow.Context, converter.RawValue, *operantv1.Resume) error {
				return tt.err
			}, workflow.RegisterOptions{Name: AnalyzePythonName})
			payload, err := converter.GetDefaultDataConverter().ToPayload(charter)
			require.NoError(t, err)

			env.ExecuteWorkflow(AnalyzePythonName, converter.NewRawValue(payload), (*operantv1.Resume)(nil))
			err = env.GetWorkflowError()

			requireFault(t, logged.String(), tt.wantLog, "")
			if tt.wantType == "" {
				require.NoError(t, err)
				require.Empty(t, posted)
				return
			}
			var app *temporal.ApplicationError
			require.ErrorAs(t, err, &app)
			require.Equal(t, tt.wantType, app.Type())
			if tt.wantFail == "" {
				require.Empty(t, posted)
				return
			}
			require.Len(t, posted, 1)
			want := &mcv1.AnalysisUpdateRequest{TopicId: "topic:bcg", AnalysisId: "analysis:1", Status: mcv1.Analysis_Failed, Error: tt.wantFail}
			require.True(t, proto.Equal(want, posted[0]), "posted %v", posted[0])
		})
	}
}
