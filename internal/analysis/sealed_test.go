package analysis

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

func TestFailUnsealed(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantType string
		wantFail string
		wantLog  string
		// unversioned pins spendLimitChange at DefaultVersion.
		unversioned bool
		// unread wants spendLimitChange never read.
		unread bool
	}{
		{
			name: "error - a lease denied as not sealed posts a fault",
			err: temporal.NewNonRetryableApplicationError("sandbox lease denied: sandbox not sealed: tcp 1.1.1.1:443 got out (type: SandboxNotSealed, retryable: false)", operant.LeaseDeniedType, nil,
				operant.LeaseDenied{Cause: sandboxv1.DenyCause_DENY_CAUSE_NOT_SEALED}),
			wantType: "AnalysisFailed",
			wantFail: notTheSpec,
			wantLog:  "the stats sandbox is not sealed: tcp 1.1.1.1:443 got out",
		},
		{
			name: "error - a not-sealed denial worded otherwise posts the reason it carries",
			err: temporal.NewNonRetryableApplicationError("sandbox lease denied: egress open to 1.1.1.1 (type: SandboxNotSealed, retryable: false)", operant.LeaseDeniedType, nil,
				operant.LeaseDenied{Cause: sandboxv1.DenyCause_DENY_CAUSE_NOT_SEALED}),
			wantType: "AnalysisFailed",
			wantFail: notTheSpec,
			wantLog:  "the stats sandbox is not sealed: egress open to 1.1.1.1",
		},
		{
			name: "error - a not-sealed denial with neither prefix posts its whole message",
			err: temporal.NewNonRetryableApplicationError("egress open to 1.1.1.1", operant.LeaseDeniedType, nil,
				operant.LeaseDenied{Cause: sandboxv1.DenyCause_DENY_CAUSE_NOT_SEALED}),
			wantType: "AnalysisFailed",
			wantFail: notTheSpec,
			wantLog:  "the stats sandbox is not sealed: egress open to 1.1.1.1",
		},
		{
			name: "error - a lease denied for another cause fails as it was",
			err: temporal.NewNonRetryableApplicationError("sandbox lease denied: sandbox did not start", operant.LeaseDeniedType, nil,
				operant.LeaseDenied{Cause: sandboxv1.DenyCause_DENY_CAUSE_START_FAILED}),
			wantType: operant.LeaseDeniedType,
		},
		{
			name:     "error - a lease denied with no cause fails as it was",
			err:      temporal.NewNonRetryableApplicationError("sandbox lease denied: sandbox not sealed: tcp 1.1.1.1:443 got out", operant.LeaseDeniedType, nil),
			wantType: operant.LeaseDeniedType,
		},
		{
			name:     "error - another error naming the seal fails as it was",
			err:      temporal.NewNonRetryableApplicationError("sandbox not sealed: tcp 1.1.1.1:443 got out", "SandboxNotSealed", nil),
			wantType: "SandboxNotSealed",
		},
		{
			name:     "error - a run ended on a spent budget posts it Failed with the spent reason",
			err:      temporal.NewNonRetryableApplicationError("spend limit reached", "SpendLimit", nil),
			wantType: "AnalysisFailed",
			wantFail: spentWhy,
			wantLog:  "spend limit reached",
		},
		{
			name:        "error - a spent budget before spend-limit-fails ends the run as it was",
			err:         temporal.NewNonRetryableApplicationError("spend limit reached", "SpendLimit", nil),
			wantType:    "SpendLimit",
			unversioned: true,
		},
		{
			name:     "error - another error fails as it was without reading spend-limit-fails",
			err:      temporal.NewNonRetryableApplicationError("sandbox lease timed out", "SandboxLeaseTimeout", nil),
			wantType: "SandboxLeaseTimeout",
			unread:   true,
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
			sealed{env}.RegisterWorkflowWithOptions(func(workflow.Context, converter.RawValue, *operantv1.Resume, *operantv1.Origin) (*operantv1.Result, error) {
				return nil, tt.err
			}, workflow.RegisterOptions{Name: AnalyzePythonName})
			if tt.unversioned {
				env.OnGetVersion(spendLimitChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			read := 0
			if tt.unread {
				env.OnGetVersion(spendLimitChange, workflow.DefaultVersion, 1).Run(func(mock.Arguments) { read++ }).Return(workflow.Version(1))
			}
			payload, err := converter.GetDefaultDataConverter().ToPayload(charter)
			require.NoError(t, err)

			env.ExecuteWorkflow(AnalyzePythonName, converter.NewRawValue(payload), (*operantv1.Resume)(nil), (*operantv1.Origin)(nil))
			err = env.GetWorkflowError()

			requireFault(t, logged.String(), tt.wantLog, "")
			require.Zero(t, read, "spend-limit-fails read")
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
