package analysis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/workers-stats/internal/api"
)

func TestAfter(t *testing.T) {
	tests := []struct {
		name     string
		spec     func(*mcv1.AnalysisSpec)
		sandbox  func(files map[string][]byte)
		output   func(*mcv1.AnalysisUpdateRequest)
		before   bool // replays a run from before findingsOwnStepChange, its findings as then
		loose    bool // replays a run from before findingsNarrativeChange
		postErr  *api.Error
		posted   func(*mcv1.AnalysisUpdateRequest)
		feedback string // the refusal the agent reads
		ends     string // the error that ends the Operant
	}{
		{
			name: "success - the findings post Complete with the receipt, each study estimate by its arm rows",
			output: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[0].PooledEstimate.Rows[0].From = []*mcv1.AnalysisCell{{RowId: "bcg-01", Field: "guess"}}
			},
			posted: func(o *mcv1.AnalysisUpdateRequest) { postedByArms(o, "") },
		},
		{
			name:   "success - a replay from before the own-step check posts its findings as then",
			before: true,
			posted: func(o *mcv1.AnalysisUpdateRequest) {
				*o = *asBefore()
				postedByArms(o, "")
			},
		},
		{
			name:   "success - an estimate naming no study's row posts as the agent wrote it",
			output: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[0].PooledEstimate.Rows[0].RowId = "bcg-99" },
			posted: func(o *mcv1.AnalysisUpdateRequest) {
				postedByArms(o, "")
				o.Findings[0].PooledEstimate.Rows[0].RowId = "bcg-99"
				o.Findings[0].PooledEstimate.Rows[0].ExposedRowId, o.Findings[0].PooledEstimate.Rows[0].ComparatorRowId, o.Findings[0].PooledEstimate.Rows[0].From = "", "", nil
			},
		},
		{
			// Its results are the fixture's, which still hold the paper.
			name:   "success - an estimate naming a left-out study's row is not given its arm rows",
			spec:   exclude("aronson-1948"),
			posted: func(o *mcv1.AnalysisUpdateRequest) { postedByArms(o, "bcg-01") },
		},
		{
			name:     "error - rows rewritten in the sandbox are feedback",
			sandbox:  func(f map[string][]byte) { f[RowsFile] = []byte("row_id\n") },
			feedback: "inputs/rows.csv is not the file staged",
		},
		{
			name:     "error - a plan rewritten in the sandbox is feedback",
			sandbox:  func(f map[string][]byte) { f[PlanFile] = []byte("[]\n") },
			feedback: "plan.json is not the file staged",
		},
		{
			name:     "error - results that do not parse are feedback",
			sandbox:  func(f map[string][]byte) { f[ResultsFile] = []byte("{") },
			feedback: "out/results.json",
		},
		{
			name:     "error - findings Check refuses are feedback",
			output:   func(o *mcv1.AnalysisUpdateRequest) { o.Findings[0].PooledEstimate.Estimate = "0.49" },
			feedback: `"0.49" is not a value`,
		},
		{
			name:     "error - a narrative citing a pool step without its estimate is feedback",
			output:   func(o *mcv1.AnalysisUpdateRequest) { o.Findings[3].Narrative.Text += " At least {s3/ci95_lower}." },
			feedback: "the narrative cites step s3 but not its estimate",
		},
		{
			name:   "success - a replay from before the narrative check posts its narrative as then",
			output: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[3].Narrative.Text += " At least {s3/ci95_lower}." },
			loose:  true,
			posted: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[3].Narrative.Text += " At least {s3/ci95_lower}."
				postedByArms(o, "")
			},
		},
		{
			name:     "error - a post the API calls invalid is feedback",
			postErr:  &api.Error{Status: 400, Code: "analysis_invalid", Text: "a cell outside"},
			feedback: "400 analysis_invalid: a cell outside",
		},
		{
			name:     "error - a post with content the API refuses is feedback",
			postErr:  &api.Error{Status: 422, Code: "invalid_content", Text: "a cell outside the rows"},
			feedback: "422 invalid_content: a cell outside the rows",
		},
		{
			name:    "error - an analysis no longer running ends the Operant",
			postErr: &api.Error{Status: 409, Code: "finished", Text: "no"},
			ends:    "409 finished: no",
		},
	}
	// The ways After reads the results: deposited in the store, and,
	// replaying a run from before resultsByDepositChange, by a handle's Get,
	// of files staged by URL or by Put.
	ways := []struct {
		name         string
		byGet, byPut bool
	}{{name: "by Deposit"}, {name: "by Get", byGet: true}, {name: "by Put", byGet: true, byPut: true}}
	for _, way := range ways {
		for _, tt := range tests {
			if !way.byGet && (tt.before || tt.loose) {
				continue // a run that deposits its results is past both checks
			}
			t.Run(way.name+"/"+tt.name, func(t *testing.T) {
				env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
				now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
				env.SetStartTime(now)
				spec := fixtureSpec(t)
				if tt.spec != nil {
					tt.spec(spec)
				}
				plan, err := Plan(spec.GetPlan())
				require.NoError(t, err)
				// The rows of the studies the spec keeps, as the API answers them.
				var kept []Row
				for _, r := range fixtureRows(t) {
					if slices.ContainsFunc(remaining(spec), func(s *mcv1.AnalysisComparability_Study) bool { return s.GetExposedRowId() == r.RowID }) {
						kept = append(kept, r)
					}
				}
				rows, err := RowsCSV(kept)
				require.NoError(t, err)
				files := map[string][]byte{PlanFile: plan, RowsFile: rows, ResultsFile: read(t, "results.json")}
				if tt.sandbox != nil {
					tt.sandbox(files)
				}
				server := &postAPI{spec: spec, refusal: tt.postErr}
				register(env, ReadAnalysisName, func(_ context.Context, in *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
					return &mcv1.Analysis{Id: in.GetAnalysisId(), TopicId: in.GetTopicId(), AnalysisSpecId: spec.GetId(), SpecRevision: spec.GetRevision(), Sandbox: mcv1.AnalysisSandbox_StatsPython}, nil
				})
				register(env, ReadSpecName, func(context.Context, *mcv1.AnalysisSpecGetRequest) (*mcv1.AnalysisSpec, error) { return spec, nil })
				store, _ := newStore(t)
				served := &Activities{API: server.client(t), Rows: rowsFunc(func() ([]Row, error) { return kept, nil }), Store: store}
				if way.byPut {
					env.OnGetVersion(stageByURLChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
					register(env, ReadRowsName, func(_ context.Context, _ *mcv1.AnalysisSpec) ([]byte, error) {
						return rows, nil
					})
				} else {
					register(env, DigestAnalysisName, served.DigestAnalysis)
					register(env, ReadNamedSpecName, served.ReadNamedSpec)
					register(env, sandboxv1.RunActivityName, func(_ context.Context, in *sandboxv1.RunInput) (*sandboxv1.RunResult, error) {
						return sha256sum(files, in.GetArgs().GetCommand())
					})
				}
				if way.byGet {
					env.OnGetVersion(resultsByDepositChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
					register(env, PostAnalysisName, served.PostAnalysis)
					register(env, sandboxv1.GetFileActivityName, func(_ context.Context, in *sandboxv1.GetFileInput) (*sandboxv1.GetFileResult, error) {
						data, ok := files[in.GetPath()]
						if !ok {
							return nil, errors.New("no file " + in.GetPath())
						}
						return &sandboxv1.GetFileResult{Data: data}, nil
					})
				} else {
					sandboxv1.RegisterGrantsActivities(env, store.Grants)
					register(env, sandboxv1.DepositActivityName, func(ctx context.Context, in *sandboxv1.DepositInput) (*sandboxv1.DepositResult, error) {
						return deposited(ctx, in, files)
					})
					register(env, FinishAnalysisName, served.FinishAnalysis)
				}
				out := findings()
				if tt.before {
					out = asBefore()
					env.OnGetVersion(findingsOwnStepChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
				}
				if tt.loose {
					env.OnGetVersion(findingsNarrativeChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
				}
				if tt.output != nil {
					tt.output(out)
				}

				env.ExecuteWorkflow(func(ctx workflow.Context) error {
					return after(ctx, charter, &operant.Result[*mcv1.AnalysisUpdateRequest]{Output: out}, sandbox)
				})
				err = env.GetWorkflowError()

				var app *temporal.ApplicationError
				switch {
				case tt.feedback != "":
					require.ErrorAs(t, err, &app)
					require.True(t, app.NonRetryable())
					require.Contains(t, app.Message(), tt.feedback)
				case tt.ends != "":
					require.ErrorContains(t, err, tt.ends)
					require.False(t, errors.As(err, &app) && app.NonRetryable(), "an ending error is not feedback: %v", err)
				default:
					require.NoError(t, err)
					require.Len(t, server.posted, 1)
					want := findings()
					tt.posted(want)
					want.TopicId, want.AnalysisId, want.Status = "topic:bcg", "analysis:1", mcv1.Analysis_Complete
					want.Receipt = Receipt(digest(RowsFile, rows), fixtureResults(t), spec.GetRevision(), now)
					require.True(t, proto.Equal(want, server.posted[0]), "posted %v", server.posted[0])
				}
			})
		}
	}
}

// postAPI serves spec to GetAnalysisSpec, and keeps each UpdateAnalysis's
// post, or refuses it with refusal.
type postAPI struct {
	spec    *mcv1.AnalysisSpec
	refusal *api.Error
	posted  []*mcv1.AnalysisUpdateRequest
}

func (p *postAPI) client(t *testing.T) *api.Client {
	t.Helper()
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
	return &api.Client{BaseURL: server.URL, TokenFile: token, HTTP: server.Client()}
}

func (p *postAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for _, route := range routes.Routes {
		if _, ok := match(route, r); !ok {
			continue
		}
		var answer proto.Message
		switch route.RPC {
		case "GetAnalysisSpec":
			answer = p.spec
		case "UpdateAnalysis":
			if p.refusal != nil {
				refuse(w, p.refusal.Status, p.refusal.Code, p.refusal.Text)
				return
			}
			post := &mcv1.AnalysisUpdateRequest{}
			body, err := io.ReadAll(r.Body)
			if err == nil {
				err = protojson.Unmarshal(body, post)
			}
			if err != nil {
				refuse(w, http.StatusBadRequest, "unread", err.Error())
				return
			}
			p.posted = append(p.posted, post)
			answer = &mcv1.Analysis{}
		default:
			continue
		}
		body, _ := protojson.Marshal(answer) //nolint:errcheck // a record served whole always marshals.
		_, _ = w.Write(body)
		return
	}
	refuse(w, http.StatusNotFound, "not_found", r.Method+" "+r.URL.Path)
}

// sha256sum runs command, holdsStaged's, over files as the sandbox holds
// them: a line per file it holds, and an exit of 1 when one is gone.
func sha256sum(files map[string][]byte, command string) (*sandboxv1.RunResult, error) {
	paths, ok := strings.CutPrefix(command, "cd /workspace && sha256sum ")
	if !ok {
		return nil, errors.New("ran " + command)
	}
	var out strings.Builder
	state := &execdv1.State{Status: execdv1.Status_STATUS_EXITED}
	for _, path := range strings.Fields(paths) {
		data, ok := files[path]
		if !ok {
			fmt.Fprintf(&out, "sha256sum: %s: No such file or directory\n", path)
			state.Exit = 1
			continue
		}
		fmt.Fprintf(&out, "%s  %s\n", digest(path, data).Sha256, path)
	}
	return &sandboxv1.RunResult{State: state, Output: out.String() + footer}, nil
}

// postedByArms is the findings as After posts them: each study estimate
// under its arm rows, but for the one naming the left-out row, if any.
func postedByArms(o *mcv1.AnalysisUpdateRequest, leftOut string) {
	for _, f := range o.Findings {
		for _, e := range slices.Concat(f.GetPooledEstimate().GetRows(), f.GetNotPoolable().GetStudies()) {
			if e.RowId != leftOut {
				byArm(e, e.RowId)
			}
		}
	}
}

func byArm(e *mcv1.AnalysisStudyEstimate, row string) {
	e.RowId, e.ExposedRowId, e.ComparatorRowId = "", row, row+"-c"
	e.From = []*mcv1.AnalysisCell{
		{RowId: row, Field: "n_events"}, {RowId: row, Field: "n_total"},
		{RowId: row + "-c", Field: "n_events"}, {RowId: row + "-c", Field: "n_total"},
	}
}
