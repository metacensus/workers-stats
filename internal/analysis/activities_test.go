package analysis

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

type rowsFunc func() ([]Row, error)

func (f rowsFunc) Rows(context.Context, *mcv1.AnalysisSpec) ([]Row, error) { return f() }

func TestReadRows(t *testing.T) {
	tests := []struct {
		name  string
		rows  func([]Row) ([]Row, error)
		error string
	}{
		{name: "success - one row per study", rows: func(r []Row) ([]Row, error) { return r, nil }},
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
			got, err := a.ReadRows(context.Background(), fixtureSpec(t))
			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
				return
			}
			require.NoError(t, err)
			require.Equal(t, string(read(t, "inputs/bcg.csv")), string(got))
		})
	}
}

func TestUnservedRows(t *testing.T) {
	_, err := unserved{}.Rows(context.Background(), nil)
	var app *temporal.ApplicationError
	require.ErrorAs(t, err, &app)
	require.True(t, app.NonRetryable())
	require.Equal(t, "RowsUnserved", app.Type())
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
