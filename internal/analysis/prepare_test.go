package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	sandboxmocks "github.com/metacensus/library-agents/mocks/sandbox/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

var (
	charter = &mcv1.AnalysisGetRequest{TopicId: "topic:bcg", AnalysisId: "analysis:1"}
	sandbox = &sandboxv1.Handle{SandboxId: "sb-1", TaskQueue: "sandbox-sb-1"}
)

// prepared is what a run of prepare did, through its activities.
type prepared struct {
	staged map[string][]byte // what the sandbox holds, fetched or put
	posted []*mcv1.AnalysisUpdateRequest
}

// stagings are the two ways Prepare stages a file: through the store, and,
// replaying a run from before stageByURLChange, by a handle's Put.
var stagings = []struct {
	name  string
	byPut bool
}{{name: "by URL"}, {name: "by Put", byPut: true}}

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
		wantStaged []string
		wantFail   string
		wantLog    string // in the one line a fault logs; no line when unset
		hidden     string // not in the log
	}{
		{
			name:       "success - the plan, rows and checksums staged, and the plan run",
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
		},
		{
			name:  "error - another sandbox's analysis posts a fault",
			other: true,
		},
		{
			name:       "error - an analysis of revision 0 posts Failed",
			noRevision: true,
			wantFail:   notTheSpec,
			wantLog:    "the analysis names no spec revision",
		},
		{
			name:     "error - a spec read back at another revision posts Failed",
			readBack: 3,
			wantFail: notTheSpec,
			wantLog:  "read spec revision 3, not the analysis's 2",
		},
		{
			name:     "error - a plan reading another input posts Failed",
			spec:     func(s *mcv1.AnalysisSpec) { s.Plan[0].Params[0].Value = "bcg.csv" },
			wantFail: "step s1 of the plan reads bcg.csv, which is not the studies' rows. Ask the agent to fix it",
		},
		{
			name:     "error - a plan over the size an analysis holds posts Failed with what to change",
			spec:     func(s *mcv1.AnalysisSpec) { s.Plan[1].Why = strings.Repeat("x", handle.MaxFileBytes) },
			wantFail: "the plan is 1051368 bytes, over the 1048576 an analysis can hold. Ask the agent to fix it",
		},
		{
			name:     "error - rows the run cannot use post Failed with what to change",
			rowsErr:  notStudies("the spec names no study. Choose the studies to combine"),
			wantFail: "the spec names no study. Choose the studies to combine",
		},
		{
			name:     "error - rows read wrong post a fault",
			rowsErr:  misread("13 rows for 12 studies"),
			wantFail: notTheSpec,
			wantLog:  "13 rows for 12 studies",
		},
		{
			name:     "error - rows the API refuses post a fault",
			rowsErr:  temporal.NewNonRetryableApplicationError("403 not_admitted: no", "not_admitted", nil),
			wantFail: notTheSpec,
			wantLog:  "403 not_admitted: no",
		},
		{
			name:     "error - a message past what a member reads is cut",
			rowsErr:  notStudies("%s", strings.Repeat("é", postedMax)),
			wantFail: strings.Repeat("é", postedMax/2) + "…",
		},
		{
			name:       "error - a step the runner refuses posts Failed naming it",
			exit:       1,
			output:     "stats-run: step 's5': pooling needs at least 2 studies, got 1\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   "step s5 of the plan can't run: pooling needs at least 2 studies, got 1. Ask the agent to fix it",
		},
		{
			name:       "error - a step refused in one of its parameters is named",
			exit:       1,
			output:     "stats-run: step 's5'.params[0].name: want a non-empty string, got null\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   "step s5 of the plan can't run: params[0].name: want a non-empty string, got null. Ask the agent to fix it",
		},
		{
			name:       "error - a step whose key is refused is named by its place",
			exit:       1,
			output:     "stats-run: plan[2].step: 's1' repeats an earlier step's key\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   "step number 3 of the plan can't run: step: 's1' repeats an earlier step's key. Ask the agent to fix it",
		},
		{
			name:       "error - a long refusal is cut and still says what to do",
			exit:       1,
			output:     "stats-run: step 's5': " + strings.Repeat("x", 5000) + "\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   "step s5 of the plan can't run: " + strings.Repeat("x", reasonMax-len("step s5 of the plan can't run: ")) + "…. Ask the agent to fix it",
		},
		{
			name:       "error - a refusal of the staged rows posts a fault, and logs none of what it quotes",
			exit:       1,
			output:     "stats-run: input rows.csv line 3 column 'control_events': '7.5' is not a count\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   notTheSpec,
			wantLog:    "input rows.csv line 3 column '…': '…' is not a count",
			hidden:     "7.5",
		},
		{
			name:       "error - a refusal quoting two values logs the text between them",
			exit:       1,
			output:     "stats-run: input rows.csv: 'a' is not 'b' but 'c'\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   notTheSpec,
			wantLog:    "input rows.csv: '…' is not '…' but '…'",
			hidden:     "'b'",
		},
		{
			name:       "error - a refusal quoting values with escaped quotes logs none of them",
			exit:       1,
			output:     `stats-run: input rows.csv: 'it\'s' is not "say \"hi\"" but 'c'` + "\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   notTheSpec,
			wantLog:    "input rows.csv: '…' is not '…' but '…'",
			hidden:     "hi",
		},
		{
			name:       "error - a refusal quoting a value that ends in a backslash logs none of it, as Python writes it",
			exit:       1,
			output:     `stats-run: input rows.csv: 'C:\\' is not 'zed'` + "\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   notTheSpec,
			wantLog:    "input rows.csv: '…' is not '…'",
			hidden:     "C:",
		},
		{
			name:       "error - a refusal quoting a value that holds both quotes logs none of it, as Python and R write it",
			exit:       1,
			output:     `stats-run: input rows.csv: 'bob\'s "x"' is not 'zed'` + "\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   notTheSpec,
			wantLog:    "input rows.csv: '…' is not '…'",
			hidden:     "bob",
		},
		{
			name:       "error - a refusal with a quote it cannot close logs none of the line after it",
			exit:       1,
			output:     `stats-run: input rows.csv: 'C:\' is not zed` + "\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   notTheSpec,
			wantLog:    "input rows.csv: '…'",
			hidden:     "zed",
		},
		{
			name:       "error - a fault whose cut lands inside a quoted value logs none of it",
			exit:       137,
			output:     "stats-run: input rows.csv: '" + strings.Repeat("a", 2*errorTail) + "' is not 'zed'\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   notTheSpec,
			wantLog:    "input rows.csv: '…' is not '…'",
			hidden:     "aaaa",
		},
		{
			name:       "error - a runner that dies mid-step posts a fault with its exit",
			exit:       137,
			output:     "stats-run: step 's5': half a line\n" + footer,
			wantStaged: []string{PlanFile, RowsFile, ChecksumsFile},
			wantFail:   notTheSpec,
			wantLog:    "exit:137",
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
		for _, way := range stagings {
			for _, tt := range tests {
				t.Run(a.name+"/"+way.name+"/"+tt.name, func(t *testing.T) {
					kind, wantFail, wantLog := a.kind, tt.wantFail, tt.wantLog
					if tt.other {
						kind, wantFail, wantLog = a.other, notTheSpec, a.refusal
					}
					var logged bytes.Buffer
					suite := &testsuite.WorkflowTestSuite{}
					suite.SetLogger(log.NewStructuredLogger(slog.New(slog.NewJSONHandler(&logged, nil))))
					env := suite.NewTestWorkflowEnvironment()
					got := &prepared{staged: map[string][]byte{}}
					spec := fixtureSpec(t)
					if tt.spec != nil {
						tt.spec(spec)
					}
					rows := read(t, "inputs/bcg.csv")
					revision := spec.GetRevision()
					if tt.noRevision {
						revision = 0
					}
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
					if way.byPut {
						env.OnGetVersion(stageByURLChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
						register(env, ReadRowsName, func(_ context.Context, _ *mcv1.AnalysisSpec) ([]byte, error) {
							return rows, tt.rowsErr
						})
						register(env, sandboxv1.PutFileActivityName, func(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
							got.staged[in.GetPath()] = in.GetData()
							return &sandboxv1.PutFileResult{}, nil
						})
					} else {
						served := proto.Clone(spec).(*mcv1.AnalysisSpec)
						if tt.readBack != 0 {
							served.Revision = tt.readBack
						}
						store, _ := newStore(t)
						a := &Activities{API: specAPI(t, served, nil), Rows: rowsFunc(func() ([]Row, error) { return fixtureRows(t), tt.rowsErr }), Store: store}
						register(env, StageAnalysisName, a.StageAnalysis)
						sandboxv1.RegisterGrantsActivities(env, store.Grants)
						register(env, sandboxv1.FetchActivityName, func(ctx context.Context, in *sandboxv1.FetchInput) (*sandboxv1.FetchResult, error) {
							data, err := fetched(ctx, in)
							got.staged[strings.TrimPrefix(in.GetPath(), "/workspace/")] = data
							return &sandboxv1.FetchResult{Path: in.GetPath()}, err
						})
					}
					register(env, PostAnalysisName, func(_ context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
						got.posted = append(got.posted, in)
						return &mcv1.Analysis{}, nil
					})
					commands := sandboxmocks.NewMockCommandsActivities(t)
					sandboxv1.RegisterCommandsActivities(env, commands)
					if tt.wantStaged != nil {
						commands.EXPECT().Run(mock.Anything, mock.MatchedBy(func(in *sandboxv1.RunInput) bool { return in.GetArgs().GetCommand() == runPlan })).
							Return(&sandboxv1.RunResult{State: &execdv1.State{Status: execdv1.Status_STATUS_EXITED, Exit: tt.exit}, Output: tt.output}, nil).Once()
					}

					env.ExecuteWorkflow(func(ctx workflow.Context) error { return a.prepare(ctx, charter, sandbox) })
					err := env.GetWorkflowError()

					require.ElementsMatch(t, tt.wantStaged, keys(got.staged))
					if tt.wantStaged != nil {
						require.Equal(t, string(rows), string(got.staged[RowsFile]))
						require.Equal(t, string(Checksums(map[string][]byte{PlanFile: got.staged[PlanFile], RowsFile: rows})), string(got.staged[ChecksumsFile]))
					}
					requireFault(t, logged.String(), wantLog, tt.hidden)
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
}

// TestPrepare_SpecRefused holds a spec read the API refuses: through the
// store, StageAnalysis reads it, and Prepare posts the refusal as a fault; by
// Put, the workflow reads it, and the Operant ends without a post.
func TestPrepare_SpecRefused(t *testing.T) {
	refusal := "403 not_admitted: no"
	tests := []struct {
		name     string
		byPut    bool
		wantPost bool
	}{
		{name: "error - by URL, a refused spec read posts a fault", wantPost: true},
		{name: "error - by Put, a refused spec read ends the Operant without a post", byPut: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logged bytes.Buffer
			suite := &testsuite.WorkflowTestSuite{}
			suite.SetLogger(log.NewStructuredLogger(slog.New(slog.NewJSONHandler(&logged, nil))))
			env := suite.NewTestWorkflowEnvironment()
			spec := fixtureSpec(t)
			register(env, ReadAnalysisName, func(_ context.Context, in *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
				return &mcv1.Analysis{Id: in.GetAnalysisId(), TopicId: in.GetTopicId(), AnalysisSpecId: spec.GetId(), SpecRevision: spec.GetRevision(), Sandbox: mcv1.AnalysisSandbox_StatsPython}, nil
			})
			a := &Activities{API: specAPI(t, nil, nil)}
			if tt.byPut {
				env.OnGetVersion(stageByURLChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
				register(env, ReadSpecName, a.ReadSpec)
			} else {
				register(env, StageAnalysisName, a.StageAnalysis)
			}
			var posted []*mcv1.AnalysisUpdateRequest
			register(env, PostAnalysisName, func(_ context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
				posted = append(posted, in)
				return &mcv1.Analysis{}, nil
			})
			analyzer := analyzer{AnalyzePythonName, PythonSandbox, mcv1.AnalysisSandbox_StatsPython}

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return analyzer.prepare(ctx, charter, sandbox) })
			err := env.GetWorkflowError()

			var app *temporal.ApplicationError
			require.ErrorAs(t, err, &app)
			if !tt.wantPost {
				require.Equal(t, "not_admitted", app.Type())
				require.Empty(t, posted)
				requireFault(t, logged.String(), "", "")
				return
			}
			require.Equal(t, "AnalysisFailed", app.Type())
			want := &mcv1.AnalysisUpdateRequest{TopicId: "topic:bcg", AnalysisId: "analysis:1", Status: mcv1.Analysis_Failed, Error: notTheSpec}
			require.Len(t, posted, 1)
			require.True(t, proto.Equal(want, posted[0]), "posted %v", posted[0])
			requireFault(t, logged.String(), refusal, "")
		})
	}
}

// footer is the status line a sandbox ends a command's output with.
const footer = "[exited 1 after 400ms; cwd /workspace]"

// requireFault holds the log to one fault of analysis:1, whose detail names
// want and not hidden; to none when want is unset.
func requireFault(t *testing.T, logged, want, hidden string) {
	t.Helper()
	var details []string
	for line := range strings.Lines(logged) {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if detail, ok := entry["detail"].(string); ok {
			require.Equal(t, "analysis:1", entry["analysisId"])
			details = append(details, detail)
		}
	}
	if want == "" {
		require.Empty(t, details)
		return
	}
	require.Len(t, details, 1)
	require.Contains(t, details[0], want)
	if hidden != "" {
		require.NotContains(t, details[0], hidden)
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
