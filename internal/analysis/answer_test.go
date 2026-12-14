package analysis

import (
	"context"
	"errors"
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
		name      string
		text      string
		artifacts map[string]string
		// missing names an artifact the sandbox does not hold.
		missing      string
		replyErr     error
		wantText     string
		wantFeedback string
		wantEnds     string
		wantPosts    int
	}{
		{
			name:      "success - the reply posted with its artifacts' text",
			text:      "Pooled RR is 0.49.",
			artifacts: map[string]string{"/workspace/out/table.txt": "a 1\nb 2\n"},
			wantText:  "Pooled RR is 0.49.\n\n/workspace/out/table.txt:\n```\na 1\nb 2\n```",
			wantPosts: 1,
		},
		{
			name:         "error - a binary artifact is feedback",
			text:         "See the plot.",
			artifacts:    map[string]string{"/workspace/out/forest.png": "\x89PNG\xff"},
			wantFeedback: "/workspace/out/forest.png is not text a reply can carry",
		},
		{
			name:         "error - an artifact the sandbox does not hold is feedback",
			text:         "See the table.",
			missing:      "/workspace/out/table.txt",
			wantFeedback: "/workspace/out/table.txt could not be read",
		},
		{
			name:         "error - a 400 message_invalid is feedback",
			text:         "x",
			replyErr:     temporal.NewNonRetryableApplicationError("400 message_invalid: proposal base", "message_invalid", nil),
			wantFeedback: "400 message_invalid: proposal base",
			wantPosts:    1,
		},
		{
			name:         "error - a 422 invalid_content is feedback",
			text:         "x",
			replyErr:     temporal.NewNonRetryableApplicationError("422 invalid_content: text", "invalid_content", nil),
			wantFeedback: "422 invalid_content: text",
			wantPosts:    1,
		},
		{
			name:      "error - a 403 ends the Operant",
			text:      "x",
			replyErr:  temporal.NewNonRetryableApplicationError("403 not_member: no", "not_member", nil),
			wantEnds:  "403 not_member: no",
			wantPosts: 1,
		},
		{
			name:      "error - a reply that fails posts once and ends the Operant",
			text:      "x",
			replyErr:  errors.New("connection reset"),
			wantEnds:  "connection reset",
			wantPosts: 1,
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
				data, ok := tt.artifacts[in.GetPath()]
				if !ok {
					return nil, temporal.NewNonRetryableApplicationError("no such file", "NotFound", nil)
				}
				return &sandboxv1.GetFileResult{Data: []byte(data)}, nil
			})
			paths := []string{}
			for p := range tt.artifacts {
				paths = append(paths, p)
			}
			if tt.missing != "" {
				paths = append(paths, tt.missing)
			}
			result := &operant.Result[*mcv1.AnalysisMessageReplyRequest]{Output: &mcv1.AnalysisMessageReplyRequest{TopicId: "other", Text: tt.text}, Artifacts: paths}

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return afterAnswer(ctx, conversation, result, sandbox) })
			err := env.GetWorkflowError()

			require.Len(t, posted, tt.wantPosts)
			var app *temporal.ApplicationError
			switch {
			case tt.wantFeedback != "":
				require.ErrorAs(t, err, &app)
				require.Equal(t, "FindingsRefused", app.Type())
				require.Contains(t, app.Message(), tt.wantFeedback)
			case tt.wantEnds != "":
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantEnds)
				if errors.As(err, &app) {
					require.NotEqual(t, "FindingsRefused", app.Type())
				}
			default:
				require.NoError(t, err)
				require.Equal(t, "topic:bcg", posted[0].GetTopicId())
				require.Equal(t, "analysisspec:bcg", posted[0].GetAnalysisSpecId())
				require.Equal(t, tt.wantText, posted[0].GetText())
			}
		})
	}
}
