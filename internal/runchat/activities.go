package runchat

import (
	"context"
	"errors"
	"sort"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"

	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/analysis"
	"github.com/metacensus/workers-stats/internal/api"
)

// The activities' names, on the run-chat worker's queue: the API's
// credential and egress stay off the sandbox.
const (
	ReadRunName        = "runchat.v1.ReadRun"
	ListResultsName    = "runchat.v1.ListResults"
	ReadResultName     = "runchat.v1.ReadResult"
	ReadApprovedName   = "runchat.v1.ReadApproved"
	ListMessagesName   = "runchat.v1.ListMessages"
	ReadTranscriptName = "runchat.v1.ReadTranscript"
	ReplyName          = "runchat.v1.Reply"
)

// Activities reads what run_chat.proto lets the agent read, and posts its
// replies.
type Activities struct {
	API *api.Client
}

func (a *Activities) Register(w worker.ActivityRegistry) {
	w.RegisterActivityWithOptions(a.ReadRun, activity.RegisterOptions{Name: ReadRunName})
	w.RegisterActivityWithOptions(a.ListResults, activity.RegisterOptions{Name: ListResultsName})
	w.RegisterActivityWithOptions(a.ReadResult, activity.RegisterOptions{Name: ReadResultName})
	w.RegisterActivityWithOptions(a.ReadApproved, activity.RegisterOptions{Name: ReadApprovedName})
	w.RegisterActivityWithOptions(a.ListMessages, activity.RegisterOptions{Name: ListMessagesName})
	w.RegisterActivityWithOptions(a.ReadTranscript, activity.RegisterOptions{Name: ReadTranscriptName})
	w.RegisterActivityWithOptions(a.Reply, activity.RegisterOptions{Name: ReplyName})
}

func (a *Activities) ReadRun(ctx context.Context, in *mcv1.RunGetRequest) (*mcv1.Run, error) {
	out := &mcv1.Run{}
	return out, analysis.Refused(a.API.Call(ctx, "GetRun", in, out))
}

// ListResults is a summary of each of the run's results, in the order they
// landed.
func (a *Activities) ListResults(ctx context.Context, in *mcv1.ResultListRequest) (*mcv1.ResultList, error) {
	out := &mcv1.ResultList{}
	return out, analysis.Refused(a.API.Call(ctx, "ListResults", in, out))
}

// ReadResult answers a result's staged bytes, at most limit: the result
// whole, or, when that is over limit, its longest head of rows that fits,
// with the evidence those rows cite; nil when not one row fits. The whole
// result stays in the activity, which may be past what a workflow's payload
// carries.
func (a *Activities) ReadResult(ctx context.Context, in *mcv1.ResultGetRequest, limit int) ([]byte, error) {
	result := &mcv1.Result{}
	if err := a.API.Call(ctx, "GetResult", in, result); err != nil {
		return nil, analysis.Refused(err)
	}
	return head(result, min(limit, handle.MaxFileBytes))
}

// ReadApproved is the run's latest approved version, revision 0 with no
// removals when no member has saved one.
func (a *Activities) ReadApproved(ctx context.Context, in *mcv1.ApprovedRunGetRequest) (*mcv1.ApprovedRun, error) {
	out := &mcv1.ApprovedRun{}
	return out, analysis.Refused(a.API.Call(ctx, "GetApprovedRun", in, out))
}

// ListMessages reads a member's conversation after in.after, oldest first.
func (a *Activities) ListMessages(ctx context.Context, in *mcv1.RunChatMessageListRequest) (*mcv1.RunChatMessageList, error) {
	out := &mcv1.RunChatMessageList{}
	return out, analysis.Refused(a.API.Call(ctx, "ListRunChatMessages", in, out))
}

// ReadTranscript answers MessagesFile's bytes: the newest of the
// conversation's messages that fit in transcriptMax.
func (a *Activities) ReadTranscript(ctx context.Context, in *mcv1.RunChatMessageListRequest) ([]byte, error) {
	list, err := a.ListMessages(ctx, in)
	if err != nil {
		return nil, err
	}
	return newest(list, transcriptMax)
}

// Reply posts the agent's message to a member's conversation. Its inReplyTo
// lets the API store one Agent message per member message, so any failure but
// a refusal retries. A first attempt's 409 already_exists is a refusal: an
// earlier message, a failure note among them, holds the key. A retry can be
// refused for a reply that already landed, as already_exists or checked
// against an approved version saved since, so a retried refusal first looks
// for it: the Agent message under its inReplyTo with its text. A reply that
// landed but whose stored text differs from in's is not found, so its
// retried refusal stands.
func (a *Activities) Reply(ctx context.Context, in *mcv1.RunChatMessageReplyRequest) (*mcv1.RunChatMessage, error) {
	out := &mcv1.RunChatMessage{}
	err := a.API.Call(ctx, "ReplyRunChatMessage", in, out)
	if err == nil {
		return out, nil
	}
	var app *temporal.ApplicationError
	if !errors.As(analysis.Refused(err), &app) {
		return out, err
	}
	if activity.GetInfo(ctx).Attempt > 1 && in.GetInReplyTo() > 0 {
		if landed := a.landed(ctx, in); landed != nil {
			return landed, nil
		}
	}
	return out, app
}

// landed is the Agent message holding in's inReplyTo and text, nil when none
// is read.
func (a *Activities) landed(ctx context.Context, in *mcv1.RunChatMessageReplyRequest) *mcv1.RunChatMessage {
	list, err := a.ListMessages(ctx, &mcv1.RunChatMessageListRequest{TopicId: in.GetTopicId(), RunId: in.GetRunId(), UserId: in.GetUserId()})
	if err != nil {
		return nil
	}
	for _, m := range list.GetItems() {
		if m.GetRole() == mcv1.AnalysisChatMessage_Agent && m.GetInReplyTo() == in.GetInReplyTo() && m.GetText() == in.GetText() {
			return m
		}
	}
	return nil
}

// newest stages the longest tail of the conversation that fits in limit.
func newest(list *mcv1.RunChatMessageList, limit int) ([]byte, error) {
	items := list.GetItems()
	var failed error
	from := sort.Search(len(items)+1, func(from int) bool {
		data, err := analysis.Pretty(&mcv1.RunChatMessageList{Items: items[from:]})
		if err != nil {
			failed = err
			return true
		}
		return len(data) <= limit
	})
	if failed != nil {
		return nil, failed
	}
	return analysis.Pretty(&mcv1.RunChatMessageList{Items: items[from:]})
}

// head stages result whole, or its longest head of rows that fits in limit,
// with the evidence those rows cite, and nil when not one row fits. Rows come
// parents first, so each staged row's parent is staged.
func head(result *mcv1.Result, limit int) ([]byte, error) {
	rows := result.GetRows()
	var failed error
	drop := sort.Search(len(rows)+1, func(drop int) bool {
		data, err := analysis.Pretty(rowsOf(result, len(rows)-drop))
		if err != nil {
			failed = err
			return true
		}
		return len(data) <= limit
	})
	if failed != nil {
		return nil, failed
	}
	if drop == len(rows) && len(rows) > 0 {
		return nil, nil
	}
	data, err := analysis.Pretty(rowsOf(result, len(rows)-drop))
	if err != nil || len(data) > limit {
		return nil, err
	}
	return data, nil
}

// rowsOf is result with its first n rows, and the evidence they cite, alone.
func rowsOf(result *mcv1.Result, n int) *mcv1.Result {
	if n == len(result.GetRows()) {
		return result
	}
	kept := result.GetRows()[:n]
	cited := map[string]bool{}
	for _, row := range kept {
		for _, c := range row.GetCells() {
			for _, k := range c.GetEvidenceKeys() {
				cited[k] = true
			}
			for _, d := range c.GetDerivations() {
				for _, k := range d.GetEvidenceKeys() {
					cited[k] = true
				}
			}
		}
	}
	var evidence []*mcv1.ResultEvidence
	for _, e := range result.GetEvidence() {
		if cited[e.GetKey()] {
			evidence = append(evidence, e)
		}
	}
	return &mcv1.Result{
		Id: result.GetId(), Recorded: result.GetRecorded(), TopicId: result.GetTopicId(), RunId: result.GetRunId(),
		PaperId: result.GetPaperId(), SchemaVersion: result.GetSchemaVersion(), Evidence: evidence, Rows: kept,
	}
}
