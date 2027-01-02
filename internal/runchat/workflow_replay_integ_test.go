//go:build integration

package runchat

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/metacensus/library-agents/gen/agent/v1"
	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/workers/config"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/analysis"
	"github.com/metacensus/workers-stats/internal/record"
)

// The recordings' invented records: a run of two papers, one of them
// removed from its approved version, and a member's conversation on it.
var replayKey = &mcv1.RunChatMessageListRequest{TopicId: "topic:replay", RunId: "run:replay", UserId: "user:replay-a"}

func replayResult(paper, events string) *mcv1.Result {
	return &mcv1.Result{
		Id: "result:" + paper, TopicId: replayKey.GetTopicId(), RunId: replayKey.GetRunId(), PaperId: paper, SchemaVersion: "v1",
		Evidence: []*mcv1.ResultEvidence{{Key: "e1", Kind: mcv1.ResultEvidence_Table, Ref: "Table 2", Text: "events by arm"}},
		Rows: []*mcv1.ResultRow{{Entity: "arm", Key: "arm-" + paper, Cells: []*mcv1.ResultCell{{
			Field: "n_events", Values: []*mcv1.Value{{Kind: mcv1.Value_Number, Number: events}}, EvidenceKeys: []string{"e1"},
		}}}},
	}
}

func replayApproved() *mcv1.ApprovedRun {
	return &mcv1.ApprovedRun{TopicId: replayKey.GetTopicId(), RunId: replayKey.GetRunId(), Revision: 1, Removed: []*mcv1.ApprovedRun_Removal{{
		PaperId: "paper-b", Why: "its arms are mislabelled",
		Acts: []*mcv1.Provenance{{Producer: &mcv1.Producer{UserId: "user:replay-b"}, Act: mcv1.Provenance_Confirmed}},
	}}}
}

// TestRecord records the histories testdata/replay lacks, on a dev server that needs the temporal CLI on PATH:
//
//	REPLAY_RECORD=1 go test -tags=integration -run Record ./internal/runchat/
func TestRecord(t *testing.T) {
	if os.Getenv("REPLAY_RECORD") != "1" {
		t.Skip("REPLAY_RECORD=1 records the missing histories")
	}
	finish := func(outputs ...proto.Message) []*agentv1.CallModelOutput {
		var turns []*agentv1.CallModelOutput
		for _, output := range outputs {
			data, err := protojson.Marshal(output)
			if err != nil {
				t.Fatal(err)
			}
			call := &agentv1.ToolCall{Id: "f-1", Name: "finish", Input: `{"output": ` + string(data) + `}`}
			turns = append(turns, &agentv1.CallModelOutput{Reply: &agentv1.Message{Role: "assistant", ToolCalls: []*agentv1.ToolCall{call}}})
		}
		return turns
	}
	cites := []*mcv1.AnalysisCell{{RowId: "arm-paper-a", Field: "n_events"}}
	reply := &mcv1.RunChatMessageReplyRequest{Text: "Paper A reports 4 events in its treated arm.", Cites: cites, InReplyTo: 1}
	proposal := &mcv1.RunChatMessageReplyRequest{Text: "Paper A's counts disagree with its table; you might remove it. It is a suggestion you apply or leave.", Cites: cites, InReplyTo: 1, Proposal: &mcv1.RunChatMessage_Proposal{
		BaseRevision: 1, Removed: []*mcv1.ApprovedRun_Removal{{PaperId: "paper-b", Why: "its arms are mislabelled"}, {PaperId: "paper-a", Why: "its counts disagree with Table 2"}},
	}}
	tests := []struct {
		workflow, name string
		turns          []*agentv1.CallModelOutput
		// refuse refuses the first reply posted as the route would.
		refuse error
		// continued has the answerer reply, then signals the session until
		// it continues as new; failed has the answerer end unanswered.
		continued, failed bool
	}{
		{workflow: AnswerName, name: "replied-rc11", turns: finish(reply)},
		{workflow: AnswerName, name: "replied-with-proposal", turns: finish(proposal)},
		{
			workflow: AnswerName, name: "refused-fed-back-rc11", turns: finish(reply, reply),
			refuse: temporal.NewNonRetryableApplicationError("422 invalid_content: a cell the run does not hold", "invalid_content", nil),
		},
		{workflow: ConverseName, name: "replied", turns: finish(reply)},
		{workflow: ConverseName, name: "failure-noted", failed: true},
		{workflow: ConverseName, name: "continued-as-new", turns: finish(reply), continued: true},
		{workflow: AnswerName, name: "replied-rc18", turns: finish(reply)},
		{
			workflow: AnswerName, name: "refused-fed-back-rc18", turns: finish(reply, reply),
			refuse: temporal.NewNonRetryableApplicationError("422 invalid_content: a cell the run does not hold", "invalid_content", nil),
		},
		{
			workflow: AnswerName, name: "refused-fed-back-rc21", turns: finish(reply, reply),
			refuse: temporal.NewNonRetryableApplicationError("422 invalid_content: a cell the run does not hold", "invalid_content", nil),
		},
		{workflow: AnswerName, name: "replied-rc21", turns: finish(reply)},
		{workflow: AnswerName, name: "replied-rc23", turns: finish(reply)},
		{
			workflow: AnswerName, name: "refused-fed-back-rc23", turns: finish(reply, reply),
			refuse: temporal.NewNonRetryableApplicationError("422 invalid_content: a cell the run does not hold", "invalid_content", nil),
		},
	}

	c := record.Start(t)
	ctx := t.Context()
	for _, tt := range tests {
		t.Run(tt.workflow+"/"+tt.name, func(t *testing.T) {
			file := filepath.Join("testdata", "replay", tt.workflow, tt.name+".json")
			if _, err := os.Stat(file); err == nil {
				t.Skipf("%s is recorded", file)
			}
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			api := &replayAPI{refuse: tt.refuse, messages: []*mcv1.RunChatMessage{{
				Seq: 1, Role: mcv1.AnalysisChatMessage_Member, UserId: replayKey.GetUserId(), Text: "How many events does paper A report?",
				About: &mcv1.AnalysisCell{RowId: "arm-paper-a", Field: "n_events"},
			}}}
			record.Serve(t, c, &record.Box{Dir: t.TempDir()})
			w := worker.New(c, "run-chat", record.Options)
			Register(w, &config.Config{})
			api.register(w)
			record.Model(w, tt.turns)
			if err := w.Start(); err != nil {
				t.Fatal(err)
			}
			defer w.Stop()

			run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: record.ID, TaskQueue: "run-chat"}, tt.workflow, conversation(replayKey))
			if err != nil {
				t.Fatal(err)
			}
			// Get follows continue-as-new; the history recorded is this run's.
			started := c.GetWorkflow(ctx, run.GetID(), run.GetRunID())
			switch tt.workflow {
			case ConverseName:
				record.Signal(t, c, record.ID, MessageSignalName, conversation(replayKey))
				record.Asked(t, c, run, operant.MessageSignalName, 1)
				answerer := record.ID + "/answer-1"
				record.Lease(t, c, record.Child(t, c, answerer))
				for !api.replied() {
					time.Sleep(100 * time.Millisecond)
				}
				if tt.continued {
					for range signalsPerRun - 1 {
						record.Signal(t, c, record.ID, MessageSignalName, &mcv1.RunChatMessageListRequest{TopicId: replayKey.GetTopicId(), RunId: replayKey.GetRunId(), UserId: replayKey.GetUserId(), After: 1})
					}
					record.ContinuedAsNew(t, c, started)
				}
				if tt.failed {
					if got := api.list(0).GetItems()[1].GetText(); got != analysis.Note {
						t.Fatalf("noted %q", got)
					}
				}
				record.Cancel(t, c, run)
				// Its parent's close cancels the answerer; the next scenario starts one of the same id.
				_ = c.GetWorkflow(ctx, answerer, "").Get(ctx, nil)
			case AnswerName:
				record.Signal(t, c, record.ID, operant.MessageSignalName, &operantv1.MessageInput{From: replayKey.GetUserId(), Text: "[seq] 1\n\nHow many events does paper A report?"})
				record.Lease(t, c, run)
				record.Resulted(t, c, run)
				if !api.replied() {
					t.Fatal("the answerer posted no reply")
				}
				record.Cancel(t, c, run)
			}
			record.Write(t, c, started, file)
		})
	}
}

// replayAPI is the activities' fake, over the invented records.
type replayAPI struct {
	mu       sync.Mutex
	messages []*mcv1.RunChatMessage
	refuse   error
}

func (a *replayAPI) register(w worker.ActivityRegistry) {
	reg := func(name string, fn any) { w.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name}) }
	reg(ReadRunName, func(_ context.Context, in *mcv1.RunGetRequest) (*mcv1.Run, error) {
		return &mcv1.Run{Id: in.GetRunId(), TopicId: in.GetTopicId(), Name: "replay-r1", Papers: []*mcv1.RunPaper{{PaperId: "paper-a"}, {PaperId: "paper-b"}}}, nil
	})
	reg(ListResultsName, func(context.Context, *mcv1.ResultListRequest) (*mcv1.ResultList, error) {
		return &mcv1.ResultList{Items: []*mcv1.ResultSummary{
			{Id: "result:paper-a", PaperId: "paper-a", SchemaVersion: "v1", Rows: 1},
			{Id: "result:paper-b", PaperId: "paper-b", SchemaVersion: "v1", Rows: 1},
		}}, nil
	})
	reg(ReadResultName, func(_ context.Context, in *mcv1.ResultGetRequest, limit int) ([]byte, error) {
		if in.GetResultId() == "result:paper-a" {
			return head(replayResult("paper-a", "4"), limit)
		}
		return head(replayResult("paper-b", "7"), limit)
	})
	reg(ReadApprovedName, func(context.Context, *mcv1.ApprovedRunGetRequest) (*mcv1.ApprovedRun, error) {
		return replayApproved(), nil
	})
	reg(ListMessagesName, func(_ context.Context, in *mcv1.RunChatMessageListRequest) (*mcv1.RunChatMessageList, error) {
		return a.list(in.GetAfter()), nil
	})
	reg(ReadTranscriptName, func(context.Context, *mcv1.RunChatMessageListRequest) ([]byte, error) {
		return newest(a.list(0), transcriptMax)
	})
	reg(ReplyName, func(_ context.Context, in *mcv1.RunChatMessageReplyRequest) (*mcv1.RunChatMessage, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.refuse != nil {
			err := a.refuse
			a.refuse = nil
			return nil, err
		}
		m := &mcv1.RunChatMessage{
			Seq: uint32(len(a.messages)) + 1, Role: mcv1.AnalysisChatMessage_Agent, UserId: in.GetUserId(), Text: in.GetText(),
			Cites: in.GetCites(), Proposal: in.GetProposal(), InReplyTo: in.GetInReplyTo(),
		}
		a.messages = append(a.messages, m)
		return m, nil
	})
}

func (a *replayAPI) list(after uint32) *mcv1.RunChatMessageList {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := &mcv1.RunChatMessageList{}
	for _, m := range a.messages {
		if m.GetSeq() > after {
			out.Items = append(out.Items, m)
		}
	}
	return out
}

func (a *replayAPI) replied() bool {
	return slices.ContainsFunc(a.list(0).GetItems(), func(m *mcv1.RunChatMessage) bool { return m.GetRole() == mcv1.AnalysisChatMessage_Agent })
}
