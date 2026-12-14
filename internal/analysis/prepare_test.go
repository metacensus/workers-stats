package analysis

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	sandboxmocks "github.com/metacensus/library-agents/mocks/sandbox/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

var (
	charter = &mcv1.AnalysisGetRequest{TopicId: "topic:bcg", AnalysisId: "analysis:1"}
	sandbox = &sandboxv1.Handle{SandboxId: "sb-1", TaskQueue: "sandbox-sb-1"}
)

// prepared is what a run of prepare did, through its activities.
type prepared struct {
	put    map[string][]byte
	posted []*mcv1.AnalysisUpdateRequest
}

func TestPrepare(t *testing.T) {
	tests := []struct {
		name     string
		sandbox  mcv1.AnalysisSandbox_Kind
		spec     func(*mcv1.AnalysisSpec)
		rowsErr  error
		exit     int32
		wantPut  []string
		wantFail string
	}{
		{
			name:    "success - the plan, rows and checksums staged, and the plan run",
			sandbox: mcv1.AnalysisSandbox_StatsPython,
			wantPut: []string{PlanFile, RowsFile, ChecksumsFile},
		},
		{
			name:     "error - another sandbox's analysis posts Failed",
			sandbox:  mcv1.AnalysisSandbox_StatsR,
			wantFail: "AnalyzeTopicPython runs in stats-python, not StatsR",
		},
		{
			name:     "error - a plan reading another input posts Failed",
			sandbox:  mcv1.AnalysisSandbox_StatsPython,
			spec:     func(s *mcv1.AnalysisSpec) { s.Plan[0].Params[0].Value = "bcg.csv" },
			wantFail: "step s1 reads bcg.csv; the staged rows are rows.csv",
		},
		{
			name:     "error - rows the API does not serve post Failed",
			sandbox:  mcv1.AnalysisSandbox_StatsPython,
			rowsErr:  temporal.NewNonRetryableApplicationError("the API serves no route for a run's rows yet", "RowsUnserved", nil),
			wantFail: "the API serves no route for a run's rows yet",
		},
		{
			name:     "error - a plan the runner refuses posts Failed with its output",
			sandbox:  mcv1.AnalysisSandbox_StatsPython,
			exit:     1,
			wantPut:  []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail: "stats-run refused the plan:\nstats-run: no",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			got := &prepared{put: map[string][]byte{}}
			spec := fixtureSpec(t)
			if tt.spec != nil {
				tt.spec(spec)
			}
			rows := read(t, "inputs/bcg.csv")
			register(env, ReadAnalysisName, func(_ context.Context, in *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
				return &mcv1.Analysis{Id: in.GetAnalysisId(), TopicId: in.GetTopicId(), AnalysisSpecId: spec.GetId(), SpecRevision: spec.GetRevision(), Sandbox: tt.sandbox}, nil
			})
			register(env, ReadSpecName, func(_ context.Context, in *mcv1.AnalysisSpecGetRequest) (*mcv1.AnalysisSpec, error) {
				if in.GetRevision() != spec.GetRevision() {
					return nil, errors.New("read another revision")
				}
				return spec, nil
			})
			register(env, ReadRowsName, func(context.Context, *mcv1.AnalysisSpec) ([]byte, error) { return rows, tt.rowsErr })
			register(env, PostAnalysisName, func(_ context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
				got.posted = append(got.posted, in)
				return &mcv1.Analysis{}, nil
			})
			register(env, sandboxv1.PutFileActivityName, func(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
				got.put[in.GetPath()] = in.GetData()
				return &sandboxv1.PutFileResult{}, nil
			})
			commands := sandboxmocks.NewMockCommandsActivities(t)
			sandboxv1.RegisterCommandsActivities(env, commands)
			if tt.wantPut != nil {
				commands.EXPECT().Run(mock.Anything, mock.MatchedBy(func(in *sandboxv1.RunInput) bool { return in.GetArgs().GetCommand() == runPlan })).
					Return(&sandboxv1.RunResult{State: &execdv1.State{Status: execdv1.Status_STATUS_EXITED, Exit: tt.exit}, Output: "stats-run: no"}, nil).Once()
			}

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return prepare(ctx, charter, sandbox) })
			err := env.GetWorkflowError()

			require.ElementsMatch(t, tt.wantPut, keys(got.put))
			if tt.wantPut != nil {
				require.Equal(t, string(rows), string(got.put[RowsFile]))
				require.Equal(t, string(Checksums(map[string][]byte{PlanFile: got.put[PlanFile], RowsFile: rows})), string(got.put[ChecksumsFile]))
			}
			if tt.wantFail == "" {
				require.NoError(t, err)
				require.Empty(t, got.posted)
				return
			}
			var app *temporal.ApplicationError
			require.ErrorAs(t, err, &app)
			require.Equal(t, "AnalysisFailed", app.Type())
			require.Len(t, got.posted, 1)
			want := &mcv1.AnalysisUpdateRequest{TopicId: "topic:bcg", AnalysisId: "analysis:1", Status: mcv1.Analysis_Failed, Error: tt.wantFail}
			require.True(t, proto.Equal(want, got.posted[0]), "posted %v", got.posted[0])
		})
	}
}

func register(env *testsuite.TestWorkflowEnvironment, name string, fn any) {
	env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name})
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
