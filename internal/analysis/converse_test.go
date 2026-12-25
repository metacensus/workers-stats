package analysis

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"

	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

func TestConverse(t *testing.T) {
	const callModel = "agent.v1.CallModel"
	leaseTimeout := temporal.NewNonRetryableApplicationError("sandbox lease timed out", "SandboxLeaseTimeout", nil)
	spec := &mcv1.AnalysisChatMessageListRequest{TopicId: "topic:bcg", AnalysisSpecId: "analysisspec:bcg"}
	tests := []struct {
		name string
		// failErr ends the first answerer on its first message, through a
		// CallModel that fails with it.
		failErr error
		// replyErr fails every reply the session posts.
		replyErr   error
		wantHanded []string
		wantNotes  []string
	}{
		{
			name:       "success - one answerer is handed each new member message, once, in order",
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy RR?", "answer-2:user:b:[seq] 4\n\nand OR?", "answer-2:user:a:[seq] 5\n\nthanks"},
		},
		{
			name:       "error - an answerer that ends is noted, and the next message starts another",
			failErr:    leaseTimeout,
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy RR?", "answer-4:user:b:[seq] 4\n\nand OR?", "answer-4:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"2:" + Note},
		},
		{
			name:       "error - an answerer the model refused is noted as declined",
			failErr:    temporal.NewNonRetryableApplicationError("model refused: x", "Refusal", nil, agent.Refusal{Category: "cyber"}),
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy RR?", "answer-4:user:b:[seq] 4\n\nand OR?", "answer-4:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"2:" + RefusedNote},
		},
		{
			name:       "error - an answerer stopped by a spent budget posts the spent note",
			failErr:    temporal.NewNonRetryableApplicationError("spend limit reached", "SpendLimit", nil),
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy RR?", "answer-4:user:b:[seq] 4\n\nand OR?", "answer-4:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"2:" + SpentNote},
		},
		{
			name:       "error - a note that is refused is logged, and the session goes on",
			failErr:    leaseTimeout,
			replyErr:   temporal.NewNonRetryableApplicationError("403 not_member: no", "not_member", nil),
			wantHanded: []string{"answer-2:user:a:[seq] 2\n\nwhy RR?", "answer-4:user:b:[seq] 4\n\nand OR?", "answer-4:user:a:[seq] 5\n\nthanks"},
			wantNotes:  []string{"2:" + Note},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			// The conversation: seq 1 an earlier member message, then the
			// agent's, then new member messages each signalled.
			messages := []*mcv1.AnalysisChatMessage{
				{Seq: 1, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:a", Text: "before"},
			}
			var handed, notes []string
			register(env, ListMessagesName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				require.Equal(t, spec.GetAnalysisSpecId(), in.GetAnalysisSpecId())
				out := &mcv1.AnalysisChatMessageList{}
				for _, m := range messages {
					if m.GetSeq() > in.GetAfter() {
						out.Items = append(out.Items, m)
					}
				}
				return out, nil
			})
			register(env, ReplyName, func(_ context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
				notes = append(notes, fmt.Sprint(in.GetInReplyTo(), ":", in.GetText()))
				return &mcv1.AnalysisChatMessage{}, tt.replyErr
			})
			register(env, callModel, func(context.Context) error { return tt.failErr })
			started := 0
			env.RegisterWorkflowWithOptions(func(ctx workflow.Context, charter *mcv1.AnalysisChatMessageListRequest) error {
				require.Equal(t, spec.GetAnalysisSpecId(), charter.GetAnalysisSpecId())
				started++
				fail := tt.failErr != nil && started == 1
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
					handed = append(handed, id+":"+in.GetFrom()+":"+in.GetText())
					if fail {
						opts := workflow.ActivityOptions{StartToCloseTimeout: time.Minute}
						return workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, opts), callModel).Get(ctx, nil)
					}
				}
			}, workflow.RegisterOptions{Name: AnswerPythonName})
			Conversation{Name: ConversePythonName, Answerer: AnswerPythonName}.Register(env)

			post := func(at time.Duration, m ...*mcv1.AnalysisChatMessage) {
				env.RegisterDelayedCallback(func() {
					after := messages[len(messages)-1].GetSeq()
					messages = append(messages, m...)
					env.SignalWorkflow(MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetAnalysisSpecId(), After: after})
				}, at)
			}
			post(time.Minute, &mcv1.AnalysisChatMessage{Seq: 2, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:a", Text: "why RR?"})
			// An agent's reply is never handed on; a message signalled
			// twice is handed once.
			post(2*time.Minute, &mcv1.AnalysisChatMessage{Seq: 3, Role: mcv1.AnalysisChatMessage_Agent, Text: "because"},
				&mcv1.AnalysisChatMessage{Seq: 4, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:b", Text: "and OR?"})
			env.RegisterDelayedCallback(func() {
				env.SignalWorkflow(MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetAnalysisSpecId(), After: 3})
			}, 3*time.Minute)
			post(4*time.Minute, &mcv1.AnalysisChatMessage{Seq: 5, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:a", Text: "thanks"})
			env.RegisterDelayedCallback(env.CancelWorkflow, 5*time.Minute)

			env.ExecuteWorkflow(ConversePythonName, spec)

			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, tt.wantHanded, handed)
			require.Equal(t, tt.wantNotes, notes)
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
		{name: "error - past replyWait with no reply, the cancelled answer is noted", wantNotes: []string{Note}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			spec := &mcv1.AnalysisChatMessageListRequest{TopicId: "topic:bcg", AnalysisSpecId: "analysisspec:bcg"}
			var messages []*mcv1.AnalysisChatMessage
			var notes []string
			register(env, ListMessagesName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				out := &mcv1.AnalysisChatMessageList{}
				for _, m := range messages {
					if m.GetSeq() > in.GetAfter() {
						out.Items = append(out.Items, m)
					}
				}
				return out, nil
			})
			register(env, ReplyName, func(_ context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
				notes = append(notes, in.GetText())
				return &mcv1.AnalysisChatMessage{}, nil
			})
			env.RegisterWorkflowWithOptions(func(ctx workflow.Context, _ *mcv1.AnalysisChatMessageListRequest) error {
				return workflow.Await(ctx, func() bool { return false })
			}, workflow.RegisterOptions{Name: AnswerPythonName})
			Conversation{Name: ConversePythonName, Answerer: AnswerPythonName}.Register(env)
			for i := range signalsPerRun {
				seq := uint32(i + 1)
				env.RegisterDelayedCallback(func() {
					messages = append(messages, &mcv1.AnalysisChatMessage{Seq: seq, Role: mcv1.AnalysisChatMessage_Member, Text: "q"})
					env.SignalWorkflow(MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetAnalysisSpecId(), After: seq - 1})
				}, time.Duration(i+1)*time.Second)
			}
			if tt.replyAfter > 0 {
				env.RegisterDelayedCallback(func() {
					messages = append(messages, &mcv1.AnalysisChatMessage{Seq: signalsPerRun + 1, Role: mcv1.AnalysisChatMessage_Agent, Text: "a"})
				}, time.Duration(signalsPerRun)*time.Second+tt.replyAfter)
			}

			env.ExecuteWorkflow(ConversePythonName, spec)

			var next *workflow.ContinueAsNewError
			require.ErrorAs(t, env.GetWorkflowError(), &next)
			require.Equal(t, ConversePythonName, next.WorkflowType.Name)
			var in *mcv1.AnalysisChatMessageListRequest
			require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(next.Input, &in))
			require.Equal(t, uint32(signalsPerRun), in.GetAfter())
			require.Equal(t, tt.wantNotes, notes)
		})
	}
}

func TestConverse_ContinuedRunAnswersWhatArrivedAsItContinued(t *testing.T) {
	tests := []struct {
		name string
		// before replays a run from before noteDroppedChange.
		before bool
		// listErr fails the catch-up read.
		listErr    error
		wantHanded []string
	}{
		{name: "success - a message after seen is handed on at once", wantHanded: []string{"answer-6:user:a:[seq] 6\n\nwhile you continued"}},
		{name: "success - a run from before the change waits for a signal", before: true},
		{name: "error - a catch-up read that fails is logged, and nothing is posted", listErr: temporal.NewNonRetryableApplicationError("503 unavailable: down", "unavailable", nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			// Seq 5 was handed on by the last run; 6 arrived as it continued.
			messages := []*mcv1.AnalysisChatMessage{
				{Seq: 5, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:a", Text: "handed"},
				{Seq: 6, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:a", Text: "while you continued"},
			}
			var notes []string
			register(env, ReplyName, func(_ context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
				notes = append(notes, in.GetText())
				return &mcv1.AnalysisChatMessage{}, nil
			})
			register(env, ListMessagesName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				if tt.listErr != nil {
					return nil, tt.listErr
				}
				out := &mcv1.AnalysisChatMessageList{}
				for _, m := range messages {
					if m.GetSeq() > in.GetAfter() {
						out.Items = append(out.Items, m)
					}
				}
				return out, nil
			})
			var handed []string
			env.RegisterWorkflowWithOptions(func(ctx workflow.Context, _ *mcv1.AnalysisChatMessageListRequest) error {
				id := workflow.GetInfo(ctx).WorkflowExecution.ID
				id = id[len(id)-len("answer-6"):]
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
					handed = append(handed, id+":"+in.GetFrom()+":"+in.GetText())
				}
			}, workflow.RegisterOptions{Name: AnswerPythonName})
			Conversation{Name: ConversePythonName, Answerer: AnswerPythonName}.Register(env)
			if tt.before {
				env.OnGetVersion(noteDroppedChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			env.RegisterDelayedCallback(env.CancelWorkflow, time.Minute)

			env.ExecuteWorkflow(ConversePythonName, &mcv1.AnalysisChatMessageListRequest{TopicId: "topic:bcg", AnalysisSpecId: "analysisspec:bcg", After: 5})

			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, tt.wantHanded, handed)
			require.Empty(t, notes)
		})
	}
}

func TestRefusal(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantCategory string
		wantOK       bool
	}{
		{
			name:         "success - a refusal through its activity names its category",
			err:          temporal.NewNonRetryableApplicationError("model refused: x", "Refusal", nil, agent.Refusal{Category: "cyber"}),
			wantCategory: "cyber",
			wantOK:       true,
		},
		{
			name:   "success - a refusal that carries no category is one",
			err:    temporal.NewNonRetryableApplicationError("model refused: x", "Refusal", nil),
			wantOK: true,
		},
		{
			name: "error - another failure is no refusal",
			err:  temporal.NewNonRetryableApplicationError("sandbox lease timed out", "SandboxLeaseTimeout", nil),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			register(env, "agent.v1.CallModel", func(context.Context) error { return tt.err })
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				opts := workflow.ActivityOptions{StartToCloseTimeout: time.Minute}
				return workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, opts), "agent.v1.CallModel").Get(ctx, nil)
			})
			category, ok := refusal(env.GetWorkflowError())
			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, tt.wantCategory, category)
		})
	}
}

func TestConverse_MessageAboutAFinding(t *testing.T) {
	const topic, analysisID = "topic:bcg", "analysis:1"
	spec := &mcv1.AnalysisChatMessageListRequest{TopicId: topic, AnalysisSpecId: "analysisspec:bcg"}
	analysis := &mcv1.Analysis{
		Id:       analysisID,
		Findings: []*mcv1.AnalysisFinding{{PooledEstimate: &mcv1.AnalysisPooledEstimate{Step: "pool", Estimate: "pool/estimate"}}},
		Receipt:  &mcv1.AnalysisReceipt{Values: []*mcv1.AnalysisReceipt_Value{{Ref: "pool/estimate", Value: "1.25"}}},
	}
	about := &mcv1.AnalysisChatMessage_About{AnalysisId: analysisID, Step: "pool"}
	tests := []struct {
		name    string
		about   *mcv1.AnalysisChatMessage_About
		readErr error
		// want is checked as the handed text's prefix and, when contains is
		// set, as what it holds.
		wantText     string
		wantContains []string
		wantRead     int
	}{
		{name: "success - a message about a finding hands on its finding and values", about: about, wantText: "[seq] 1\n\nexplain this", wantContains: []string{`"pool/estimate"`, `"1.25"`}, wantRead: 1},
		{name: "success - a message about nothing hands on its text alone", wantText: "[seq] 1\n\nexplain this"},
		{name: "error - a read that fails hands the text on without the block", about: about, readErr: temporal.NewNonRetryableApplicationError("503 unavailable: down", "unavailable", nil), wantText: "[seq] 1\n\nexplain this", wantRead: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			messages := []*mcv1.AnalysisChatMessage{}
			var handed []string
			reads := 0
			register(env, ListMessagesName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				out := &mcv1.AnalysisChatMessageList{}
				for _, m := range messages {
					if m.GetSeq() > in.GetAfter() {
						out.Items = append(out.Items, m)
					}
				}
				return out, nil
			})
			register(env, ReadAnalysisName, func(_ context.Context, in *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
				reads++
				require.Equal(t, topic, in.GetTopicId())
				require.Equal(t, analysisID, in.GetAnalysisId())
				return analysis, tt.readErr
			})
			register(env, ReplyName, func(context.Context, *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
				return &mcv1.AnalysisChatMessage{}, nil
			})
			env.RegisterWorkflowWithOptions(func(ctx workflow.Context, _ *mcv1.AnalysisChatMessageListRequest) error {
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
					handed = append(handed, in.GetText())
				}
			}, workflow.RegisterOptions{Name: AnswerPythonName})
			Conversation{Name: ConversePythonName, Answerer: AnswerPythonName}.Register(env)
			env.RegisterDelayedCallback(func() {
				messages = append(messages, &mcv1.AnalysisChatMessage{Seq: 1, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:a", Text: "explain this", About: tt.about})
				env.SignalWorkflow(MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: topic, AnalysisSpecId: spec.GetAnalysisSpecId()})
			}, time.Minute)
			env.RegisterDelayedCallback(env.CancelWorkflow, 2*time.Minute)

			env.ExecuteWorkflow(ConversePythonName, spec)

			require.True(t, env.IsWorkflowCompleted())
			require.Len(t, handed, 1)
			require.True(t, strings.HasPrefix(handed[0], tt.wantText))
			if tt.about == nil {
				require.Equal(t, tt.wantText, handed[0])
			} else {
				require.Contains(t, handed[0], `"analysisId":"analysis:1"`)
				require.Contains(t, handed[0], `"step":"pool"`)
			}
			for _, w := range tt.wantContains {
				require.Contains(t, handed[0], w)
			}
			require.Equal(t, tt.wantRead, reads)
		})
	}
}

func TestConverse_MessageAboutACell(t *testing.T) {
	const topic = "topic:bcg"
	spec := &mcv1.AnalysisChatMessageListRequest{TopicId: topic, AnalysisSpecId: "analysisspec:bcg"}
	cell := &mcv1.AnalysisCell{RowId: "a-exp", Field: "n_events"}
	// read is what ReadCell answers: the asked cell and its row.
	read := &mcv1.Result{Id: "result:a", RunId: "run:1", PaperId: "paper-a", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
		{Entity: "arm", Key: "a-exp", ParentKey: "a-study", Cells: []*mcv1.ResultCell{{Field: "n_events", Values: []*mcv1.Value{number("3")}}}},
	}}
	tests := []struct {
		name string
		// before replays a run from before explainCellChange.
		before bool
		// about is what the message is about; empty, the cell alone.
		about             *mcv1.AnalysisChatMessage_About
		readErr           error
		wantContains      []string
		wantNone          []string
		wantReads         int
		wantAnalysisReads int
		wantTextAlone     bool
	}{
		{
			name:         "success - a message about a cell alone hands on that cell and its row",
			wantReads:    1,
			wantContains: []string{`[about] {"cell":{"rowId":"a-exp","field":"n_events"}}`, "[The cell n_events of row a-exp", `"a-exp"`, `"3"`},
		},
		{
			name:         "error - a cell read that fails hands on the about alone",
			readErr:      temporal.NewNonRetryableApplicationError("the spec selects no run, so it holds no cell", "CellNotRead", nil),
			wantContains: []string{`[about] {"cell":{"rowId":"a-exp","field":"n_events"}}`},
			wantNone:     []string{"[The cell"},
			wantReads:    1,
		},
		{name: "success - a run from before the change hands on the text alone", before: true, wantTextAlone: true},
		{
			name:          "success - an about naming a row and no field hands on the text alone",
			about:         &mcv1.AnalysisChatMessage_About{Cell: &mcv1.AnalysisCell{RowId: "a-exp"}},
			wantTextAlone: true,
		},
		{
			name:              "success - an about naming an analysis and a cell takes the finding path",
			about:             &mcv1.AnalysisChatMessage_About{AnalysisId: "analysis:1", Cell: cell},
			wantAnalysisReads: 1,
			wantContains:      []string{`"analysisId":"analysis:1"`},
			wantNone:          []string{"[The cell"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			messages := []*mcv1.AnalysisChatMessage{}
			var handed []string
			reads, analysisReads := 0, 0
			about := tt.about
			if about == nil {
				about = &mcv1.AnalysisChatMessage_About{Cell: cell}
			}
			register(env, ListMessagesName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				out := &mcv1.AnalysisChatMessageList{}
				for _, m := range messages {
					if m.GetSeq() > in.GetAfter() {
						out.Items = append(out.Items, m)
					}
				}
				return out, nil
			})
			register(env, ReadCellName, func(_ context.Context, in *mcv1.AnalysisSpecGetRequest, got *mcv1.AnalysisCell) (*mcv1.Result, error) {
				reads++
				require.Equal(t, topic, in.GetTopicId())
				require.Equal(t, spec.GetAnalysisSpecId(), in.GetAnalysisSpecId())
				require.Equal(t, cell.GetRowId(), got.GetRowId())
				require.Equal(t, cell.GetField(), got.GetField())
				return read, tt.readErr
			})
			register(env, ReadAnalysisName, func(context.Context, *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
				analysisReads++
				return &mcv1.Analysis{}, nil
			})
			register(env, ReplyName, func(context.Context, *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
				return &mcv1.AnalysisChatMessage{}, nil
			})
			env.RegisterWorkflowWithOptions(func(ctx workflow.Context, _ *mcv1.AnalysisChatMessageListRequest) error {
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
					handed = append(handed, in.GetText())
				}
			}, workflow.RegisterOptions{Name: AnswerPythonName})
			Conversation{Name: ConversePythonName, Answerer: AnswerPythonName}.Register(env)
			if tt.before {
				env.OnGetVersion(explainCellChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			env.RegisterDelayedCallback(func() {
				messages = append(messages, &mcv1.AnalysisChatMessage{Seq: 1, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:a", Text: "explain this", About: about})
				env.SignalWorkflow(MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: topic, AnalysisSpecId: spec.GetAnalysisSpecId()})
			}, time.Minute)
			env.RegisterDelayedCallback(env.CancelWorkflow, 2*time.Minute)

			env.ExecuteWorkflow(ConversePythonName, spec)

			require.True(t, env.IsWorkflowCompleted())
			require.Len(t, handed, 1)
			require.True(t, strings.HasPrefix(handed[0], "[seq] 1\n\nexplain this"))
			if tt.wantTextAlone {
				require.Equal(t, "[seq] 1\n\nexplain this", handed[0])
			}
			for _, w := range tt.wantContains {
				require.Contains(t, handed[0], w)
			}
			for _, w := range tt.wantNone {
				require.NotContains(t, handed[0], w)
			}
			require.Equal(t, tt.wantReads, reads)
			require.Equal(t, tt.wantAnalysisReads, analysisReads)
		})
	}
}

func TestConverse_EndsWhenIdle(t *testing.T) {
	member := func(seq uint32, text string) *mcv1.AnalysisChatMessage {
		return &mcv1.AnalysisChatMessage{Seq: seq, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:a", Text: text}
	}
	tests := []struct {
		name string
		// before replays a run from before idleEndChange.
		before bool
		// earlier is the conversation the run starts over.
		earlier []*mcv1.AnalysisChatMessage
		// posts are the signalled messages, each at its time.
		posts []struct {
			at time.Duration
			m  *mcv1.AnalysisChatMessage
		}
		// cancelAt cancels the run.
		cancelAt   time.Duration
		wantHanded []string
		// wantEndAt is when the run completes by itself; 0 means it is
		// cancelled at cancelAt instead.
		wantEndAt     time.Duration
		wantCancelled int
	}{
		{
			name: "success - a session idle for idleEnd completes, posts nothing, and cancels its answerer",
			posts: []struct {
				at time.Duration
				m  *mcv1.AnalysisChatMessage
			}{{time.Minute, member(1, "why RR?")}},
			cancelAt:      3 * idleEnd,
			wantHanded:    []string{"answer-1:[seq] 1\n\nwhy RR?"},
			wantEndAt:     time.Minute + idleEnd,
			wantCancelled: 1,
		},
		{
			name: "success - a message just before the end starts the period again",
			posts: []struct {
				at time.Duration
				m  *mcv1.AnalysisChatMessage
			}{{time.Minute, member(1, "why RR?")}, {time.Minute + idleEnd - time.Second, member(2, "and OR?")}},
			cancelAt:      4 * idleEnd,
			wantHanded:    []string{"answer-1:[seq] 1\n\nwhy RR?", "answer-1:[seq] 2\n\nand OR?"},
			wantEndAt:     time.Minute + 2*idleEnd - time.Second,
			wantCancelled: 1,
		},
		{
			name:    "success - the next message after an end starts a fresh answerer",
			earlier: []*mcv1.AnalysisChatMessage{member(1, "before"), {Seq: 2, Role: mcv1.AnalysisChatMessage_Agent, Text: "because"}},
			posts: []struct {
				at time.Duration
				m  *mcv1.AnalysisChatMessage
			}{{time.Minute, member(3, "and OR?")}},
			cancelAt:      3 * idleEnd,
			wantHanded:    []string{"answer-3:[seq] 3\n\nand OR?"},
			wantEndAt:     time.Minute + idleEnd,
			wantCancelled: 1,
		},
		{
			name:   "success - a run from before the change does not end when idle",
			before: true,
			posts: []struct {
				at time.Duration
				m  *mcv1.AnalysisChatMessage
			}{{time.Minute, member(1, "why RR?")}},
			cancelAt:      2 * idleEnd,
			wantHanded:    []string{"answer-1:[seq] 1\n\nwhy RR?"},
			wantCancelled: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			spec := &mcv1.AnalysisChatMessageListRequest{TopicId: "topic:bcg", AnalysisSpecId: "analysisspec:bcg"}
			messages := slices.Clone(tt.earlier)
			var handed, notes []string
			cancelled := 0
			register(env, ListMessagesName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				out := &mcv1.AnalysisChatMessageList{}
				for _, m := range messages {
					if m.GetSeq() > in.GetAfter() {
						out.Items = append(out.Items, m)
					}
				}
				return out, nil
			})
			register(env, ReplyName, func(_ context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
				notes = append(notes, in.GetText())
				return &mcv1.AnalysisChatMessage{}, nil
			})
			env.RegisterWorkflowWithOptions(func(ctx workflow.Context, _ *mcv1.AnalysisChatMessageListRequest) error {
				id := workflow.GetInfo(ctx).WorkflowExecution.ID
				id = id[strings.LastIndex(id, "/")+1:]
				ch := workflow.GetSignalChannel(ctx, operant.MessageSignalName)
				for {
					var in *operantv1.MessageInput
					sel := workflow.NewSelector(ctx)
					sel.AddReceive(ch, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, &in) })
					sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
					sel.Select(ctx)
					if ctx.Err() != nil {
						cancelled++
						return ctx.Err()
					}
					handed = append(handed, id+":"+in.GetText())
				}
			}, workflow.RegisterOptions{Name: AnswerPythonName})
			Conversation{Name: ConversePythonName, Answerer: AnswerPythonName}.Register(env)
			if tt.before {
				env.OnGetVersion(idleEndChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			for _, p := range tt.posts {
				env.RegisterDelayedCallback(func() {
					after := uint32(0)
					if len(messages) > 0 {
						after = messages[len(messages)-1].GetSeq()
					}
					messages = append(messages, p.m)
					env.SignalWorkflow(MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetAnalysisSpecId(), After: after})
				}, p.at)
			}
			env.RegisterDelayedCallback(env.CancelWorkflow, tt.cancelAt)
			start := env.Now()

			env.ExecuteWorkflow(ConversePythonName, spec)

			require.True(t, env.IsWorkflowCompleted())
			if tt.wantEndAt > 0 {
				require.NoError(t, env.GetWorkflowError())
				require.Equal(t, tt.wantEndAt, env.Now().Sub(start))
			} else {
				require.True(t, temporal.IsCanceledError(env.GetWorkflowError()), "%v", env.GetWorkflowError())
			}
			require.Equal(t, tt.wantHanded, handed)
			require.Equal(t, tt.wantCancelled, cancelled)
			require.Empty(t, notes)
		})
	}
}

func TestConverse_NoteKey(t *testing.T) {
	leaseTimeout := temporal.NewNonRetryableApplicationError("sandbox lease timed out", "SandboxLeaseTimeout", nil)
	spec := &mcv1.AnalysisChatMessageListRequest{TopicId: "topic:bcg", AnalysisSpecId: "analysisspec:bcg"}
	tests := []struct {
		name string
		// answers has the answerer post its reply to the message it is
		// handed before it ends.
		answers bool
		// unread refuses every read of the conversation.
		unread bool
		// before replays a run from before replyKeyChange.
		before     bool
		wantHanded []string
		wantPosts  []string
	}{
		{name: "success - a note for a message the answer landed on posts nothing more", answers: true, wantHanded: []string{"[seq] 1\n\nwhy RR?"}, wantPosts: []string{"1:answer"}},
		{name: "success - a note on an unanswered message posts as its answer", wantHanded: []string{"[seq] 1\n\nwhy RR?"}, wantPosts: []string{"1:" + Note}},
		{name: "success - a note with no message handed on is only logged", unread: true},
		{name: "success - a run from before replyKeyChange hands the text alone on and posts its note unkeyed", before: true, wantHanded: []string{"why RR?"}, wantPosts: []string{"0:" + Note}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The API's conversation: a reply lands once per member message,
			// and a second answers 409 already_exists.
			messages := []*mcv1.AnalysisChatMessage{{Seq: 1, Role: mcv1.AnalysisChatMessage_Member, UserId: "user:a", Text: "why RR?"}}
			var posts []string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && tt.unread {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error": "no", "code": "not_member"}`))
					return
				}
				if r.Method == http.MethodGet {
					data, err := protojson.Marshal(&mcv1.AnalysisChatMessageList{Items: messages})
					require.NoError(t, err)
					_, _ = w.Write(data)
					return
				}
				in := &mcv1.AnalysisChatMessageReplyRequest{}
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.NoError(t, protojson.Unmarshal(body, in))
				for _, m := range messages {
					if m.GetRole() == mcv1.AnalysisChatMessage_Agent && in.GetInReplyTo() != 0 && m.GetInReplyTo() == in.GetInReplyTo() {
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"error": "answered", "code": "already_exists"}`))
						return
					}
				}
				messages = append(messages, &mcv1.AnalysisChatMessage{Seq: uint32(len(messages) + 1), Role: mcv1.AnalysisChatMessage_Agent, Text: in.GetText(), InReplyTo: in.GetInReplyTo()})
				posts = append(posts, fmt.Sprint(in.GetInReplyTo(), ":", in.GetText()))
				_, _ = w.Write([]byte(`{}`))
			}))
			defer s.Close()
			path := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(path, []byte("t"), 0o600))
			a := &Activities{API: &api.Client{BaseURL: s.URL, TokenFile: path, HTTP: &http.Client{}}}
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			register(env, ListMessagesName, a.ListMessages)
			register(env, ReplyName, a.Reply)
			var handed []string
			env.RegisterWorkflowWithOptions(func(ctx workflow.Context, _ *mcv1.AnalysisChatMessageListRequest) error {
				var in *operantv1.MessageInput
				workflow.GetSignalChannel(ctx, operant.MessageSignalName).Receive(ctx, &in)
				handed = append(handed, in.GetText())
				if tt.answers {
					reply := &mcv1.AnalysisChatMessageReplyRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetAnalysisSpecId(), Text: "answer", InReplyTo: 1}
					if err := workflow.ExecuteActivity(posting(workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})), ReplyName, reply).Get(ctx, nil); err != nil {
						return err
					}
				}
				return leaseTimeout
			}, workflow.RegisterOptions{Name: AnswerPythonName})
			Conversation{Name: ConversePythonName, Answerer: AnswerPythonName}.Register(env)
			if tt.before {
				env.OnGetVersion(replyKeyChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			env.RegisterDelayedCallback(func() {
				env.SignalWorkflow(MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetAnalysisSpecId()})
			}, time.Minute)
			env.RegisterDelayedCallback(env.CancelWorkflow, time.Hour)

			env.ExecuteWorkflow(ConversePythonName, spec)

			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, tt.wantHanded, handed)
			require.Equal(t, tt.wantPosts, posts)
		})
	}
}
