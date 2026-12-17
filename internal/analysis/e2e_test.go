package analysis

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/workers-stats/internal/api"
)

// sandboxImageEnv names the built stats-python image the end-to-end test runs
// stats-run in; `make e2e` sets it.
const sandboxImageEnv = "E2E_SANDBOX_IMAGE"

// TestE2E carries the fixture's studies through prepare, a scripted finish,
// the Operant's gates and after, against a fake API and the built image: the
// Analysis posts Complete, and the API's checks of what it holds pass.
func TestE2E(t *testing.T) {
	image := os.Getenv(sandboxImageEnv)
	if image == "" {
		t.Skipf("%s names the built stats-python image", sandboxImageEnv)
	}

	t.Run("success - the fixture's findings post Complete, every reference and cell resolving", func(t *testing.T) {
		got := runE2E(t, image, findings())
		require.NoError(t, got.err)
		require.Len(t, got.posted, 1)
		post := got.posted[0]
		require.Equal(t, mcv1.Analysis_Complete, post.GetStatus())

		results := fixtureResults(t)
		receipt := post.GetReceipt()
		require.Equal(t, Receipt(read(t, "inputs/bcg.csv"), results, 2, time.Time{}).GetManifest(), receipt.GetManifest())
		require.Equal(t, results.Library, receipt.GetLibrary())
		values := map[string]string{}
		for _, v := range receipt.GetValues() {
			values[v.GetRef()] = v.GetValue()
		}
		require.Len(t, values, len(results.Values))
		for _, v := range results.Values {
			require.Equal(t, v.Value, values[v.Ref], v.Ref)
		}
		for _, ref := range refsOf(post) {
			require.Contains(t, values, ref)
		}
		require.Equal(t, string(read(t, "results.json")), string(got.results))
	})

	tests := []struct {
		name     string
		change   func(*mcv1.AnalysisUpdateRequest)
		feedback string
	}{
		{
			name: "error - a from cell the results do not hold is refused by the API as feedback",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				e := o.Findings[0].PooledEstimate.Rows[0]
				e.RowId, e.From = "bcg-99", []*mcv1.AnalysisCell{{RowId: "bcg-99", Field: "n_events"}}
			},
			feedback: "400 analysis_invalid: from cell bcg-99/n_events",
		},
		{
			name:     "error - a ref outside the results is feedback",
			change:   func(o *mcv1.AnalysisUpdateRequest) { o.Findings[1].Heterogeneity.PValue = "s5/nope" },
			feedback: `"s5/nope" is not a value`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := findings()
			tt.change(out)
			got := runE2E(t, image, out)
			var app *temporal.ApplicationError
			require.ErrorAs(t, got.err, &app)
			require.True(t, app.NonRetryable())
			require.Contains(t, app.Message(), tt.feedback)
			require.Empty(t, got.posted)
		})
	}
}

// ran is what a run of the Operant's hooks left: the posts the API accepted,
// results.json as the sandbox wrote it, and after's error.
type ran struct {
	posted  []*mcv1.AnalysisUpdateRequest
	results []byte
	err     error
}

func runE2E(t *testing.T, image string, out *mcv1.AnalysisUpdateRequest) *ran {
	t.Helper()
	spec := fixtureSpec(t)
	spec.Selection.RunId, spec.Selection.SchemaVersion = "run:1", "v1"
	fake := &fakeAPI{t: t, spec: spec, results: map[string]*mcv1.Result{}}
	for _, r := range fixtureRows(t) {
		fake.add(r)
	}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("e2e"), 0o600))
	client := &api.Client{BaseURL: server.URL, TokenFile: token, HTTP: server.Client()}

	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.SetStartTime(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	(&Activities{API: client, Rows: ResultRows{API: client}}).Register(env)
	box := &sandboxDir{t: t, image: image, dir: t.TempDir()}
	require.NoError(t, os.Chmod(box.dir, 0o777))
	register(env, sandboxv1.PutFileActivityName, box.put)
	register(env, sandboxv1.GetFileActivityName, box.get)
	register(env, sandboxv1.RunActivityName, box.run)

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		if err := prepare(ctx, charter, sandbox); err != nil {
			return err
		}
		for _, gate := range []string{rerunGate, rowsGate} {
			exit, err := handle.Run(ctx, sandbox, gate, time.Minute)
			if err != nil {
				return err
			}
			if exit.State.GetExit() != 0 {
				return errors.New("a gate failed:\n" + exit.Output)
			}
		}
		return after(ctx, charter, &operant.Result[*mcv1.AnalysisUpdateRequest]{Output: out}, sandbox)
	})
	results, _ := os.ReadFile(filepath.Join(box.dir, ResultsFile))
	return &ran{posted: fake.posted, results: results, err: env.GetWorkflowError()}
}

// fakeAPI serves the routes after needs from library-api's manifest, over
// records derived from the fixture's rows: the Analysis, its spec, and one
// Result per study paper holding the study's two arm rows. UpdateAnalysis
// answers 400 analysis_invalid when a reference or a from cell does not
// resolve.
type fakeAPI struct {
	t       *testing.T
	spec    *mcv1.AnalysisSpec
	results map[string]*mcv1.Result // by id
	posted  []*mcv1.AnalysisUpdateRequest
}

// add records row's two arms as one paper's Result at the selection's schema.
func (f *fakeAPI) add(r Row) {
	arm := func(key string, events, total uint64) *mcv1.ResultRow {
		cell := func(field string, n uint64) *mcv1.ResultCell {
			return &mcv1.ResultCell{Field: field, EvidenceKeys: []string{"e1"}, Values: []*mcv1.Value{{Kind: mcv1.Value_Number, Number: count(n)}}}
		}
		return &mcv1.ResultRow{Entity: "arm", Key: key, Cells: []*mcv1.ResultCell{cell("n_events", events), cell("n_total", total)}}
	}
	id := "result:" + r.PaperID
	f.results[id] = &mcv1.Result{
		Id: id, TopicId: f.spec.GetTopicId(), RunId: f.spec.GetSelection().GetRunId(), PaperId: r.PaperID,
		SchemaVersion: f.spec.GetSelection().GetSchemaVersion(),
		Rows:          []*mcv1.ResultRow{arm(r.RowID, r.TreatmentEvents, r.TreatmentTotal), arm(r.RowID+"-c", r.ControlEvents, r.ControlTotal)},
	}
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for _, route := range routes.Routes {
		params, ok := match(route, r)
		if !ok {
			continue
		}
		var answer proto.Message
		switch route.RPC {
		case "GetAnalysis":
			answer = f.analysis()
		case "GetAnalysisSpec":
			answer = f.spec
		case "ListResults":
			list := &mcv1.ResultList{}
			for _, res := range f.results {
				list.Items = append(list.Items, &mcv1.ResultSummary{Id: res.GetId(), PaperId: res.GetPaperId(), SchemaVersion: res.GetSchemaVersion(), Rows: uint32(len(res.GetRows()))})
			}
			answer = list
		case "GetResult":
			res, ok := f.results[params["resultId"]]
			if !ok {
				refuse(w, http.StatusNotFound, "not_found", "no result "+params["resultId"])
				return
			}
			answer = res
		case "UpdateAnalysis":
			body, err := io.ReadAll(r.Body)
			require.NoError(f.t, err)
			post := &mcv1.AnalysisUpdateRequest{}
			require.NoError(f.t, protojson.Unmarshal(body, post))
			if err := f.resolves(post); err != nil {
				refuse(w, http.StatusBadRequest, "analysis_invalid", err.Error())
				return
			}
			f.posted = append(f.posted, post)
			answer = f.analysis()
		default:
			continue
		}
		body, err := protojson.Marshal(answer)
		require.NoError(f.t, err)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
		return
	}
	refuse(w, http.StatusNotFound, "not_found", r.Method+" "+r.URL.Path)
}

func (f *fakeAPI) analysis() *mcv1.Analysis {
	return &mcv1.Analysis{
		Id: charter.GetAnalysisId(), TopicId: charter.GetTopicId(), AnalysisSpecId: f.spec.GetId(),
		SpecRevision: f.spec.GetRevision(), Sandbox: mcv1.AnalysisSandbox_StatsPython, Status: mcv1.Analysis_Running,
	}
}

// resolves answers the first finding reference the receipt does not hold, or
// from cell no result row holds.
func (f *fakeAPI) resolves(post *mcv1.AnalysisUpdateRequest) error {
	held := map[string]bool{}
	for _, v := range post.GetReceipt().GetValues() {
		held[v.GetRef()] = true
	}
	for _, ref := range refsOf(post) {
		if !held[ref] {
			return errors.New("ref " + ref + " is not in the receipt")
		}
	}
	cells := map[[2]string]bool{}
	for _, res := range f.results {
		for _, row := range res.GetRows() {
			for _, c := range row.GetCells() {
				cells[[2]string{row.GetKey(), c.GetField()}] = true
			}
		}
	}
	for _, finding := range post.GetFindings() {
		for _, e := range append(finding.GetPooledEstimate().GetRows(), finding.GetNotPoolable().GetStudies()...) {
			for _, c := range e.GetFrom() {
				if !cells[[2]string{c.GetRowId(), c.GetField()}] {
					return errors.New("from cell " + c.GetRowId() + "/" + c.GetField() + " is in no result")
				}
			}
		}
	}
	return nil
}

// refsOf is every result reference a post's findings carry.
func refsOf(post *mcv1.AnalysisUpdateRequest) []string {
	var refs []string
	add := func(rs ...string) {
		for _, r := range rs {
			if r != "" {
				refs = append(refs, r)
			}
		}
	}
	for _, f := range post.GetFindings() {
		p, h := f.GetPooledEstimate(), f.GetHeterogeneity()
		add(p.GetEstimate(), p.GetCi95Lower(), p.GetCi95Upper(), h.GetISquared(), h.GetTauSquared(), h.GetPValue())
		for _, e := range append(p.GetRows(), f.GetNotPoolable().GetStudies()...) {
			add(e.GetEstimate(), e.GetCi95Lower(), e.GetCi95Upper(), e.GetWeight())
		}
		for _, row := range f.GetTable().GetRows() {
			for i, c := range row.GetCells() {
				if f.GetTable().GetColumns()[i].GetRole() != mcv1.AnalysisTable_Column_Label {
					add(c.GetValue())
				}
			}
		}
		for _, m := range braces.FindAllStringSubmatch(f.GetNarrative().GetText(), -1) {
			add(m[1])
		}
	}
	return refs
}

// match reports whether r is route's request, with its path parameters.
func match(route routes.Route, r *http.Request) (map[string]string, bool) {
	if r.Method != route.Method {
		return nil, false
	}
	pattern := regexp.MustCompile("^" + regexp.QuoteMeta(route.Prefix) + regexp.MustCompile(`\\\{(\w+)\\\}`).ReplaceAllString(regexp.QuoteMeta(route.Path), "(?P<$1>[^/]+)") + "$")
	found := pattern.FindStringSubmatch(r.URL.EscapedPath())
	if found == nil {
		return nil, false
	}
	params := map[string]string{}
	for i, name := range pattern.SubexpNames() {
		if name != "" {
			v, err := url.PathUnescape(found[i])
			if err != nil {
				return nil, false
			}
			params[name] = v
		}
	}
	return params, true
}

func refuse(w http.ResponseWriter, status int, code, text string) {
	body, _ := protojson.Marshal(&mcv1.Failure{Code: code, Error: text})
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// sandboxDir is a sandbox's activities over a directory, which is its
// /workspace: each command runs in the image as the pod runs it, uid 65532 on
// a read-only root with no network, /tmp writable.
type sandboxDir struct {
	t     *testing.T
	image string
	dir   string
}

func (s *sandboxDir) put(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
	path := filepath.Join(s.dir, in.GetPath())
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	// The container's uid owns neither, so both are open to it.
	if err := os.Chmod(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	return &sandboxv1.PutFileResult{}, os.WriteFile(path, in.GetData(), 0o666)
}

func (s *sandboxDir) get(_ context.Context, in *sandboxv1.GetFileInput) (*sandboxv1.GetFileResult, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, in.GetPath()))
	return &sandboxv1.GetFileResult{Data: data}, err
}

// run answers a command's exit at once; none outlives its call. The umask
// leaves what it writes to the test's cleanup.
func (s *sandboxDir) run(ctx context.Context, in *sandboxv1.RunInput) (*sandboxv1.RunResult, error) {
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "none", "--read-only", "--tmpfs", "/tmp",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "-v", s.dir+":/workspace", "-w", "/workspace",
		"--entrypoint", "sh", s.image, "-c", "umask 000; "+in.GetArgs().GetCommand())
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
	case err != nil:
		return nil, err
	}
	state := &execdv1.State{Status: execdv1.Status_STATUS_EXITED}
	if exit != nil {
		state.Exit = int32(exit.ExitCode())
	}
	return &sandboxv1.RunResult{State: state, Output: strings.TrimSpace(string(output))}, nil
}
