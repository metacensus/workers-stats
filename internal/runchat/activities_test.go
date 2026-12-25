package runchat

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/metacensus/workers-stats/internal/analysis"
	"github.com/metacensus/workers-stats/internal/api"
)

// serving is Activities over a server answering body to every request.
func serving(t *testing.T, body proto.Message) *Activities {
	t.Helper()
	data, err := protojson.Marshal(body)
	require.NoError(t, err)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	t.Cleanup(s.Close)
	return &Activities{API: &api.Client{BaseURL: s.URL, TokenFile: token(t), HTTP: s.Client()}}
}

func token(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(path, []byte("t"), 0o600))
	return path
}

func TestActivities_ReadTranscript(t *testing.T) {
	// Twenty messages of 10 KiB each: past transcriptMax.
	list := &mcv1.RunChatMessageList{}
	for seq := uint32(1); seq <= 20; seq++ {
		list.Items = append(list.Items, member(seq, strings.Repeat("x", 10<<10)))
	}

	got, err := serving(t, list).ReadTranscript(context.Background(), key)

	require.NoError(t, err)
	require.LessOrEqual(t, len(got), transcriptMax)
	staged := &mcv1.RunChatMessageList{}
	require.NoError(t, protojson.Unmarshal(got, staged))
	n := len(staged.GetItems())
	require.Less(t, n, 20)
	// The newest that fit: one more would not.
	require.Greater(t, len(got)+10<<10, transcriptMax)
	for i, m := range staged.GetItems() {
		require.Equal(t, uint32(20-n+1+i), m.GetSeq())
	}
}

func TestActivities_ReadResult(t *testing.T) {
	// result is a paper's: rows each citing evidence of its own, of size bytes.
	result := func(rows, size int) *mcv1.Result {
		r := &mcv1.Result{Id: "result:a", PaperId: "paper-a", SchemaVersion: "v1"}
		for i := range rows {
			k := fmt.Sprint("e", i)
			r.Evidence = append(r.Evidence, &mcv1.ResultEvidence{Key: k, Kind: mcv1.ResultEvidence_Quote, Text: strings.Repeat("x", size)})
			r.Rows = append(r.Rows, &mcv1.ResultRow{Entity: "arm", Key: fmt.Sprint("row-", i), Cells: []*mcv1.ResultCell{{Field: "n", EvidenceKeys: []string{k}}}})
		}
		return r
	}
	tests := []struct {
		name     string
		result   *mcv1.Result
		limit    int
		wantRows int
		wantNil  bool
	}{
		{name: "success - a result that fits is staged whole", result: result(3, 10), limit: resultsBudget, wantRows: 3},
		{name: "success - a result past the limit is staged as its head of rows that fits, with their evidence", result: result(5, 100<<10), limit: 250 << 10, wantRows: 2},
		{name: "success - a limit past what a file moves is held to it", result: result(20, 100<<10), limit: 4 << 20, wantRows: 10},
		{name: "success - a result of which not one row fits is nil", result: result(3, 100<<10), limit: 50 << 10, wantNil: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := serving(t, tt.result).ReadResult(context.Background(), &mcv1.ResultGetRequest{TopicId: "t", RunId: "r", ResultId: "result:a"}, tt.limit)

			require.NoError(t, err)
			if tt.wantNil {
				require.Nil(t, got)
				return
			}
			require.LessOrEqual(t, len(got), min(tt.limit, handle.MaxFileBytes))
			staged := &mcv1.Result{}
			require.NoError(t, protojson.Unmarshal(got, staged))
			require.Len(t, staged.GetRows(), tt.wantRows)
			require.Len(t, staged.GetEvidence(), tt.wantRows)
			require.Equal(t, "paper-a", staged.GetPaperId())
			for i, row := range staged.GetRows() {
				require.Equal(t, fmt.Sprint("row-", i), row.GetKey())
				require.Equal(t, row.GetCells()[0].GetEvidenceKeys()[0], staged.GetEvidence()[i].GetKey())
			}
		})
	}
}

func TestActivities_Reply(t *testing.T) {
	tests := []struct {
		name string
		// statuses are the API's answers, one per call; past the last it
		// answers 200.
		statuses []int
		codes    []string
		// listed is the conversation a retried refusal reads.
		listed    []*mcv1.RunChatMessage
		wantCalls int
		wantLists int
		wantErr   string
	}{
		{name: "success - posted", wantCalls: 1},
		{name: "success - a rate limit retries", statuses: []int{http.StatusTooManyRequests}, codes: []string{"rate_limited"}, wantCalls: 2},
		{name: "success - a server error retries", statuses: []int{http.StatusBadGateway}, wantCalls: 2},
		{
			name:     "success - a 503 retries, and its commit answers 409 already_exists for this reply",
			statuses: []int{http.StatusServiceUnavailable, http.StatusConflict}, codes: []string{"unavailable", "already_exists"},
			listed:    []*mcv1.RunChatMessage{member(4, "q"), {Seq: 5, Role: mcv1.AnalysisChatMessage_Agent, Text: "x", InReplyTo: 4}},
			wantCalls: 2, wantLists: 1,
		},
		{
			name:     "success - a retried stale_revision of a reply that landed is done",
			statuses: []int{http.StatusServiceUnavailable, http.StatusConflict}, codes: []string{"unavailable", "stale_revision"},
			listed:    []*mcv1.RunChatMessage{member(4, "q"), {Seq: 5, Role: mcv1.AnalysisChatMessage_Agent, Text: "x", InReplyTo: 4}},
			wantCalls: 2, wantLists: 1,
		},
		{name: "error - a first attempt's 409 already_exists ends unretried, the conversation unread", statuses: []int{http.StatusConflict}, codes: []string{"already_exists"}, wantCalls: 1, wantErr: "already_exists"},
		{
			name:     "error - a retried 409 already_exists stands when a note holds the key",
			statuses: []int{http.StatusServiceUnavailable, http.StatusConflict}, codes: []string{"unavailable", "already_exists"},
			listed:    []*mcv1.RunChatMessage{member(4, "q"), {Seq: 5, Role: mcv1.AnalysisChatMessage_Agent, Text: analysis.Note, InReplyTo: 4}},
			wantCalls: 2, wantLists: 1, wantErr: "already_exists",
		},
		{name: "error - a 422 ends unretried, typed by its code", statuses: []int{http.StatusUnprocessableEntity}, codes: []string{"invalid_content"}, wantCalls: 1, wantErr: "invalid_content"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls, lists := 0, 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					lists++
					require.Equal(t, key.GetUserId(), r.URL.Query().Get("userId"))
					data, err := protojson.Marshal(&mcv1.RunChatMessageList{Items: tt.listed})
					require.NoError(t, err)
					_, _ = w.Write(data)
					return
				}
				calls++
				if calls <= len(tt.statuses) {
					code := ""
					if calls <= len(tt.codes) {
						code = tt.codes[calls-1]
					}
					w.WriteHeader(tt.statuses[calls-1])
					_, _ = w.Write([]byte(`{"error": "no", "code": "` + code + `"}`))
					return
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer s.Close()
			a := &Activities{API: &api.Client{BaseURL: s.URL, TokenFile: token(t), HTTP: &http.Client{}}}
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			register(env, ReplyName, a.Reply)

			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
				reply := &mcv1.RunChatMessageReplyRequest{TopicId: key.GetTopicId(), RunId: key.GetRunId(), UserId: key.GetUserId(), Text: "x", Cites: []*mcv1.AnalysisCell{{RowId: "a", Field: "n"}}, InReplyTo: 4}
				return workflow.ExecuteActivity(analysis.Posting(ctx), ReplyName, reply).Get(ctx, nil)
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
			require.True(t, errors.As(err, &app) && app.NonRetryable())
		})
	}
}
