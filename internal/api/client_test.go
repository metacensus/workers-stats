package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

type seen struct {
	method, path, query, auth, body string
}

func serve(t *testing.T, status int, answer string, got *seen) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		*got = seen{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Authorization"), string(body)}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(s.Close)
	return s
}

func token(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(path, []byte(value), 0o600))
	return path
}

func TestCall(t *testing.T) {
	tests := []struct {
		name   string
		rpc    string
		in     *mcv1.AnalysisSpecGetRequest
		status int
		answer string
		want   seen
		error  string
	}{
		{
			name:   "success - a read's path and query",
			rpc:    "GetAnalysisSpec",
			in:     &mcv1.AnalysisSpecGetRequest{TopicId: "topic:a/b", AnalysisSpecId: "analysisspec:1", Revision: 2},
			status: http.StatusOK,
			answer: `{"id": "analysisspec:1", "revision": 2, "later": true}`,
			want:   seen{method: "GET", path: "/metacensus/api/v1/topic/topic:a%2Fb/analysis-spec/analysisspec:1", query: "revision=2", auth: "Bearer t0k"},
		},
		{
			name:   "success - a large number in the query stays digits",
			rpc:    "GetAnalysisSpec",
			in:     &mcv1.AnalysisSpecGetRequest{TopicId: "topic:a", AnalysisSpecId: "analysisspec:1", Revision: 1000000},
			status: http.StatusOK,
			answer: `{"revision": 2}`,
			want:   seen{method: "GET", path: "/metacensus/api/v1/topic/topic:a/analysis-spec/analysisspec:1", query: "revision=1000000", auth: "Bearer t0k"},
		},
		{
			name:   "error - a refusal's code",
			rpc:    "GetAnalysisSpec",
			in:     &mcv1.AnalysisSpecGetRequest{TopicId: "topic:a", AnalysisSpecId: "analysisspec:1"},
			status: http.StatusForbidden,
			answer: `{"error": "not a member", "code": "not_member"}`,
			error:  "403 not_member: not a member",
		},
		{
			name:  "error - an unknown route",
			rpc:   "GetNothing",
			in:    &mcv1.AnalysisSpecGetRequest{},
			error: "no route GetNothing",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got seen
			s := serve(t, tt.status, tt.answer, &got)
			c := &Client{BaseURL: s.URL, TokenFile: token(t, "t0k\n"), HTTP: s.Client()}
			out := &mcv1.AnalysisSpec{}
			err := c.Call(context.Background(), tt.rpc, tt.in, out)
			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
			require.Equal(t, uint32(2), out.GetRevision())
		})
	}
}

func TestCallPostsTheRequest(t *testing.T) {
	var got seen
	s := serve(t, http.StatusOK, `{"id": "analysis:1", "status": "Complete"}`, &got)
	c := &Client{BaseURL: s.URL, TokenFile: token(t, "t0k"), HTTP: s.Client()}
	out := &mcv1.Analysis{}
	in := &mcv1.AnalysisUpdateRequest{TopicId: "topic:a", AnalysisId: "analysis:1", Status: mcv1.Analysis_Complete}
	require.NoError(t, c.Call(context.Background(), "UpdateAnalysis", in, out))
	require.Equal(t, "POST", got.method)
	require.Equal(t, "/metacensus/api/v1/topic/topic:a/analysis/analysis:1", got.path)
	require.JSONEq(t, `{"topicId": "topic:a", "analysisId": "analysis:1", "status": "Complete"}`, got.body)
	require.Equal(t, mcv1.Analysis_Complete, out.GetStatus())
}

func TestCallNeedsAToken(t *testing.T) {
	var got seen
	s := serve(t, http.StatusOK, `{}`, &got)
	c := &Client{BaseURL: s.URL, TokenFile: token(t, " \n"), HTTP: s.Client()}
	err := c.Call(context.Background(), "GetAnalysis", &mcv1.AnalysisGetRequest{TopicId: "t", AnalysisId: "a"}, &mcv1.Analysis{})
	require.ErrorContains(t, err, "is empty")
	require.Empty(t, got.method)
}
