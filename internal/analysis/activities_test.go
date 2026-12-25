package analysis

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

type rowsFunc func() ([]Row, error)

func (f rowsFunc) Rows(context.Context, *mcv1.AnalysisSpec) ([]Row, error) { return f() }

func TestReadRows(t *testing.T) {
	first := func(n int) func([]Row) ([]Row, error) {
		return func(r []Row) ([]Row, error) { return r[:n], nil }
	}
	unread := func([]Row) ([]Row, error) { return nil, errors.New("read") }
	var papers []string
	for _, r := range fixtureRows(t) {
		papers = append(papers, r.PaperID)
	}
	tests := []struct {
		name  string
		spec  func(*mcv1.AnalysisSpec)
		rows  func([]Row) ([]Row, error)
		want  int // how many of the fixture's rows, from its first
		error string
	}{
		{
			name:  "error - every study left out, and no row read",
			spec:  exclude(papers...),
			rows:  unread,
			error: "no study remains: every study the spec names is left out. Keep the studies to combine",
		},
		{
			name:  "error - a plan step naming a left-out study's row",
			spec:  exclude("tpt-madras-1980"),
			rows:  unread,
			error: "step s8 of the plan marks row bcg-08 as not poolable, but the spec leaves out its study, tpt-madras-1980. Remove the mark, or keep the study",
		},
		{name: "success - one row per study", rows: first(13), want: 13},
		{name: "success - no row for an excluded paper's study", spec: exclude("comstock-1976"), rows: first(12), want: 12},
		{name: "success - no row for an overlap's dropped paper's study", spec: overlap("comstock-1974", "comstock-1976"), rows: first(12), want: 12},
		{
			name: "success - no row for an overlap's dropped paper's study, its kept paper excluded too",
			spec: func(s *mcv1.AnalysisSpec) {
				exclude("comstock-1976")(s)
				overlap("comstock-1976", "comstock-webster-1969")(s)
			},
			rows: first(11),
			want: 11,
		},
		{
			name:  "error - a spec that names no study, and no row read",
			spec:  func(s *mcv1.AnalysisSpec) { s.Comparability.Studies = nil },
			rows:  unread,
			error: "the spec names no study. Choose the studies to combine",
		},
		{
			name:  "error - a plan of no steps, and no row read",
			spec:  func(s *mcv1.AnalysisSpec) { s.Plan = nil },
			rows:  unread,
			error: "the plan has no steps. Ask the agent to propose a plan",
		},
		{
			name: "error - two studies of one paper, and no row read",
			spec: func(s *mcv1.AnalysisSpec) {
				s.Comparability.Studies[1].PaperId = s.Comparability.Studies[0].PaperId
			},
			rows:  unread,
			error: "the spec names more than one study of aronson-1948, and an analysis combines one per paper. Keep one of them",
		},
		{
			name: "error - more rows than an analysis holds",
			rows: func(r []Row) ([]Row, error) {
				r[0].RowID = strings.Repeat("x", handle.MaxFileBytes)
				return r, nil
			},
			spec: func(s *mcv1.AnalysisSpec) {
				s.Comparability.Studies[0].ExposedRowId = strings.Repeat("x", handle.MaxFileBytes)
			},
			error: "over the 1048576 an analysis can hold. Leave out some studies",
		},
		{name: "error - a left-out study's row", spec: exclude("comstock-1976"), rows: first(13), error: "13 rows for 12 studies"},
		{name: "error - a study without its row", rows: func(r []Row) ([]Row, error) { return r[1:], nil }, error: "12 rows for 13 studies"},
		{
			name: "error - a row another study's",
			rows: func(r []Row) ([]Row, error) {
				r[0], r[1] = r[1], r[0]
				return r, nil
			},
			error: "row 0 is bcg-02 of ferguson-simes-1949, not study bcg-01 of aronson-1948",
		},
		{name: "error - the reader's", rows: func([]Row) ([]Row, error) { return nil, errors.New("down") }, error: "down"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := fixtureRows(t)
			a := &Activities{Rows: rowsFunc(func() ([]Row, error) { return tt.rows(rows) })}
			spec := fixtureSpec(t)
			if tt.spec != nil {
				tt.spec(spec)
			}
			got, err := a.ReadRows(context.Background(), spec)
			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
				return
			}
			require.NoError(t, err)
			require.Equal(t, strings.Join(strings.SplitAfter(string(read(t, "inputs/bcg.csv")), "\n")[:1+tt.want], ""), string(got))
		})
	}
}

func TestPostAnalysis(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		retryable bool
		kind      string
	}{
		{name: "success - posted", status: http.StatusOK},
		{name: "error - a refusal does not retry", status: http.StatusConflict, kind: "finished"},
		{name: "error - a server error retries", status: http.StatusBadGateway, retryable: true},
		{name: "error - a timeout retries", status: http.StatusRequestTimeout, retryable: true},
		{name: "error - a rate limit retries", status: http.StatusTooManyRequests, retryable: true},
		{name: "error - a 401 while the token file rotates retries", status: http.StatusUnauthorized, retryable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"error": "no", "code": "finished"}`))
			}))
			defer s.Close()
			path := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(path, []byte("t"), 0o600))
			a := &Activities{API: &api.Client{BaseURL: s.URL, TokenFile: path, HTTP: s.Client()}}

			var env testsuite.WorkflowTestSuite
			act := env.NewTestActivityEnvironment()
			act.RegisterActivity(a.PostAnalysis)
			_, err := act.ExecuteActivity(a.PostAnalysis, &mcv1.AnalysisUpdateRequest{TopicId: "t", AnalysisId: "a"})
			if tt.status == http.StatusOK {
				require.NoError(t, err)
				return
			}
			var app *temporal.ApplicationError
			if !tt.retryable {
				require.ErrorAs(t, err, &app)
				require.True(t, app.NonRetryable())
				require.Equal(t, tt.kind, app.Type())
				return
			}
			require.Error(t, err)
			require.False(t, errors.As(err, &app) && app.NonRetryable())
		})
	}
}

func TestReply(t *testing.T) {
	tests := []struct {
		name string
		// statuses are the API's answers, one per call; past the last it
		// answers 200.
		statuses []int
		codes    []string
		// listed is the conversation a retried refusal reads.
		listed []*mcv1.AnalysisChatMessage
		// down closes the server first, so no connection is made; noToken
		// leaves the token file unwritten, so no request is sent.
		down      bool
		noToken   bool
		wantCalls int
		wantLists int
		wantErr   string
	}{
		{name: "success - posted", wantCalls: 1},
		{name: "success - a rate limit retries", statuses: []int{http.StatusTooManyRequests}, codes: []string{"rate_limited"}, wantCalls: 2},
		{name: "success - a 401 while the token file rotates retries", statuses: []int{http.StatusUnauthorized}, codes: []string{"unauthenticated"}, wantCalls: 2},
		{name: "success - a server error retries", statuses: []int{http.StatusBadGateway}, wantCalls: 2},
		{name: "success - a timeout retries", statuses: []int{http.StatusRequestTimeout}, wantCalls: 2},
		{
			name:     "success - a 503 unavailable retries, and its commit answers 409 already_exists for this reply",
			statuses: []int{http.StatusServiceUnavailable, http.StatusConflict}, codes: []string{"unavailable", "already_exists"},
			listed:    []*mcv1.AnalysisChatMessage{{Seq: 4, Role: mcv1.AnalysisChatMessage_Member}, {Seq: 5, Role: mcv1.AnalysisChatMessage_Agent, Text: "x", InReplyTo: 4}},
			wantCalls: 2, wantLists: 1,
		},
		{
			name:     "success - a retried refusal of a reply that landed is done",
			statuses: []int{http.StatusServiceUnavailable, http.StatusUnprocessableEntity}, codes: []string{"unavailable", "invalid_content"},
			listed:    []*mcv1.AnalysisChatMessage{{Seq: 4, Role: mcv1.AnalysisChatMessage_Member}, {Seq: 5, Role: mcv1.AnalysisChatMessage_Agent, Text: "x", InReplyTo: 4}},
			wantCalls: 2, wantLists: 1,
		},
		{name: "error - a first attempt's 409 already_exists ends unretried, typed by its code, the conversation unread", statuses: []int{http.StatusConflict}, codes: []string{"already_exists"}, wantCalls: 1, wantErr: "already_exists"},
		{
			name:     "error - a retried 409 already_exists stands when a note holds the key",
			statuses: []int{http.StatusServiceUnavailable, http.StatusConflict}, codes: []string{"unavailable", "already_exists"},
			listed:    []*mcv1.AnalysisChatMessage{{Seq: 4, Role: mcv1.AnalysisChatMessage_Member}, {Seq: 5, Role: mcv1.AnalysisChatMessage_Agent, Text: Note, InReplyTo: 4}},
			wantCalls: 2, wantLists: 1, wantErr: "already_exists",
		},
		{
			name:     "error - a retried refusal stands when no Agent message answers the same message",
			statuses: []int{http.StatusServiceUnavailable, http.StatusUnprocessableEntity}, codes: []string{"unavailable", "invalid_content"},
			listed:    []*mcv1.AnalysisChatMessage{{Seq: 4, Role: mcv1.AnalysisChatMessage_Member}, {Seq: 5, Role: mcv1.AnalysisChatMessage_Member, InReplyTo: 4}, {Seq: 6, Role: mcv1.AnalysisChatMessage_Agent, InReplyTo: 3}},
			wantCalls: 2, wantLists: 1, wantErr: "invalid_content",
		},
		{name: "error - a 409 stale_revision ends unretried, typed by its code", statuses: []int{http.StatusConflict}, codes: []string{"stale_revision"}, wantCalls: 1, wantErr: "stale_revision"},
		{name: "error - a 422 ends unretried, typed by its code, the conversation unread", statuses: []int{http.StatusUnprocessableEntity}, codes: []string{"invalid_content"}, wantCalls: 1, wantErr: "invalid_content"},
		{name: "error - a request never sent retries until the policy ends it", noToken: true, wantErr: "no such file"},
		{name: "error - a connection never made retries until the policy ends it", down: true, wantErr: "dial"},
		{name: "error - an unclear transport failure retries until the policy ends it", statuses: []int{0, 0, 0, 0, 0}, wantCalls: 5, wantErr: "EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls, lists := 0, 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					lists++
					data, err := protojson.Marshal(&mcv1.AnalysisChatMessageList{Items: tt.listed})
					require.NoError(t, err)
					_, _ = w.Write(data)
					return
				}
				calls++
				if calls <= len(tt.statuses) {
					status := tt.statuses[calls-1]
					if status == 0 {
						// The connection drops with no answer.
						conn, _, err := w.(http.Hijacker).Hijack()
						require.NoError(t, err)
						require.NoError(t, conn.Close())
						return
					}
					code := ""
					if calls <= len(tt.codes) {
						code = tt.codes[calls-1]
					}
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error": "no", "code": "` + code + `"}`))
					return
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			if tt.down {
				s.Close()
			} else {
				defer s.Close()
			}
			path := filepath.Join(t.TempDir(), "token")
			if !tt.noToken {
				require.NoError(t, os.WriteFile(path, []byte("t"), 0o600))
			}
			a := &Activities{API: &api.Client{BaseURL: s.URL, TokenFile: path, HTTP: &http.Client{}}}
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			register(env, ReplyName, a.Reply)

			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
				reply := &mcv1.AnalysisChatMessageReplyRequest{TopicId: "t", AnalysisSpecId: "s", Text: "x", InReplyTo: 4}
				return workflow.ExecuteActivity(Posting(ctx), ReplyName, reply).Get(ctx, nil)
			})
			err := env.GetWorkflowError()

			require.Equal(t, tt.wantCalls, calls)
			require.Equal(t, tt.wantLists, lists)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			var app *temporal.ApplicationError
			require.Equal(t, tt.codes != nil, errors.As(err, &app) && app.NonRetryable())
		})
	}
}

func TestReadCell(t *testing.T) {
	const (
		specPath = "/metacensus/api/v1/topic/topic:t/analysis-spec/analysisspec:t"
		results  = "/metacensus/api/v1/topic/topic:t/run/run:1/result"
	)
	// served is the run's results in the order ListResults lists them:
	// paper-a's before paper-b's, which holds the study's exposed row.
	served := func() []*mcv1.Result {
		return []*mcv1.Result{
			{Id: "result:a", RunId: "run:1", PaperId: "paper-a", SchemaVersion: "v2", Evidence: []*mcv1.ResultEvidence{{Key: "q1"}}, Rows: []*mcv1.ResultRow{
				studyRow("a-study", "death"),
				armRow("a-exp", "a-study", "treated", number("3"), number("100")),
			}},
			{Id: "result:b", RunId: "run:1", PaperId: "paper-b", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
				studyRow("b-study", "death"),
				armRow("b-exp", "b-study", "treated", number("4"), number("40")),
			}},
		}
	}
	spec := func() *mcv1.AnalysisSpec {
		return &mcv1.AnalysisSpec{
			TopicId: "topic:t", Id: "analysisspec:t",
			Selection: &mcv1.AnalysisSelection{RunId: "run:1", SchemaVersion: "v2"},
			Comparability: &mcv1.AnalysisComparability{Studies: []*mcv1.AnalysisComparability_Study{
				{PaperId: "paper-b", ExposedRowId: "b-exp", ComparatorRowId: "b-cmp"},
			}},
		}
	}
	found := func(id, paper string, row *mcv1.ResultRow) *mcv1.Result {
		return &mcv1.Result{Id: id, RunId: "run:1", PaperId: paper, SchemaVersion: "v2", Rows: []*mcv1.ResultRow{row}}
	}
	tests := []struct {
		name    string
		cell    *mcv1.AnalysisCell
		spec    func(*mcv1.AnalysisSpec)
		results func([]*mcv1.Result) []*mcv1.Result
		// refuse names the call the API refuses: spec, list or get.
		refuse   string
		want     *mcv1.Result
		wantGets []string
		kind     string // a non-retryable error's type
	}{
		{
			name: "success - a row a study names is read from its paper first, with the named cell alone",
			cell: &mcv1.AnalysisCell{RowId: "b-exp", Field: "n_events"},
			want: found("result:b", "paper-b", &mcv1.ResultRow{Entity: "arm", Key: "b-exp", ParentKey: "b-study", Cells: []*mcv1.ResultCell{
				{Field: "n_events", Values: []*mcv1.Value{number("4")}, EvidenceKeys: []string{"q1"}},
			}}),
			wantGets: []string{"result:b"},
		},
		{
			name:     "success - a row no study names is found by reading the results in turn",
			cell:     &mcv1.AnalysisCell{RowId: "a-study", Field: "outcome"},
			want:     found("result:a", "paper-a", studyRow("a-study", "death")),
			wantGets: []string{"result:a"},
		},
		{
			name: "success - a result at another schema version is not read",
			cell: &mcv1.AnalysisCell{RowId: "a-study", Field: "outcome"},
			results: func(r []*mcv1.Result) []*mcv1.Result {
				return append([]*mcv1.Result{{Id: "result:a1", RunId: "run:1", PaperId: "paper-a", SchemaVersion: "v1", Rows: []*mcv1.ResultRow{studyRow("a-study", "survival")}}}, r...)
			},
			want:     found("result:a", "paper-a", studyRow("a-study", "death")),
			wantGets: []string{"result:a"},
		},
		{
			name:     "success - a row the run does not hold gives no rows",
			cell:     &mcv1.AnalysisCell{RowId: "z-exp", Field: "n_events"},
			want:     &mcv1.Result{},
			wantGets: []string{"result:a", "result:b"},
		},
		{
			name: "error - a spec that selects no run is refused before any result is read",
			cell: &mcv1.AnalysisCell{RowId: "b-exp", Field: "n_events"},
			spec: func(s *mcv1.AnalysisSpec) { s.Selection.RunId = "" },
			kind: "CellNotRead",
		},
		{
			name:   "error - a refused spec read does not retry, typed by its code",
			cell:   &mcv1.AnalysisCell{RowId: "b-exp", Field: "n_events"},
			refuse: "spec",
			kind:   "not_admitted",
		},
		{
			name:   "error - a refused results list does not retry, typed by its code",
			cell:   &mcv1.AnalysisCell{RowId: "b-exp", Field: "n_events"},
			refuse: "list",
			kind:   "not_admitted",
		},
		{
			name:     "error - a refused result read does not retry, typed by its code",
			cell:     &mcv1.AnalysisCell{RowId: "b-exp", Field: "n_events"},
			refuse:   "get",
			wantGets: []string{"result:b"},
			kind:     "not_admitted",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, r := spec(), served()
			if tt.spec != nil {
				tt.spec(s)
			}
			if tt.results != nil {
				r = tt.results(r)
			}
			var gets []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				id, isGet := strings.CutPrefix(req.URL.Path, results+"/")
				var call string
				switch {
				case req.URL.Path == specPath:
					call = "spec"
				case req.URL.Path == results:
					call = "list"
				case isGet:
					call = "get"
					gets = append(gets, id)
				}
				if call == tt.refuse {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error": "no", "code": "not_admitted"}`))
					return
				}
				var answer proto.Message
				switch call {
				case "spec":
					answer = s
				case "list":
					list := &mcv1.ResultList{}
					for _, res := range r {
						list.Items = append(list.Items, &mcv1.ResultSummary{Id: res.GetId(), PaperId: res.GetPaperId(), SchemaVersion: res.GetSchemaVersion()})
					}
					answer = list
				case "get":
					for _, res := range r {
						if res.GetId() == id {
							answer = res
						}
					}
				}
				if answer == nil {
					t.Errorf("unexpected %s %s", req.Method, req.URL)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				data, err := protojson.Marshal(answer)
				require.NoError(t, err)
				_, _ = w.Write(data)
			}))
			defer srv.Close()
			token := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
			a := &Activities{API: &api.Client{BaseURL: srv.URL, TokenFile: token, HTTP: srv.Client()}}
			act := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			act.RegisterActivity(a.ReadCell)

			val, err := act.ExecuteActivity(a.ReadCell, &mcv1.AnalysisSpecGetRequest{TopicId: "topic:t", AnalysisSpecId: "analysisspec:t"}, tt.cell)

			require.Equal(t, tt.wantGets, gets)
			if tt.kind != "" {
				var app *temporal.ApplicationError
				require.ErrorAs(t, err, &app)
				require.True(t, app.NonRetryable())
				require.Equal(t, tt.kind, app.Type())
				return
			}
			require.NoError(t, err)
			var got *mcv1.Result
			require.NoError(t, val.Get(&got))
			require.True(t, proto.Equal(tt.want, got), "got %v", got)
		})
	}
}
