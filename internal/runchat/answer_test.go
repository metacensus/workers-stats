package runchat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/workers/config"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/workers-stats/internal/analysis"
)

var sandbox = &sandboxv1.Handle{SandboxId: "sb-1", TaskQueue: "sandbox-sb-1"}

// held is the run's approved revision 2: paper-b removed by a member.
func held() *mcv1.ApprovedRun {
	return &mcv1.ApprovedRun{TopicId: key.GetTopicId(), RunId: key.GetRunId(), Revision: 2, Removed: []*mcv1.ApprovedRun_Removal{{
		PaperId: "paper-b", Why: "its arms are mislabelled",
		Acts: []*mcv1.Provenance{{Producer: &mcv1.Producer{UserId: "user:b"}, Act: mcv1.Provenance_Confirmed}},
	}}}
}

func TestPrepare(t *testing.T) {
	const kib = 1 << 10
	tests := []struct {
		name string
		// sizes are the results' staged bytes, whole; the fake ReadResult
		// answers a head of limit bytes, or nil under 10 KiB.
		sizes      []int
		wantRead   []string
		wantLimits []int
		wantPut    []string
		wantBytes  []int
	}{
		{
			name:       "success - every result within the budget is staged, its id as one path segment",
			sizes:      []int{10, 20},
			wantRead:   []string{"result:0", "result/1"},
			wantLimits: []int{resultsBudget, resultsBudget - 10},
			wantPut:    []string{"results/result:0.json", "results/result%2F1.json"},
			wantBytes:  []int{10, 20},
		},
		{
			name:       "success - results past the budget are left out, the last one staged a head of its rows",
			sizes:      []int{150 * kib, 150 * kib, 150 * kib, 150 * kib, 150 * kib},
			wantRead:   []string{"result:0", "result/1", "result:2"},
			wantLimits: []int{resultsBudget, resultsBudget - 150*kib, resultsBudget - 300*kib},
			wantPut:    []string{"results/result:0.json", "results/result%2F1.json", "results/result:2.json"},
			wantBytes:  []int{150 * kib, 150 * kib, resultsBudget - 300*kib},
		},
		{
			name:       "success - a result of which not one row fits is skipped, and a smaller one after it staged",
			sizes:      []int{380 * kib, 150 * kib, 1},
			wantRead:   []string{"result:0", "result/1", "result:2"},
			wantLimits: []int{resultsBudget, resultsBudget - 380*kib, resultsBudget - 380*kib},
			wantPut:    []string{"results/result:0.json", "results/result:2.json"},
			wantBytes:  []int{380 * kib, 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			register(env, ReadRunName, func(_ context.Context, in *mcv1.RunGetRequest) (*mcv1.Run, error) {
				require.Equal(t, key.GetRunId(), in.GetRunId())
				return &mcv1.Run{Id: in.GetRunId(), Name: "r1"}, nil
			})
			// Ids alternate between : and /, which a path segment escapes.
			ids := map[string]int{}
			list := &mcv1.ResultList{}
			for i := range tt.sizes {
				id := fmt.Sprint("result:", i)
				if i%2 == 1 {
					id = fmt.Sprint("result/", i)
				}
				ids[id] = i
				list.Items = append(list.Items, &mcv1.ResultSummary{Id: id, PaperId: fmt.Sprint("paper-", i)})
			}
			register(env, ListResultsName, func(context.Context, *mcv1.ResultListRequest) (*mcv1.ResultList, error) { return list, nil })
			var read []string
			var limits []int
			register(env, ReadResultName, func(_ context.Context, in *mcv1.ResultGetRequest, limit int) ([]byte, error) {
				read, limits = append(read, in.GetResultId()), append(limits, limit)
				size := min(tt.sizes[ids[in.GetResultId()]], limit)
				if size < 10*kib && size < tt.sizes[ids[in.GetResultId()]] {
					return nil, nil
				}
				return bytes.Repeat([]byte("x"), size), nil
			})
			register(env, ReadApprovedName, func(_ context.Context, in *mcv1.ApprovedRunGetRequest) (*mcv1.ApprovedRun, error) {
				require.Zero(t, in.GetRevision())
				return held(), nil
			})
			register(env, ReadTranscriptName, func(_ context.Context, in *mcv1.RunChatMessageListRequest) ([]byte, error) {
				require.True(t, proto.Equal(conversation(key), in), "read %v", in)
				return []byte("transcript"), nil
			})
			var put []string
			staged := map[string][]byte{}
			register(env, sandboxv1.PutFileActivityName, func(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
				put = append(put, in.GetPath())
				staged[in.GetPath()] = in.GetData()
				return &sandboxv1.PutFileResult{}, nil
			})

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return prepare(ctx, key, sandbox) })

			require.NoError(t, env.GetWorkflowError())
			require.Equal(t, tt.wantRead, read)
			require.Equal(t, tt.wantLimits, limits)
			require.Equal(t, append([]string{RunFile, ResultsFile, ApprovedFile, MessagesFile}, tt.wantPut...), put)
			var sizes []int
			total := 0
			for _, p := range tt.wantPut {
				sizes = append(sizes, len(staged[p]))
				total += len(staged[p])
			}
			require.Equal(t, tt.wantBytes, sizes)
			require.LessOrEqual(t, total, resultsBudget)
			require.Equal(t, "transcript", string(staged[MessagesFile]))
			summary := &mcv1.ResultList{}
			require.NoError(t, protojson.Unmarshal(staged[ResultsFile], summary))
			require.Len(t, summary.GetItems(), len(tt.sizes))
			approved := &mcv1.ApprovedRun{}
			require.NoError(t, protojson.Unmarshal(staged[ApprovedFile], approved))
			require.True(t, proto.Equal(held(), approved))
		})
	}
}

func TestAfter(t *testing.T) {
	cites := []*mcv1.AnalysisCell{{RowId: "arm-1", Field: "n_events"}}
	// The conversation: seq 1 answered, seq 3 not.
	listed := []*mcv1.RunChatMessage{
		member(1, "why?"), {Seq: 2, Role: mcv1.AnalysisChatMessage_Agent, InReplyTo: 1}, member(3, "and paper-a?"),
	}
	removal := func(paper, why string) *mcv1.ApprovedRun_Removal {
		return &mcv1.ApprovedRun_Removal{PaperId: paper, Why: why}
	}
	tests := []struct {
		name     string
		reply    *mcv1.RunChatMessageReplyRequest
		listErr  error
		replyErr error
		// latest is the approved revision read after the post, when set.
		latest    uint32
		wantPosts int
		// wantFeedback is in the feedback; wantEnds in the error that ends
		// the Operant; neither, the reply posts.
		wantFeedback string
		wantEnds     string
		// wantRemoved is the posted proposal's removals' papers, and wantActs
		// each one's acts' producers' user ids.
		wantRemoved []string
		wantActs    [][]string
	}{
		{name: "error - a reply with no text is feedback", reply: &mcv1.RunChatMessageReplyRequest{Text: " ", Cites: cites, InReplyTo: 3}, wantFeedback: "the reply has no text"},
		{name: "error - a reply with no cites is feedback", reply: &mcv1.RunChatMessageReplyRequest{Text: "x", InReplyTo: 3}, wantFeedback: "the reply cites no value"},
		{name: "error - an unset inReplyTo is feedback", reply: &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites}, wantFeedback: "inReplyTo is unset"},
		{name: "error - an inReplyTo already answered is feedback", reply: &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 1}, wantFeedback: "message 1 already has a reply"},
		{name: "error - an inReplyTo naming the agent's message is feedback", reply: &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 2}, wantFeedback: "inReplyTo 2 names no member message"},
		{name: "success - a reply posts to the charter's member", reply: &mcv1.RunChatMessageReplyRequest{UserId: "user:z", Text: "x", Cites: cites, InReplyTo: 3}, wantPosts: 1},
		{
			name: "success - a proposal restates the held removal as held and records a new one as the agent's",
			reply: &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3, Proposal: &mcv1.RunChatMessage_Proposal{
				BaseRevision: 2, Removed: []*mcv1.ApprovedRun_Removal{removal("paper-b", "reworded"), removal("paper-a", "its totals disagree")},
			}},
			wantPosts: 1, wantRemoved: []string{"paper-b", "paper-a"}, wantActs: [][]string{{"user:b"}, {key.GetUserId()}},
		},
		{
			name: "error - a proposal on an earlier revision is feedback naming the latest's removals",
			reply: &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3, Proposal: &mcv1.RunChatMessage_Proposal{
				BaseRevision: 1, Removed: []*mcv1.ApprovedRun_Removal{removal("paper-a", "w")},
			}},
			wantFeedback: `latest approved revision is 2, whose removals are {"removed":[{"paperId":"paper-b"`,
		},
		{
			name: "error - a proposal that leaves out a held removal is feedback",
			reply: &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3, Proposal: &mcv1.RunChatMessage_Proposal{
				BaseRevision: 2, Removed: []*mcv1.ApprovedRun_Removal{removal("paper-a", "w")},
			}},
			wantFeedback: "leaves out the removal of paper-b that revision 2 holds",
		},
		{
			name:     "error - a conversation not read ends the Operant",
			reply:    &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3},
			listErr:  errors.New("connection reset"),
			wantEnds: "connection reset",
		},
		{
			name:         "error - a 400 message_invalid is feedback",
			reply:        &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3},
			replyErr:     temporal.NewNonRetryableApplicationError("400 message_invalid: a cell cited twice", "message_invalid", nil),
			wantPosts:    1,
			wantFeedback: "400 message_invalid: a cell cited twice",
		},
		{
			name:         "error - a 409 stale_revision is feedback",
			reply:        &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3},
			replyErr:     temporal.NewNonRetryableApplicationError("409 stale_revision: base 2", "stale_revision", nil),
			wantPosts:    1,
			wantFeedback: "409 stale_revision: base 2",
		},
		{
			name: "error - a proposal's 409 stale_revision is feedback naming the latest's removals",
			reply: &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3, Proposal: &mcv1.RunChatMessage_Proposal{
				BaseRevision: 2, Removed: []*mcv1.ApprovedRun_Removal{removal("paper-b", "w")},
			}},
			replyErr:     temporal.NewNonRetryableApplicationError("409 stale_revision: base 2", "stale_revision", nil),
			latest:       3,
			wantPosts:    1,
			wantFeedback: `latest approved revision is 3, whose removals are {"removed":[{"paperId":"paper-b"`,
		},
		{
			name:         "error - a 422 invalid_content is feedback",
			reply:        &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3},
			replyErr:     temporal.NewNonRetryableApplicationError("422 invalid_content: no such cell", "invalid_content", nil),
			wantPosts:    1,
			wantFeedback: "422 invalid_content: no such cell",
		},
		{
			name:      "success - a 409 already_exists is logged and the reply dropped",
			reply:     &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3},
			replyErr:  temporal.NewNonRetryableApplicationError("409 already_exists: replied", "already_exists", nil),
			wantPosts: 1,
		},
		{
			name:      "error - a 403 ends the Operant",
			reply:     &mcv1.RunChatMessageReplyRequest{Text: "x", Cites: cites, InReplyTo: 3},
			replyErr:  temporal.NewNonRetryableApplicationError("403 not_runner: no", "not_runner", nil),
			wantPosts: 1,
			wantEnds:  "403 not_runner: no",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			register(env, ListMessagesName, func(_ context.Context, in *mcv1.RunChatMessageListRequest) (*mcv1.RunChatMessageList, error) {
				require.Equal(t, tt.reply.GetInReplyTo()-1, in.GetAfter())
				out := &mcv1.RunChatMessageList{}
				for _, m := range listed {
					if m.GetSeq() > in.GetAfter() {
						out.Items = append(out.Items, m)
					}
				}
				return out, tt.listErr
			})
			var posted []*mcv1.RunChatMessageReplyRequest
			register(env, ReadApprovedName, func(context.Context, *mcv1.ApprovedRunGetRequest) (*mcv1.ApprovedRun, error) {
				approved := held()
				if posted != nil && tt.latest != 0 {
					approved.Revision = tt.latest
				}
				return approved, nil
			})
			register(env, ReplyName, func(_ context.Context, in *mcv1.RunChatMessageReplyRequest) (*mcv1.RunChatMessage, error) {
				posted = append(posted, in)
				return &mcv1.RunChatMessage{}, tt.replyErr
			})
			result := &operant.Result[*mcv1.RunChatMessageReplyRequest]{Output: tt.reply}

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return after(ctx, key, result, sandbox) })
			err := env.GetWorkflowError()

			require.Len(t, posted, tt.wantPosts)
			var app *temporal.ApplicationError
			switch {
			case tt.wantFeedback != "":
				require.ErrorAs(t, err, &app)
				require.True(t, app.NonRetryable())
				require.Contains(t, app.Message(), tt.wantFeedback)
			case tt.wantEnds != "":
				require.ErrorContains(t, err, tt.wantEnds)
				require.False(t, errors.As(err, &app) && app.NonRetryable(), "ends as feedback: %v", err)
			default:
				require.NoError(t, err)
				p := posted[0]
				require.Equal(t, []string{key.GetTopicId(), key.GetRunId(), key.GetUserId()}, []string{p.GetTopicId(), p.GetRunId(), p.GetUserId()})
				var papers []string
				var acts [][]string
				for _, r := range p.GetProposal().GetRemoved() {
					papers = append(papers, r.GetPaperId())
					var by []string
					for _, a := range r.GetActs() {
						by = append(by, a.GetProducer().GetUserId())
					}
					acts = append(acts, by)
				}
				require.Equal(t, tt.wantRemoved, papers)
				require.Equal(t, tt.wantActs, acts)
				if tt.wantRemoved != nil {
					require.True(t, proto.Equal(held().GetRemoved()[0], p.GetProposal().GetRemoved()[0]), "restated %v", p.GetProposal().GetRemoved()[0])
					made := p.GetProposal().GetRemoved()[1].GetActs()[0]
					require.Equal(t, mcv1.Provenance_Produced, made.GetAct())
					require.Equal(t, model, made.GetProducer().GetModel().GetName())
					require.Empty(t, made.GetProducer().GetRunId())
				}
			}
		})
	}
}

func TestAnswerer_Registers(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	operant.Register(env, &config.Config{}, Answerer())
	require.Equal(t, analysis.PythonSandbox, Answerer().Agent.Sandbox)
	require.Equal(t, agent.Job{Type: AnswerJob}, Answerer().Agent.Job)
	require.Equal(t, []string{analysis.PinnedProvider, analysis.PinnedModel}, []string{Answerer().Agent.Provider, Answerer().Agent.Model}, "a removal names the model the run is pinned to")
	require.NotContains(t, answerPrompt, "{{")
}

func TestReplyInvalid_Codes(t *testing.T) {
	for _, code := range replyInvalid {
		t.Run("success - "+string(code)+" is a library-api code", func(t *testing.T) {
			if _, ok := routes.Codes[code]; !ok {
				t.Errorf("replyInvalid holds %q, which is no key of routes.Codes", code)
			}
		})
	}
}
