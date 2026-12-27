package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

// recorder is the default data converter, keeping each payload it makes:
// every input and result the workflow's history holds.
type recorder struct {
	converter.DataConverter
	mu       sync.Mutex
	payloads [][]byte
}

func (r *recorder) ToPayload(value any) (*commonpb.Payload, error) {
	p, err := r.DataConverter.ToPayload(value)
	r.keep(p)
	return p, err
}

func (r *recorder) ToPayloads(values ...any) (*commonpb.Payloads, error) {
	ps, err := r.DataConverter.ToPayloads(values...)
	r.keep(ps.GetPayloads()...)
	return ps, err
}

func (r *recorder) keep(ps ...*commonpb.Payload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range ps {
		r.payloads = append(r.payloads, p.GetData())
	}
}

// largest is the size of the largest payload.
func (r *recorder) largest() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	most := 0
	for _, p := range r.payloads {
		most = max(most, len(p))
	}
	return most
}

// holding is the payloads holding b.
func (r *recorder) holding(b []byte) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.payloads {
		if bytes.Contains(p, b) {
			n++
		}
	}
	return n
}

// TestAnalyzer_FilesOverAFile carries the fixture's studies and enough
// invented ones that the rows, and the fixture's values and enough invented
// ones that the results, are each over what a file Put or Get moves through
// Prepare and After, against a store: the Analysis posts Complete, with
// every value, and no payload of the workflow's holds a row or a value.
func TestAnalyzer_FilesOverAFile(t *testing.T) {
	spec := fixtureSpec(t)
	rows := fixtureRows(t)
	for i := range 40000 {
		r := Row{RowID: fmt.Sprintf("row-%05d", i), PaperID: fmt.Sprintf("paper-%05d", i), TreatmentEvents: 3, TreatmentTotal: 50, ControlEvents: 4, ControlTotal: 50}
		rows = append(rows, r)
		spec.Comparability.Studies = append(spec.Comparability.Studies, &mcv1.AnalysisComparability_Study{PaperId: r.PaperID, ExposedRowId: r.RowID, ComparatorRowId: r.RowID + "-c"})
	}
	csv, err := RowsCSV(rows)
	require.NoError(t, err)
	require.Greater(t, len(csv), handle.MaxFileBytes)
	results := fixtureResults(t)
	for i := range 40000 {
		results.Values = append(results.Values, Value{Ref: fmt.Sprintf("s1/estimate/paper-%05d", i), Value: fmt.Sprintf("0.%05d1", i)})
	}
	resultsJSON, err := json.MarshalIndent(results, "", "  ")
	require.NoError(t, err)
	require.Greater(t, len(resultsJSON), handle.MaxFileBytes)

	fake := &fakeAPI{t: t, spec: spec, results: map[string]*mcv1.Result{}}
	for _, r := range fixtureRows(t) {
		fake.add(r)
	}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
	client := &api.Client{BaseURL: server.URL, TokenFile: token, HTTP: server.Client()}

	suite := &testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	payloads := &recorder{DataConverter: converter.GetDefaultDataConverter()}
	env.SetDataConverter(payloads)
	store, _ := newStore(t)
	(&Activities{API: client, Rows: rowsFunc(func() ([]Row, error) { return rows, nil }), Store: store}).Register(env)
	sandboxv1.RegisterGrantsActivities(env, store.Grants)
	box := map[string][]byte{}
	register(env, sandboxv1.FetchActivityName, func(ctx context.Context, in *sandboxv1.FetchInput) (*sandboxv1.FetchResult, error) {
		data, err := fetched(ctx, in)
		box[in.GetPath()[len("/workspace/"):]] = data
		return &sandboxv1.FetchResult{Path: in.GetPath()}, err
	})
	register(env, sandboxv1.RunActivityName, func(_ context.Context, in *sandboxv1.RunInput) (*sandboxv1.RunResult, error) {
		if in.GetArgs().GetCommand() == runPlan {
			box[ResultsFile] = resultsJSON
			return &sandboxv1.RunResult{State: &execdv1.State{Status: execdv1.Status_STATUS_EXITED}}, nil
		}
		return sha256sum(box, in.GetArgs().GetCommand())
	})
	register(env, sandboxv1.DepositActivityName, func(ctx context.Context, in *sandboxv1.DepositInput) (*sandboxv1.DepositResult, error) {
		return deposited(ctx, in, box)
	})
	// A file moved by Put or Get rides in history.
	register(env, sandboxv1.PutFileActivityName, func(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
		return nil, temporal.NewNonRetryableApplicationError("put "+in.GetPath(), "Refused", nil)
	})
	register(env, sandboxv1.GetFileActivityName, func(_ context.Context, in *sandboxv1.GetFileInput) (*sandboxv1.GetFileResult, error) {
		return nil, temporal.NewNonRetryableApplicationError("get "+in.GetPath(), "Refused", nil)
	})
	env.SetStartTime(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		if err := (analyzer{AnalyzePythonName, PythonSandbox, mcv1.AnalysisSandbox_StatsPython}).prepare(ctx, charter, sandbox); err != nil {
			return err
		}
		return after(ctx, charter, &operant.Result[*mcv1.AnalysisUpdateRequest]{Output: findings()}, sandbox)
	})

	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, string(csv), string(box[RowsFile]))
	require.Len(t, fake.posted, 1)
	require.Equal(t, mcv1.Analysis_Complete, fake.posted[0].GetStatus())
	require.Equal(t, "sha256:"+digest(RowsFile, csv).Sha256, fake.posted[0].GetReceipt().GetManifest())
	require.Len(t, fake.posted[0].GetReceipt().GetValues(), len(results.Values))
	require.Zero(t, payloads.holding([]byte(`"row-39999"`)), "a payload holds the spec's studies")
	require.Less(t, payloads.largest(), 64<<10, "a payload holds a file")
	for _, value := range [][]byte{[]byte(results.Values[0].Value), []byte(`"0.399991"`), []byte(`"s1/estimate/paper-39999"`)} {
		require.Zero(t, payloads.holding(value), "a payload holds %q", value)
	}
	for _, line := range [][]byte{[]byte("row_id,paper_id,treatment_events"), []byte("row-00000,paper-00000,"), []byte("row-39999,paper-39999,"), []byte("bcg-01,aronson-1948,")} {
		require.Zero(t, payloads.holding(line), "a payload holds %q", line)
	}
}
