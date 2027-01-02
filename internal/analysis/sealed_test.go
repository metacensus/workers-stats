package analysis

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/metacensus/library-agents/gen/agent/v1"
	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

func TestFailUnsealed(t *testing.T) {
	tests := []struct {
		name string
		err  error
		// readErr is what a ReadAnalysis the run makes fails with, ending the run.
		readErr error
		// modelErr is what a CallModel the run makes fails with, ending the run.
		modelErr error
		// cancelled cancels the run once the model has failed, before the run ends.
		cancelled    bool
		wantType     string
		wantFail     string
		wantLog      string
		wantCategory string
		// unversioned is the marker pinned at DefaultVersion.
		unversioned string
		// unread wants spendLimitChange and analyzerRefusedChange never read.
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
			unversioned: spendLimitChange,
		},
		{
			name:         "error - a run ended on a refusal posts it Failed with the refused reason",
			modelErr:     temporal.NewNonRetryableApplicationError("model refused: x", "Refusal", nil, agent.Refusal{Category: "cyber"}),
			wantType:     "AnalysisFailed",
			wantFail:     refusedWhy,
			wantLog:      "model refused: x",
			wantCategory: "cyber",
		},
		{
			name:        "error - a refusal before analyzer-refused-fails ends the run as it was",
			modelErr:    temporal.NewNonRetryableApplicationError("model refused: x", "Refusal", nil, agent.Refusal{Category: "cyber"}),
			wantType:    "Refusal",
			unversioned: analyzerRefusedChange,
		},
		{
			name:         "error - a refusal in a run cancelled before the post still posts it Failed",
			modelErr:     temporal.NewNonRetryableApplicationError("model refused: x", "Refusal", nil, agent.Refusal{Category: "cyber"}),
			cancelled:    true,
			wantType:     "AnalysisFailed",
			wantFail:     refusedWhy,
			wantLog:      "model refused: x",
			wantCategory: "cyber",
		},
		{
			name:     "error - a job the model config routes nowhere posts a fault",
			err:      temporal.NewNonRetryableApplicationError(`no route for job "analyze" in an allowed, served provider`, agent.NoRouteType, nil),
			wantType: "AnalysisFailed",
			wantFail: notTheSpec,
			wantLog:  `no model for job analyze: no route for job "analyze" in an allowed, served provider`,
			unread:   true,
		},
		{
			name:     "error - a run that finds no model config posts a fault",
			err:      temporal.NewNonRetryableApplicationError("the worker reads no model config", agent.NoModelConfigType, nil),
			wantType: "AnalysisFailed",
			wantFail: notTheSpec,
			wantLog:  "no model for job analyze: the worker reads no model config",
			unread:   true,
		},
		{
			name:     "error - a rejected route fails as it was without reading a marker",
			err:      temporal.NewNonRetryableApplicationError("model rejected the route", agent.RouteRejectedType, nil),
			wantType: agent.RouteRejectedType,
			unread:   true,
		},
		{
			name:     "error - an analysis already posted Failed is not posted again",
			err:      temporal.NewNonRetryableApplicationError(notTheSpec, "AnalysisFailed", nil),
			wantType: "AnalysisFailed",
			unread:   true,
		},
		{
			name:     "error - a Prepare read out of retries fails as it was without reading a marker",
			readErr:  temporal.NewApplicationError("hq unavailable", "Unavailable"),
			wantType: "Unavailable",
			unread:   true,
		},
		{
			name:     "error - another error fails as it was without reading a marker",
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
			if tt.readErr != nil {
				register(env, ReadAnalysisName, func(context.Context, *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
					return nil, tt.readErr
				})
			}
			if tt.modelErr != nil {
				register(env, agentv1.CallModelActivityName, func(context.Context, *agentv1.CallModelInput) (*agentv1.CallModelOutput, error) {
					return nil, tt.modelErr
				})
			}
			if tt.cancelled {
				env.RegisterDelayedCallback(env.CancelWorkflow, time.Minute)
			}
			sealed{env}.RegisterWorkflowWithOptions(func(ctx workflow.Context, _ converter.RawValue, _ *operantv1.Resume, _ *operantv1.Origin) (*operantv1.Result, error) {
				ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
				switch {
				case tt.readErr != nil:
					return nil, workflow.ExecuteActivity(ctx, ReadAnalysisName, charter).Get(ctx, nil)
				case tt.modelErr != nil:
					err := workflow.ExecuteActivity(ctx, agentv1.CallModelActivityName, &agentv1.CallModelInput{}).Get(ctx, nil)
					if tt.cancelled {
						// The run holds until the cancellation lands, then ends on the model's error.
						if slept := workflow.Sleep(ctx, time.Hour); !temporal.IsCanceledError(slept) {
							return nil, slept
						}
					}
					return nil, err
				}
				return nil, tt.err
			}, workflow.RegisterOptions{Name: AnalyzePythonName})
			if tt.unversioned != "" {
				env.OnGetVersion(tt.unversioned, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			read := 0
			if tt.unread {
				for _, marker := range []string{spendLimitChange, analyzerRefusedChange} {
					env.OnGetVersion(marker, workflow.DefaultVersion, 1).Run(func(mock.Arguments) { read++ }).Return(workflow.Version(1))
				}
			}
			payload, err := converter.GetDefaultDataConverter().ToPayload(charter)
			require.NoError(t, err)

			env.ExecuteWorkflow(AnalyzePythonName, converter.NewRawValue(payload), (*operantv1.Resume)(nil), (*operantv1.Origin)(nil))
			err = env.GetWorkflowError()

			requireFault(t, logged.String(), tt.wantLog, "")
			require.Zero(t, read, "a marker read")
			if tt.wantCategory != "" {
				require.Contains(t, logged.String(), `"refusalCategory":"`+tt.wantCategory+`"`)
			}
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
