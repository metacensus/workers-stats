package analysis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/grant"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

// bucket stands in for an S3-compatible store: it holds what a presigned
// PUT writes, by path, and serves it to a presigned GET; a request without
// a signature is refused.
type bucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	// expired is the GETs still to refuse, as a store refuses a URL past its
	// expiry.
	expired int
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("X-Amz-Signature") == "" {
		http.Error(w, "unsigned", http.StatusForbidden)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.Method == http.MethodGet && b.expired > 0 {
		b.expired--
		http.Error(w, "request has expired", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		b.objects[r.URL.Path] = data
	case http.MethodGet:
		data, ok := b.objects[r.URL.Path]
		if !ok {
			http.Error(w, "no such key", http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	default:
		http.Error(w, r.Method, http.StatusMethodNotAllowed)
	}
}

// object is what the bucket holds at key.
func (b *bucket) object(key string) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.objects["/data/"+key]
}

// newStore is a Store over a bucket served for the test, its Grants
// presigning with an invented credential.
func newStore(t *testing.T) (*Store, *bucket) {
	t.Helper()
	b := &bucket{objects: map[string][]byte{}}
	server := httptest.NewServer(b)
	t.Cleanup(server.Close)
	creds := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "test"}, nil
	})
	return &Store{Grants: &grant.S3{Bucket: server.URL + "/data", Region: "us-east-1", Credentials: creds}}, b
}

// fetched is the object a FetchInput's URL names, held to its size and
// sha256 as Fetch holds it.
func fetched(ctx context.Context, in *sandboxv1.FetchInput) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.GetUrl(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: %s", in.GetPath(), resp.Status)
	}
	sum := sha256.Sum256(data)
	if uint64(len(data)) != in.GetSize() || hex.EncodeToString(sum[:]) != in.GetSha256() {
		return nil, fmt.Errorf("fetch %s: not the object staged", in.GetPath())
	}
	return data, nil
}

// deposited is what the sandbox's Deposit answers of files' file at in's
// path, once a PUT to in's URL writes it.
func deposited(ctx context.Context, in *sandboxv1.DepositInput, files map[string][]byte) (*sandboxv1.DepositResult, error) {
	data, ok := files[strings.TrimPrefix(in.GetPath(), "/workspace/")]
	if !ok {
		return nil, errors.New("no file " + in.GetPath())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, in.GetUrl(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("deposit %s: %s", in.GetPath(), resp.Status)
	}
	f := digest(in.GetPath(), data)
	return &sandboxv1.DepositResult{Key: in.GetKey(), Sha256: f.Sha256, Size: f.Size}, nil
}

// specAPI serves spec to GetAnalysisSpec and list to
// ListAnalysisChatMessages; with no spec, it refuses every read.
func specAPI(t *testing.T, spec *mcv1.AnalysisSpec, list *mcv1.AnalysisChatMessageList) *api.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if spec == nil {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error": "no", "code": "not_admitted"}`))
			return
		}
		var answer proto.Message = spec
		if strings.Contains(r.URL.Path, "message") {
			answer = list
		}
		body, err := protojson.Marshal(answer)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
	return &api.Client{BaseURL: server.URL, TokenFile: token, HTTP: server.Client()}
}

func TestActivities_StageAnalysis(t *testing.T) {
	tests := []struct {
		name  string
		spec  func(*mcv1.AnalysisSpec) // as the API serves it
		rows  func([]Row) ([]Row, error)
		error string
		typed string // the refusal's type
	}{
		{
			name:  "error - a spec read back at another revision, and nothing staged",
			spec:  func(s *mcv1.AnalysisSpec) { s.Revision = 3 },
			error: "read spec revision 3, not the analysis's 2",
			typed: "SpecMisread",
		},
		{
			name:  "error - a plan reading another input, saying what to change",
			spec:  func(s *mcv1.AnalysisSpec) { s.Plan[0].Params[0].Value = "bcg.csv" },
			error: "step s1 of the plan reads bcg.csv, which is not the studies' rows. Ask the agent to fix it",
			typed: "PlanRefused",
		},
		{name: "success - the plan, rows and checksums staged under the run's key", rows: func(r []Row) ([]Row, error) { return r, nil }},
		{name: "error - rows ReadRows refuses, and nothing staged", rows: func(r []Row) ([]Row, error) { return r[1:], nil }, error: "12 rows for 13 studies", typed: "RowsMisread"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, b := newStore(t)
			spec := fixtureSpec(t)
			served := proto.Clone(spec).(*mcv1.AnalysisSpec)
			if tt.spec != nil {
				tt.spec(served)
			}
			rows := func() ([]Row, error) { return nil, errors.New("read") }
			if tt.rows != nil {
				rows = func() ([]Row, error) { return tt.rows(fixtureRows(t)) }
			}
			a := &Activities{API: specAPI(t, served, nil), Rows: rowsFunc(rows), Store: store}
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			env.RegisterActivity(a.StageAnalysis)

			value, err := env.ExecuteActivity(a.StageAnalysis, &mcv1.AnalysisSpecGetRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetId(), Revision: spec.GetRevision()})

			if tt.error != "" {
				var app *temporal.ApplicationError
				require.ErrorAs(t, err, &app)
				require.True(t, app.NonRetryable())
				require.Equal(t, tt.typed, app.Type())
				require.Equal(t, tt.error, app.Message())
				require.Empty(t, b.objects)
				return
			}
			require.NoError(t, err)
			var got []Staged
			require.NoError(t, value.Get(&got))
			plan, err := Plan(spec.GetPlan())
			require.NoError(t, err)
			files := map[string][]byte{PlanFile: plan, RowsFile: read(t, "inputs/bcg.csv")}
			files[ChecksumsFile] = Checksums(files)
			require.Len(t, got, 3)
			for i, path := range []string{PlanFile, RowsFile, ChecksumsFile} {
				want := digest(path, files[path])
				// The run's id, and the activity's.
				want.Key = "stats/default-test-run-id/0/" + path
				require.Equal(t, want, got[i])
				require.Equal(t, string(files[path]), string(b.object(got[i].Key)))
			}
		})
	}
}

func TestActivities_DigestAnalysis(t *testing.T) {
	tests := []struct {
		name  string
		spec  func(*mcv1.AnalysisSpec) // as the API serves it
		error string
		typed string // the refusal's type
	}{
		{
			name:  "error - a spec read back at another revision",
			spec:  func(s *mcv1.AnalysisSpec) { s.Revision = 3 },
			error: "read spec revision 3, not the analysis's 2",
			typed: "SpecMisread",
		},
		{
			name:  "error - a plan reading another input, saying what to change",
			spec:  func(s *mcv1.AnalysisSpec) { s.Plan[0].Params[0].Value = "bcg.csv" },
			error: "step s1 of the plan reads bcg.csv, which is not the studies' rows. Ask the agent to fix it",
			typed: "PlanRefused",
		},
		{name: "success - the plan and rows, and nothing staged"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, b := newStore(t)
			spec := fixtureSpec(t)
			served := proto.Clone(spec).(*mcv1.AnalysisSpec)
			if tt.spec != nil {
				tt.spec(served)
			}
			a := &Activities{API: specAPI(t, served, nil), Rows: rowsFunc(func() ([]Row, error) { return fixtureRows(t), nil }), Store: store}
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			env.RegisterActivity(a.DigestAnalysis)

			value, err := env.ExecuteActivity(a.DigestAnalysis, &mcv1.AnalysisSpecGetRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetId(), Revision: spec.GetRevision()})

			require.Empty(t, b.objects)
			if tt.error != "" {
				var app *temporal.ApplicationError
				require.ErrorAs(t, err, &app)
				require.True(t, app.NonRetryable())
				require.Equal(t, tt.typed, app.Type())
				require.Equal(t, tt.error, app.Message())
				return
			}
			require.NoError(t, err)
			var got Digests
			require.NoError(t, value.Get(&got))
			plan, err := Plan(spec.GetPlan())
			require.NoError(t, err)
			require.Equal(t, Digests{Plan: digest(PlanFile, plan), Rows: digest(RowsFile, read(t, "inputs/bcg.csv"))}, got)
		})
	}
}

func TestActivities_ReadNamedSpec(t *testing.T) {
	spec := fixtureSpec(t)
	exclude("comstock-1976")(spec)
	a := &Activities{API: specAPI(t, spec, nil)}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(a.ReadNamedSpec)
	// bcg-01 is aronson-1948's exposed arm, and bcg-13 comstock-1976's, which the spec leaves out.
	value, err := env.ExecuteActivity(a.ReadNamedSpec, &mcv1.AnalysisSpecGetRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetId(), Revision: spec.GetRevision()}, []string{"bcg-01", "bcg-13", "bcg-99"})

	require.NoError(t, err)
	got := &mcv1.AnalysisSpec{}
	require.NoError(t, value.Get(&got))
	want := proto.Clone(spec).(*mcv1.AnalysisSpec)
	want.Comparability = &mcv1.AnalysisComparability{Studies: spec.GetComparability().GetStudies()[:1]}
	require.True(t, proto.Equal(want, got), "read %v", got)
}

func TestActivities_StageAnswer(t *testing.T) {
	store, b := newStore(t)
	spec := &mcv1.AnalysisSpec{Id: "analysisspec:bcg", Revision: 4}
	list := &mcv1.AnalysisChatMessageList{Items: []*mcv1.AnalysisChatMessage{{Seq: 1, Text: "why RR?"}}}
	a := &Activities{API: specAPI(t, spec, list), Store: store}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(a.StageAnswer)

	value, err := env.ExecuteActivity(a.StageAnswer, conversation)

	require.NoError(t, err)
	var got []Staged
	require.NoError(t, value.Get(&got))
	specData, err := Pretty(spec)
	require.NoError(t, err)
	transcript, err := Pretty(list)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, string(specData), string(b.object(got[0].Key)))
	require.Equal(t, string(transcript), string(b.object(got[1].Key)))
	require.Equal(t, []string{SpecFile, MessagesFile}, []string{got[0].Path, got[1].Path})
}

func TestStore_Stage(t *testing.T) {
	tests := []struct {
		name   string
		serve  http.HandlerFunc // the store; the bucket when nil
		closed bool             // the store is a server already closed
		error  string
	}{
		{name: "success - each file written, and read back by a read URL"},
		{
			name:   "error - a store not reached, naming the key and not the URL",
			closed: true,
			error:  "write stats/default-test-run-id/0/b/c.txt: Put: ",
		},
		{
			name:  "error - a write the store refuses, naming its key and not its URL",
			serve: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "denied", http.StatusForbidden) },
			error: "the store answered 403 Forbidden",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, b := newStore(t)
			if tt.serve != nil || tt.closed {
				server := httptest.NewServer(tt.serve)
				t.Cleanup(server.Close)
				store.Grants.Bucket = server.URL + "/data"
				if tt.closed {
					server.Close()
				}
			}
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			stage := func(ctx context.Context) ([]Staged, error) {
				return store.stage(ctx, map[string][]byte{"a.txt": []byte("a"), "b/c.txt": []byte("bc")}, "b/c.txt", "a.txt")
			}
			env.RegisterActivity(stage)

			value, err := env.ExecuteActivity(stage)

			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
				require.NotContains(t, err.Error(), "X-Amz")
				return
			}
			require.NoError(t, err)
			var got []Staged
			require.NoError(t, value.Get(&got))
			require.Equal(t, []string{"b/c.txt", "a.txt"}, []string{got[0].Path, got[1].Path})
			for _, f := range got {
				g, err := store.Grants.Grant(context.Background(), &sandboxv1.GrantInput{Key: f.Key, Access: sandboxv1.GrantAccess_GRANT_ACCESS_READ})
				require.NoError(t, err)
				data, err := fetched(context.Background(), &sandboxv1.FetchInput{Url: g.GetUrl(), Path: f.Path, Sha256: f.Sha256, Size: f.Size})
				require.NoError(t, err)
				require.Equal(t, data, b.object(f.Key))
			}
		})
	}
}

func TestStore_Get(t *testing.T) {
	results := digest(ResultsFile, []byte(`{"values": []}`))
	results.Key = "stats/run-1/" + ResultsFile
	tests := []struct {
		name   string
		object []byte           // what the bucket holds at the key
		serve  http.HandlerFunc // the store; the bucket when nil
		error  string
	}{
		{name: "success - the object deposited", object: []byte(`{"values": []}`)},
		{name: "error - an object of another sha256", object: []byte(`{"values": {}}`), error: "read " + results.Key + ": not the object deposited"},
		{name: "error - an object longer than the one deposited", object: []byte(`{"values": []} `), error: "not the object deposited"},
		{
			name:  "error - a read the store refuses, naming its key and not its URL",
			serve: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "denied", http.StatusForbidden) },
			error: "read " + results.Key + ": the store answered 403 Forbidden",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, b := newStore(t)
			b.objects["/data/"+results.Key] = tt.object
			if tt.serve != nil {
				server := httptest.NewServer(tt.serve)
				t.Cleanup(server.Close)
				store.Grants.Bucket = server.URL + "/data"
			}

			got, err := store.get(t.Context(), results)

			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
				require.NotContains(t, err.Error(), "X-Amz")
				return
			}
			require.NoError(t, err)
			require.Equal(t, string(tt.object), string(got))
		})
	}
}

func TestHoldsStaged(t *testing.T) {
	plan, rows := digest(PlanFile, []byte("[]\n")), digest(RowsFile, []byte("row_id\n"))
	sums := plan.Sha256 + "  " + PlanFile + "\n" + rows.Sha256 + "  " + RowsFile + "\n"
	tests := []struct {
		name     string
		state    *execdv1.State
		output   string
		before   bool // replaying a run from before sandboxFaultChange
		feedback string
		ends     string
	}{
		{name: "success - each file its sum", state: &execdv1.State{Status: execdv1.Status_STATUS_EXITED}, output: sums},
		{
			name:     "error - a file that differs is feedback",
			state:    &execdv1.State{Status: execdv1.Status_STATUS_EXITED},
			output:   plan.Sha256 + "  " + PlanFile + "\n" + plan.Sha256 + "  " + RowsFile + "\n",
			feedback: RowsFile + " is not the file staged",
		},
		{
			name:     "error - a file sha256sum cannot read is feedback",
			state:    &execdv1.State{Status: execdv1.Status_STATUS_EXITED, Exit: 1},
			output:   plan.Sha256 + "  " + PlanFile + "\nsha256sum: " + RowsFile + ": No such file or directory\n",
			feedback: RowsFile + " is not the file staged",
		},
		{
			name:  "error - a sha256sum killed before a sum ends the Operant",
			state: &execdv1.State{Status: execdv1.Status_STATUS_SIGNALED},
			ends:  "without a sum of " + PlanFile,
		},
		{
			name:  "error - a sha256sum that exits 0 and prints nothing ends the Operant",
			state: &execdv1.State{Status: execdv1.Status_STATUS_EXITED},
			ends:  "without a sum of " + PlanFile,
		},
		{
			name:     "error - before the change, a sha256sum killed is feedback",
			state:    &execdv1.State{Status: execdv1.Status_STATUS_SIGNALED},
			before:   true,
			feedback: PlanFile + " is not the file staged",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			if tt.before {
				env.OnGetVersion(sandboxFaultChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			register(env, sandboxv1.RunActivityName, func(context.Context, *sandboxv1.RunInput) (*sandboxv1.RunResult, error) {
				return &sandboxv1.RunResult{State: tt.state, Output: tt.output + footer}, nil
			})

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return holdsStaged(ctx, sandbox, plan, rows) })
			err := env.GetWorkflowError()

			var app *temporal.ApplicationError
			switch {
			case tt.feedback != "":
				require.ErrorAs(t, err, &app)
				require.Equal(t, "FindingsRefused", app.Type())
				require.Contains(t, app.Message(), tt.feedback)
			case tt.ends != "":
				require.ErrorContains(t, err, tt.ends)
				require.False(t, errors.As(err, &app) && app.Type() == "FindingsRefused", "an ending error is not feedback: %v", err)
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestFetch(t *testing.T) {
	expired := temporal.NewNonRetryableApplicationError("the store answered 403 Forbidden to fetch /workspace/plan.json; grant a new URL", execdv1.Code_CODE_FAILED_PRECONDITION.String(), nil)
	other := temporal.NewNonRetryableApplicationError("/workspace/plan.json cannot be read; call again", "CODE_INTERNAL", nil)
	tests := []struct {
		name     string
		refusals []error
		before   bool // replaying a run from before regrantChange
		grants   int
		error    string
	}{
		{name: "success - each file granted once", grants: 2},
		{name: "success - a refused URL is granted again", refusals: []error{expired}, grants: 3},
		{name: "error - a URL refused twice fails", refusals: []error{expired, expired}, grants: 2, error: "grant a new URL"},
		{name: "error - another refusal is not granted again", refusals: []error{other}, grants: 1, error: "cannot be read"},
		{name: "error - before the change, a refused URL fails", refusals: []error{expired}, before: true, grants: 1, error: "grant a new URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			if tt.before {
				env.OnGetVersion(regrantChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			store := newStaging(env)
			store.refusals = tt.refusals
			files := map[string][]byte{PlanFile: []byte("[]\n"), RowsFile: []byte("row_id\n")}
			staged := store.stage(files, PlanFile, RowsFile)

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return fetch(ctx, sandbox, staged) })
			err := env.GetWorkflowError()

			require.Equal(t, tt.grants, store.grants)
			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
				return
			}
			require.NoError(t, err)
			require.Equal(t, files, store.fetched)
		})
	}
}

func TestDeposit(t *testing.T) {
	expired := temporal.NewNonRetryableApplicationError("the store answered 403 Forbidden to deposit /workspace/out/results.json; grant a new URL", execdv1.Code_CODE_FAILED_PRECONDITION.String(), nil)
	other := temporal.NewNonRetryableApplicationError("/workspace/out/results.json cannot be read; call again", "CODE_INTERNAL", nil)
	data := []byte(`{"values": []}`)
	tests := []struct {
		name     string
		refusals []error
		key      string // the key Deposit answers, when not the one granted
		grants   int
		error    string
	}{
		{name: "success - the results granted once, under the run's key", grants: 1},
		{name: "error - a Deposit answering another key is refused", key: "stats/other-run/" + ResultsFile, grants: 1, error: `as "stats/other-run/out/results.json", not the key granted`},
		{name: "success - a refused URL is granted again", refusals: []error{expired}, grants: 2},
		{name: "error - a URL refused twice fails", refusals: []error{expired, expired}, grants: 2, error: "grant a new URL"},
		{name: "error - another refusal is not granted again", refusals: []error{other}, grants: 1, error: "cannot be read"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			grants := 0
			register(env, sandboxv1.GrantActivityName, func(_ context.Context, in *sandboxv1.GrantInput) (*sandboxv1.GrantResult, error) {
				if in.GetAccess() != sandboxv1.GrantAccess_GRANT_ACCESS_WRITE {
					return nil, errors.New("granted a read")
				}
				grants++
				return &sandboxv1.GrantResult{Url: stagingURL + in.GetKey()}, nil
			})
			refusals := tt.refusals
			register(env, sandboxv1.DepositActivityName, func(_ context.Context, in *sandboxv1.DepositInput) (*sandboxv1.DepositResult, error) {
				if len(refusals) > 0 {
					err := refusals[0]
					refusals = refusals[1:]
					return nil, err
				}
				if in.GetUrl() != stagingURL+in.GetKey() || in.GetPath() != "/workspace/"+ResultsFile {
					return nil, errors.New("deposited " + in.GetPath() + " to " + in.GetUrl())
				}
				f := digest(ResultsFile, data)
				key := in.GetKey()
				if tt.key != "" {
					key = tt.key
				}
				return &sandboxv1.DepositResult{Key: key, Sha256: f.Sha256, Size: f.Size}, nil
			})
			var got Staged
			env.ExecuteWorkflow(func(ctx workflow.Context) (err error) {
				got, err = deposit(ctx, sandbox, ResultsFile)
				return err
			})
			err := env.GetWorkflowError()

			require.Equal(t, tt.grants, grants)
			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
				return
			}
			require.NoError(t, err)
			want := digest(ResultsFile, data)
			// The run's id.
			want.Key = "stats/default-test-run-id/" + ResultsFile
			require.Equal(t, want, got)
		})
	}
}

func TestActivities_FinishAnalysis(t *testing.T) {
	store, b := newStore(t)
	server := &postAPI{spec: fixtureSpec(t)}
	a := &Activities{API: server.client(t), Store: store}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(a.FinishAnalysis)
	results := Staged{Path: ResultsFile, Key: "stats/run-1/" + ResultsFile, Sha256: digest("", nil).Sha256, Size: maxResultsBytes + 1}

	_, err := env.ExecuteActivity(a.FinishAnalysis, charter, &mcv1.AnalysisSpecGetRequest{}, findings(), Finish{Results: results})

	var app *temporal.ApplicationError
	require.ErrorAs(t, err, &app)
	require.Equal(t, feedbackType, app.Type())
	require.Contains(t, app.Message(), "out/results.json is 67108865 bytes, over the 67108864")
	require.Empty(t, b.objects)
	require.Empty(t, server.posted)
}

func TestGrantsFromEnv(t *testing.T) {
	tests := []struct {
		name           string
		bucket, region string
		error          string
	}{
		{name: "error - no bucket", region: "us-east-1", error: "STATS_STORE_BUCKET and AWS_REGION are required"},
		{name: "error - no region", bucket: "https://data.s3.us-east-1.amazonaws.com", error: "STATS_STORE_BUCKET and AWS_REGION are required"},
		{name: "success - the bucket in its region", bucket: "https://data.s3.us-east-1.amazonaws.com", region: "us-east-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("STATS_STORE_BUCKET", tt.bucket)
			t.Setenv("AWS_REGION", tt.region)

			got, err := GrantsFromEnv()

			if tt.error != "" {
				require.EqualError(t, err, tt.error)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.bucket, got.Bucket)
			require.Equal(t, tt.region, got.Region)
			require.NotNil(t, got.Credentials)
		})
	}
}

// staging stands in for the store as a workflow test reaches it: Grant
// mints a URL naming a key, and Fetch, on the sandbox's queue, files that
// key's object at its path, held to its size and sha256.
type staging struct {
	objects map[string][]byte // by key
	fetched map[string][]byte // by path under /workspace
	order   []string          // the paths fetched, in order
	grants  int
	// refusals are what Fetch answers, in order, before it fetches.
	refusals []error
}

const stagingURL = "https://store.test/"

func newStaging(env *testsuite.TestWorkflowEnvironment) *staging {
	s := &staging{objects: map[string][]byte{}, fetched: map[string][]byte{}}
	register(env, sandboxv1.GrantActivityName, func(_ context.Context, in *sandboxv1.GrantInput) (*sandboxv1.GrantResult, error) {
		if in.GetAccess() != sandboxv1.GrantAccess_GRANT_ACCESS_READ {
			return nil, errors.New("granted a write")
		}
		s.grants++
		return &sandboxv1.GrantResult{Url: stagingURL + in.GetKey()}, nil
	})
	register(env, sandboxv1.FetchActivityName, func(_ context.Context, in *sandboxv1.FetchInput) (*sandboxv1.FetchResult, error) {
		if len(s.refusals) > 0 {
			err := s.refusals[0]
			s.refusals = s.refusals[1:]
			return nil, err
		}
		data, ok := s.objects[strings.TrimPrefix(in.GetUrl(), stagingURL)]
		if !ok {
			return nil, errors.New("no such object")
		}
		if digest("", data) != (Staged{Sha256: in.GetSha256(), Size: in.GetSize()}) {
			return nil, errors.New("not the object staged")
		}
		path := strings.TrimPrefix(in.GetPath(), "/workspace/")
		s.fetched[path] = data
		s.order = append(s.order, path)
		return &sandboxv1.FetchResult{Path: in.GetPath()}, nil
	})
	return s
}

// stage is what a stage activity answers of files, each written under a key
// of its own.
func (s *staging) stage(files map[string][]byte, paths ...string) []Staged {
	var staged []Staged
	for _, path := range paths {
		f := digest(path, files[path])
		f.Key = fmt.Sprintf("k%d/%s", len(s.objects), path)
		s.objects[f.Key] = files[path]
		staged = append(staged, f)
	}
	return staged
}
