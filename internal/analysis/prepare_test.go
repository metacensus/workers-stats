package analysis

import (
	"cmp"
	"context"
	"errors"
	"strings"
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
		name       string
		other      bool // the analysis is of the other kind, and posts the analyzer's refusal
		spec       func(*mcv1.AnalysisSpec)
		noRevision bool   // the analysis names revision 0
		readBack   uint32 // the revision the spec reads back at, when not the spec's
		rowsErr    error
		exit       int32
		output     string
		wantPut    []string
		wantFail   string
	}{
		{
			name:    "success - the plan, rows and checksums staged, and the plan run",
			wantPut: []string{PlanFile, RowsFile, ChecksumsFile},
		},
		{
			name:  "error - another sandbox's analysis posts Failed",
			other: true,
		},
		{
			name:       "error - an analysis of revision 0 posts Failed",
			noRevision: true,
			wantFail:   "the analysis names no spec revision",
		},
		{
			name:     "error - a spec read back at another revision posts Failed",
			readBack: 3,
			wantFail: "read spec revision 3, not the analysis's 2",
		},
		{
			name:     "error - a plan reading another input posts Failed",
			spec:     func(s *mcv1.AnalysisSpec) { s.Plan[0].Params[0].Value = "bcg.csv" },
			wantFail: "step s1 reads bcg.csv; the staged rows are rows.csv",
		},
		{
			name:     "error - rows the run cannot use post Failed",
			rowsErr:  temporal.NewNonRetryableApplicationError("stats-run pools from counts; the selection sets none", "RowsNotCounts", nil),
			wantFail: "stats-run pools from counts; the selection sets none",
		},
		{
			name:     "error - a plan the runner refuses posts Failed with its output",
			exit:     1,
			wantPut:  []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail: "stats-run refused the plan:\nstats-run: no",
		},
		{
			name:     "error - a long refusal keeps its last 4 KiB",
			exit:     1,
			output:   strings.Repeat("x", 5000) + strings.Repeat("y", errorTail-1),
			wantPut:  []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail: "stats-run refused the plan:\n…x" + strings.Repeat("y", errorTail-1),
		},
	}
	analyzers := []struct {
		analyzer
		other   mcv1.AnalysisSandbox_Kind
		refusal string
	}{
		{analyzer{AnalyzePythonName, PythonSandbox, mcv1.AnalysisSandbox_StatsPython}, mcv1.AnalysisSandbox_StatsR, "AnalyzeTopicPython runs in stats-python, not StatsR"},
		{analyzer{AnalyzeRName, RSandbox, mcv1.AnalysisSandbox_StatsR}, mcv1.AnalysisSandbox_StatsPython, "AnalyzeTopicR runs in stats-r, not StatsPython"},
	}
	for _, a := range analyzers {
		for _, tt := range tests {
			t.Run(a.name+"/"+tt.name, func(t *testing.T) {
				kind, wantFail := a.kind, tt.wantFail
				if tt.other {
					kind, wantFail = a.other, a.refusal
				}
				env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
				got := &prepared{put: map[string][]byte{}}
				spec := fixtureSpec(t)
				if tt.spec != nil {
					tt.spec(spec)
				}
				rows := read(t, "inputs/bcg.csv")
				revision := spec.GetRevision()
				if tt.noRevision {
					revision = 0
				}
				output := cmp.Or(tt.output, "stats-run: no")
				register(env, ReadAnalysisName, func(_ context.Context, in *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
					return &mcv1.Analysis{Id: in.GetAnalysisId(), TopicId: in.GetTopicId(), AnalysisSpecId: spec.GetId(), SpecRevision: revision, Sandbox: kind}, nil
				})
				register(env, ReadSpecName, func(_ context.Context, in *mcv1.AnalysisSpecGetRequest) (*mcv1.AnalysisSpec, error) {
					if in.GetRevision() != spec.GetRevision() {
						return nil, errors.New("read another revision")
					}
					if tt.readBack != 0 {
						spec.Revision = tt.readBack
					}
					return spec, nil
				})
				register(env, ReadRowsName, func(_ context.Context, _ *mcv1.AnalysisSpec, analysisID string) ([]byte, error) {
					require.Equal(t, "analysis:1", analysisID)
					return rows, tt.rowsErr
				})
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
						Return(&sandboxv1.RunResult{State: &execdv1.State{Status: execdv1.Status_STATUS_EXITED, Exit: tt.exit}, Output: output}, nil).Once()
				}

				env.ExecuteWorkflow(func(ctx workflow.Context) error { return a.prepare(ctx, charter, sandbox) })
				err := env.GetWorkflowError()

				require.ElementsMatch(t, tt.wantPut, keys(got.put))
				if tt.wantPut != nil {
					require.Equal(t, string(rows), string(got.put[RowsFile]))
					require.Equal(t, string(Checksums(map[string][]byte{PlanFile: got.put[PlanFile], RowsFile: rows})), string(got.put[ChecksumsFile]))
				}
				if wantFail == "" {
					require.NoError(t, err)
					require.Empty(t, got.posted)
					return
				}
				var app *temporal.ApplicationError
				require.ErrorAs(t, err, &app)
				require.Equal(t, "AnalysisFailed", app.Type())
				require.Len(t, got.posted, 1)
				want := &mcv1.AnalysisUpdateRequest{TopicId: "topic:bcg", AnalysisId: "analysis:1", Status: mcv1.Analysis_Failed, Error: wantFail}
				require.True(t, proto.Equal(want, got.posted[0]), "posted %v", got.posted[0])
			})
		}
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
