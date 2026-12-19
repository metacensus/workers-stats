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

	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

type rowsFunc func() ([]Row, error)

func (f rowsFunc) Rows(context.Context, *mcv1.AnalysisSpec, string) ([]Row, error) { return f() }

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
			got, err := a.ReadRows(context.Background(), spec, "")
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
		code     string
		// down closes the server first, so no connection is made; noToken
		// leaves the token file unwritten, so no request is sent.
		down      bool
		noToken   bool
		wantCalls int
		wantErr   string
	}{
		{name: "success - posted", wantCalls: 1},
		{name: "success - a rate limit retries", statuses: []int{http.StatusTooManyRequests}, code: "rate_limited", wantCalls: 2},
		{name: "success - a 401 while the token file rotates retries", statuses: []int{http.StatusUnauthorized}, code: "unauthenticated", wantCalls: 2},
		{name: "error - a refusal ends unretried, typed by its code", statuses: []int{http.StatusConflict}, code: "stale_revision", wantCalls: 1, wantErr: "stale_revision"},
		{name: "error - a server error may have written, and ends unretried", statuses: []int{http.StatusBadGateway}, wantCalls: 1, wantErr: "Ambiguous"},
		{name: "error - a timeout may have written, and ends unretried", statuses: []int{http.StatusRequestTimeout}, wantCalls: 1, wantErr: "Ambiguous"},
		{name: "error - a 503 unavailable may have committed, and ends unretried", statuses: []int{http.StatusServiceUnavailable}, code: "unavailable", wantCalls: 1, wantErr: "Ambiguous"},
		{name: "error - a request never sent retries until the policy ends it", noToken: true, wantErr: "not sent"},
		{name: "error - a connection never made retries until the policy ends it", down: true, wantErr: "dial"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				if calls <= len(tt.statuses) {
					w.WriteHeader(tt.statuses[calls-1])
					_, _ = w.Write([]byte(`{"error": "no", "code": "` + tt.code + `"}`))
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
				reply := &mcv1.AnalysisChatMessageReplyRequest{TopicId: "t", AnalysisSpecId: "s", Text: "x"}
				return workflow.ExecuteActivity(posting(ctx), ReplyName, reply).Get(ctx, nil)
			})
			err := env.GetWorkflowError()

			require.Equal(t, tt.wantCalls, calls)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			if tt.down || tt.noToken {
				require.NotContains(t, err.Error(), "Ambiguous")
			}
		})
	}
}
