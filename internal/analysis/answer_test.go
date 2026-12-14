package analysis

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

var conversation = &mcv1.AnalysisMessageListRequest{TopicId: "topic:bcg", AnalysisSpecId: "analysisspec:bcg"}

func TestPrepareAnswer(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	register(env, ReadSpecName, func(_ context.Context, in *mcv1.AnalysisSpecGetRequest) (*mcv1.AnalysisSpec, error) {
		require.Zero(t, in.GetRevision())
		return &mcv1.AnalysisSpec{Id: in.GetAnalysisSpecId(), Revision: 4}, nil
	})
	register(env, ListMessagesName, func(_ context.Context, in *mcv1.AnalysisMessageListRequest) (*mcv1.AnalysisMessageList, error) {
		require.Zero(t, in.GetAfter())
		return &mcv1.AnalysisMessageList{Items: []*mcv1.AnalysisMessage{{Seq: 1, Text: "why RR?"}}}, nil
	})
	var put []string
	register(env, sandboxv1.PutFileActivityName, func(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
		put = append(put, in.GetPath())
		return &sandboxv1.PutFileResult{}, nil
	})

	env.ExecuteWorkflow(func(ctx workflow.Context) error { return prepareAnswer(ctx, conversation, sandbox) })

	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []string{SpecFile, MessagesFile}, put)
}

func TestAfterAnswer(t *testing.T) {
	tests := []struct {
		name         string
		text         string
		artifacts    map[string]string
		replyErr     error
		wantText     string
		wantFeedback string
	}{
		{
			name:      "success - the reply posted with its artifacts' text",
			text:      "Pooled RR is 0.49.",
			artifacts: map[string]string{"out/table.txt": "a 1\nb 2\n"},
			wantText:  "Pooled RR is 0.49.\n\nout/table.txt:\n```\na 1\nb 2\n```",
		},
		{
			name:         "error - a binary artifact is feedback",
			text:         "See the plot.",
			artifacts:    map[string]string{"out/forest.png": "\x89PNG\xff"},
			wantFeedback: "out/forest.png is not text a reply can carry",
		},
		{
			name:         "error - a reply the API refuses is feedback",
			text:         "x",
			replyErr:     temporal.NewNonRetryableApplicationError("400 invalid: proposal base", "invalid", nil),
			wantFeedback: "400 invalid: proposal base",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			var posted []*mcv1.AnalysisMessageReplyRequest
			register(env, ReplyName, func(_ context.Context, in *mcv1.AnalysisMessageReplyRequest) (*mcv1.AnalysisMessage, error) {
				posted = append(posted, in)
				return &mcv1.AnalysisMessage{}, tt.replyErr
			})
			register(env, sandboxv1.GetFileActivityName, func(_ context.Context, in *sandboxv1.GetFileInput) (*sandboxv1.GetFileResult, error) {
				return &sandboxv1.GetFileResult{Data: []byte(tt.artifacts[in.GetPath()])}, nil
			})
			var paths []string
			for p := range tt.artifacts {
				paths = append(paths, p)
			}
			result := &operant.Result[*mcv1.AnalysisMessageReplyRequest]{Output: &mcv1.AnalysisMessageReplyRequest{TopicId: "other", Text: tt.text}, Artifacts: paths}

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return afterAnswer(ctx, conversation, result, sandbox) })
			err := env.GetWorkflowError()

			if tt.wantFeedback != "" {
				var app *temporal.ApplicationError
				require.ErrorAs(t, err, &app)
				require.Equal(t, "FindingsRefused", app.Type())
				require.Contains(t, app.Message(), tt.wantFeedback)
				return
			}
			require.NoError(t, err)
			require.Len(t, posted, 1)
			require.Equal(t, "topic:bcg", posted[0].GetTopicId())
			require.Equal(t, "analysisspec:bcg", posted[0].GetAnalysisSpecId())
			require.Equal(t, tt.wantText, posted[0].GetText())
		})
	}
}
