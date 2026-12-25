package runchat

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/analysis"
)

const callModel = "agent.v1.CallModel"

// key is the session's: one run, one member.
var key = &mcv1.RunChatMessageListRequest{TopicId: "topic:bcg", RunId: "run:1", UserId: "user:a"}

// signalAfter is the signal for the messages after seq.
func signalAfter(seq uint32) *mcv1.RunChatMessageListRequest {
	return &mcv1.RunChatMessageListRequest{TopicId: key.GetTopicId(), RunId: key.GetRunId(), UserId: key.GetUserId(), After: seq}
}

func member(seq uint32, text string) *mcv1.RunChatMessage {
	return &mcv1.RunChatMessage{Seq: seq, Role: mcv1.AnalysisChatMessage_Member, UserId: key.GetUserId(), Text: text}
}

// chat is the conversation's fake: ListMessages over messages, failing the
// read it numbers in failList, from 1, and every Reply with replyErr.
type chat struct {
	t        *testing.T
	messages []*mcv1.RunChatMessage
	failList int
	lists    int
	replyErr error
	notes    []string
}

func (c *chat) register(env *testsuite.TestWorkflowEnvironment) {
	register(env, ListMessagesName, func(_ context.Context, in *mcv1.RunChatMessageListRequest) (*mcv1.RunChatMessageList, error) {
		require.Equal(c.t, key.GetUserId(), in.GetUserId())
		require.Equal(c.t, key.GetRunId(), in.GetRunId())
		if c.lists++; c.lists == c.failList {
			return nil, temporal.NewNonRetryableApplicationError("503 unavailable: down", "unavailable", nil)
		}
		out := &mcv1.RunChatMessageList{}
		for _, m := range c.messages {
			if m.GetSeq() > in.GetAfter() {
				out.Items = append(out.Items, m)
			}
		}
		return out, nil
	})
	register(env, ReplyName, func(_ context.Context, in *mcv1.RunChatMessageReplyRequest) (*mcv1.RunChatMessage, error) {
		require.Equal(c.t, key.GetUserId(), in.GetUserId())
		c.notes = append(c.notes, fmt.Sprint(in.GetInReplyTo(), ":", in.GetText()))
		return &mcv1.RunChatMessage{}, c.replyErr
	})
}

// answerer registers a stand-in AnswerRun that records each message it is
// handed as <its id's suffix>:<from>:<text>, and fails on its first with
// failErr when set, through a CallModel that fails with it.
func answerer(t *testing.T, env *testsuite.TestWorkflowEnvironment, failErr error, handed *[]string) {
	register(env, callModel, func(context.Context) error { return failErr })
	started := 0
	env.RegisterWorkflowWithOptions(func(ctx workflow.Context, charter *mcv1.RunChatMessageListRequest) error {
		require.True(t, proto.Equal(conversation(key), charter), "charter %v", charter)
		started++
		fail := failErr != nil && started == 1
		id := workflow.GetInfo(ctx).WorkflowExecution.ID
		id = id[len(id)-len("answer-2"):]
		ch := workflow.GetSignalChannel(ctx, operant.MessageSignalName)
		for {
			var in *operantv1.MessageInput
			sel := workflow.NewSelector(ctx)
			sel.AddReceive(ch, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, &in) })
			sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
			sel.Select(ctx)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			*handed = append(*handed, id+":"+in.GetFrom()+":"+in.GetText())
			if fail {
				opts := workflow.ActivityOptions{StartToCloseTimeout: time.Minute}
				return workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, opts), callModel).Get(ctx, nil)
			}
		}
	}, workflow.RegisterOptions{Name: AnswerName})
}

func TestConverse(t *testing.T) {
	leaseTimeout := temporal.NewNonRetryableApplicationError("sandbox lease timed out", "SandboxLeaseTimeout", nil)
	about := "\n\n[about] {\"rowId\":\"arm-1\",\"field\":\"n_events\"}"
	tests := []struct {
		name string
		// failErr ends the first answerer on its first message.
		failErr    error
		replyErr   error
		failList   int
		wantHanded []string
		wantNotes  []string
	}{
		{
			name:       "success - one answerer is handed each new member message, once, in order, with the cell it is about",
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy 4?" + about, "answer-2:user:a:[seq] 4\n\nand 9?", "answer-2:user:a:[seq] 5\n\nthanks"},
		},
		{
			name:       "error - an answerer that ends is noted, and the next message starts another",
			failErr:    leaseTimeout,
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy 4?" + about, "answer-4:user:a:[seq] 4\n\nand 9?", "answer-4:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"2:" + analysis.Note},
		},
		{
			name:       "error - an answerer the model refused is noted as declined",
			failErr:    temporal.NewNonRetryableApplicationError("model refused: x", "Refusal", nil, agent.Refusal{Category: "cyber"}),
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy 4?" + about, "answer-4:user:a:[seq] 4\n\nand 9?", "answer-4:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"2:" + analysis.RefusedNote},
		},
		{
			name:       "error - an answerer stopped by a spent budget posts the spent note",
			failErr:    temporal.NewNonRetryableApplicationError("spend limit reached", "SpendLimit", nil),
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy 4?" + about, "answer-4:user:a:[seq] 4\n\nand 9?", "answer-4:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"2:" + analysis.SpentNote},
		},
		{
			name:       "error - a note that is refused is logged, and the session goes on",
			failErr:    leaseTimeout,
			replyErr:   temporal.NewNonRetryableApplicationError("409 already_exists: no", "already_exists", nil),
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy 4?" + about, "answer-4:user:a:[seq] 4\n\nand 9?", "answer-4:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"2:" + analysis.Note},
		},
		{
			name:       "error - a conversation not read is noted as the answer to the first message signalled",
			failList:   1,
			wantHanded: []string{"answer-4:user:a:[seq] 4\n\nand 9?", "answer-4:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"2:" + analysis.Note},
		},
		{
			name:       "error - a re-signal not read is noted past the message already handed",
			failList:   3,
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy 4?" + about, "answer-2:user:a:[seq] 4\n\nand 9?", "answer-2:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"5:" + analysis.Note},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			c := &chat{t: t, messages: []*mcv1.RunChatMessage{member(1, "before")}, failList: tt.failList, replyErr: tt.replyErr}
			c.register(env)
			var handed []string
			answerer(t, env, tt.failErr, &handed)
			env.RegisterWorkflowWithOptions(Converse, workflow.RegisterOptions{Name: ConverseName})
			post := func(at time.Duration, m ...*mcv1.RunChatMessage) {
				env.RegisterDelayedCallback(func() {
					seq := c.messages[len(c.messages)-1].GetSeq()
					c.messages = append(c.messages, m...)
					env.SignalWorkflow(MessageSignalName, signalAfter(seq))
				}, at)
			}
			asked := member(2, "why 4?")
			asked.About = &mcv1.AnalysisCell{RowId: "arm-1", Field: "n_events"}
			post(time.Minute, asked)
			// An agent's reply is never handed on; a message signalled
			// twice, as the service re-signals one with no reply, is handed
			// once.
			post(2*time.Minute, &mcv1.RunChatMessage{Seq: 3, Role: mcv1.AnalysisChatMessage_Agent, Text: "because", InReplyTo: 2}, member(4, "and 9?"))
			env.RegisterDelayedCallback(func() { env.SignalWorkflow(MessageSignalName, signalAfter(3)) }, 3*time.Minute)
			post(4*time.Minute, member(5, "thanks"))
			env.RegisterDelayedCallback(env.CancelWorkflow, 5*time.Minute)

			env.ExecuteWorkflow(ConverseName, key)

			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, tt.wantHanded, handed)
			require.Equal(t, tt.wantNotes, c.notes)
		})
	}
}

func TestConverse_ContinuesAsNew(t *testing.T) {
	tests := []struct {
		name string
		// replyAfter is how long past the last signal the answerer replies;
		// 0 never.
		replyAfter time.Duration
		wantNotes  []string
	}{
		{name: "success - once the answerer replies", replyAfter: 3*replyPoll + time.Second},
		{name: "error - past replyWait with no reply, the cancelled answer is noted", wantNotes: []string{fmt.Sprint(signalsPerRun, ":", analysis.Note)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			c := &chat{t: t}
			c.register(env)
			env.RegisterWorkflowWithOptions(func(ctx workflow.Context, _ *mcv1.RunChatMessageListRequest) error {
				return workflow.Await(ctx, func() bool { return false })
			}, workflow.RegisterOptions{Name: AnswerName})
			env.RegisterWorkflowWithOptions(Converse, workflow.RegisterOptions{Name: ConverseName})
			for i := range signalsPerRun {
				seq := uint32(i + 1)
				env.RegisterDelayedCallback(func() {
					c.messages = append(c.messages, member(seq, "q"))
					env.SignalWorkflow(MessageSignalName, signalAfter(seq-1))
				}, time.Duration(i+1)*time.Second)
			}
			if tt.replyAfter > 0 {
				env.RegisterDelayedCallback(func() {
					c.messages = append(c.messages, &mcv1.RunChatMessage{Seq: signalsPerRun + 1, Role: mcv1.AnalysisChatMessage_Agent, Text: "a", InReplyTo: signalsPerRun})
				}, time.Duration(signalsPerRun)*time.Second+tt.replyAfter)
			}

			env.ExecuteWorkflow(ConverseName, key)

			var next *workflow.ContinueAsNewError
			require.ErrorAs(t, env.GetWorkflowError(), &next)
			require.Equal(t, ConverseName, next.WorkflowType.Name)
			var in *mcv1.RunChatMessageListRequest
			require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(next.Input, &in))
			require.True(t, proto.Equal(signalAfter(signalsPerRun), in), "continued as %v", in)
			require.Equal(t, tt.wantNotes, c.notes)
		})
	}
}

func TestConverse_ContinuedRunAnswersWhatArrivedAsItContinued(t *testing.T) {
	tests := []struct {
		name       string
		failList   int
		wantHanded []string
	}{
		{name: "success - a message after seen is handed on at once", wantHanded: []string{"answer-6:user:a:[seq] 6\n\nwhile you continued"}},
		{name: "error - a catch-up read that fails is logged, and nothing is posted", failList: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			// Seq 5 was handed on by the last run; 6 arrived as it continued.
			c := &chat{t: t, messages: []*mcv1.RunChatMessage{member(5, "handed"), member(6, "while you continued")}, failList: tt.failList}
			c.register(env)
			var handed []string
			answerer(t, env, nil, &handed)
			env.RegisterWorkflowWithOptions(Converse, workflow.RegisterOptions{Name: ConverseName})
			env.RegisterDelayedCallback(env.CancelWorkflow, time.Minute)

			env.ExecuteWorkflow(ConverseName, signalAfter(5))

			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, tt.wantHanded, handed)
			require.Empty(t, c.notes)
		})
	}
}

func TestConverse_EndsWhenIdle(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	c := &chat{t: t, messages: []*mcv1.RunChatMessage{member(1, "hello")}}
	c.register(env)
	var handed []string
	answerer(t, env, nil, &handed)
	env.RegisterWorkflowWithOptions(Converse, workflow.RegisterOptions{Name: ConverseName})
	env.RegisterDelayedCallback(func() { env.SignalWorkflow(MessageSignalName, signalAfter(0)) }, time.Minute)

	env.ExecuteWorkflow(ConverseName, key)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []string{"answer-1:user:a:[seq] 1\n\nhello"}, handed)
	require.Empty(t, c.notes)
}

func register(env *testsuite.TestWorkflowEnvironment, name string, fn any) {
	env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name})
}
