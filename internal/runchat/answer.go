package runchat

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/workers-stats/internal/analysis"
)

// AnswerName is the Operant that answers a member's conversation on a run. A
// ConverseRun workflow starts one and sends it each member message.
const AnswerName = "AnswerRun"

// What prepare stages, under /workspace.
const (
	RunFile      = "run.json"
	ResultsFile  = "results.json"
	ApprovedFile = "approved.json"
	MessagesFile = "messages.json"
	// ResultDir holds each result, as ResultPath names it.
	ResultDir = "results"
)

// What one Prepare stages bounds what it adds to the Operant's history,
// where each staged byte lands twice, as its read's result and its Put's
// input, and on every warm wake before the Operant continues as new: about
// twenty, so twenty times a megabyte or so stays well under the server's 50
// MiB. The run, the results' summary and the approved version are small.
const (
	// transcriptMax is the most of the conversation staged.
	transcriptMax = 128 << 10
	// resultsBudget is the most of the results staged, in the order they
	// landed, the last one staged perhaps a head of its rows; the rest are
	// in results.json alone.
	resultsBudget = 384 << 10
)

// AnswerJob is the job the run-chat agent's definition names.
const AnswerJob = "answer-run"

// The agent's model, which a removal it proposes names as its producer. A
// hook cannot read the model a config chose for the run, so the definition
// stays pinned to it whatever the worker's model config.
const (
	provider = analysis.PinnedProvider
	model    = analysis.PinnedModel
)

// replyInvalid is the codes of ReplyRunChatMessage's refusals of the reply
// itself, each feedback to the agent.
var replyInvalid = []routes.Code{routes.CodeMessageInvalid, routes.CodeStaleRevision, routes.CodeInvalidContent}

//go:embed answer.md
var answerPrompt string

// Answerer is the AnswerRun Operant, in the stats-python sandbox, where the
// agent may compute over the staged files.
func Answerer() operant.Operant[*mcv1.RunChatMessageListRequest, *mcv1.RunChatMessageReplyRequest] {
	return operant.Operant[*mcv1.RunChatMessageListRequest, *mcv1.RunChatMessageReplyRequest]{
		Name: AnswerName,
		Agent: agent.Def{
			Provider: provider,
			Model:    model,
			Job:      agent.Job{Type: AnswerJob},
			Sandbox:  analysis.PythonSandbox,
			Tools:    []agent.Toolset{agent.Command, agent.Filesystem},
			Prompt: agent.Prompt{
				Fixed:   answerPrompt,
				Charter: "Answer the newest messages of member {{.UserId}} in their conversation on run {{.RunId}} of topic {{.TopicId}}.",
			},
		},
		Prepare: prepare,
		// A run gains results, and its approved version revisions, between
		// messages, so a warm wake restages every file.
		PrepareWarm: true,
		After:       after,
	}
}

// ResultPath is where prepare stages the result of id: its id as one path
// segment.
func ResultPath(id string) string {
	return ResultDir + "/" + url.PathEscape(id) + ".json"
}

// prepare stages the run, a summary of its results, its latest approved
// version, the member's conversation so far, the newest messages that fit in
// transcriptMax, and each result that fits in resultsBudget. It overwrites
// each, so it runs again on each new sandbox and on each warm wake. A file
// over what a file may move fails the Operant, and the session notes the
// failure.
func prepare(ctx workflow.Context, charter *mcv1.RunChatMessageListRequest, sandbox *sandboxv1.Handle) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: analysis.Bounded})
	var run *mcv1.Run
	if err := workflow.ExecuteActivity(ctx, ReadRunName, &mcv1.RunGetRequest{TopicId: charter.GetTopicId(), RunId: charter.GetRunId()}).Get(ctx, &run); err != nil {
		return err
	}
	var results *mcv1.ResultList
	if err := workflow.ExecuteActivity(ctx, ListResultsName, &mcv1.ResultListRequest{TopicId: charter.GetTopicId(), RunId: charter.GetRunId()}).Get(ctx, &results); err != nil {
		return err
	}
	approved, err := latest(ctx, charter)
	if err != nil {
		return err
	}
	var transcript []byte
	if err := workflow.ExecuteActivity(ctx, ReadTranscriptName, conversation(charter)).Get(ctx, &transcript); err != nil {
		return err
	}
	staged := []struct {
		path string
		m    proto.Message
	}{{RunFile, run}, {ResultsFile, results}, {ApprovedFile, approved}}
	// One at a time: each Put rides in the workflow task's request.
	for _, f := range staged {
		data, err := analysis.Pretty(f.m)
		if err != nil {
			return err
		}
		if err := handle.Put(ctx, sandbox, f.path, data); err != nil {
			return err
		}
	}
	if err := handle.Put(ctx, sandbox, MessagesFile, transcript); err != nil {
		return err
	}
	left := resultsBudget
	for _, r := range results.GetItems() {
		var data []byte
		req := &mcv1.ResultGetRequest{TopicId: charter.GetTopicId(), RunId: charter.GetRunId(), ResultId: r.GetId()}
		if err := workflow.ExecuteActivity(ctx, ReadResultName, req, left).Get(ctx, &data); err != nil {
			return err
		}
		// Not one row fits: a smaller result after it still may.
		if data == nil {
			continue
		}
		if err := handle.Put(ctx, sandbox, ResultPath(r.GetId()), data); err != nil {
			return err
		}
		if left -= len(data); left <= 0 {
			return nil
		}
	}
	return nil
}

// conversation reads the charter's member's whole conversation.
func conversation(charter *mcv1.RunChatMessageListRequest) *mcv1.RunChatMessageListRequest {
	return &mcv1.RunChatMessageListRequest{TopicId: charter.GetTopicId(), RunId: charter.GetRunId(), UserId: charter.GetUserId()}
}

// latest reads the run's latest approved version.
func latest(ctx workflow.Context, charter *mcv1.RunChatMessageListRequest) (*mcv1.ApprovedRun, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: analysis.Bounded})
	var approved *mcv1.ApprovedRun
	req := &mcv1.ApprovedRunGetRequest{TopicId: charter.GetTopicId(), RunId: charter.GetRunId()}
	err := workflow.ExecuteActivity(ctx, ReadApprovedName, req).Get(ctx, &approved)
	return approved, err
}

// after posts the agent's reply to the charter's member. A reply with no
// text or no cites, an inReplyTo naming no member message without a reply, a
// proposal not on the latest approved revision or dropping a removal it
// holds, and a reply the API refuses as invalid are feedback to the agent. An
// inReplyTo an earlier message took since is logged and the reply dropped,
// since the agent cannot take the key back. Any other failure ends the
// Operant, and the session notes it.
func after(ctx workflow.Context, charter *mcv1.RunChatMessageListRequest, result *operant.Result[*mcv1.RunChatMessageReplyRequest], _ *sandboxv1.Handle) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: analysis.Bounded})
	reply := proto.Clone(result.Output).(*mcv1.RunChatMessageReplyRequest)
	reply.TopicId, reply.RunId, reply.UserId = charter.GetTopicId(), charter.GetRunId(), charter.GetUserId()
	if strings.TrimSpace(reply.GetText()) == "" {
		return analysis.Feedback("the reply has no text")
	}
	if len(reply.GetCites()) == 0 {
		return analysis.Feedback("the reply cites no value: set cites to each cell, by its row's key and its field, whose value the reply rests on")
	}
	if reply.GetInReplyTo() == 0 {
		return analysis.Feedback("inReplyTo is unset: " + setReplyTo)
	}
	// A reply comes after the message it answers, so the messages from
	// inReplyTo on decide it.
	var list *mcv1.RunChatMessageList
	since := conversation(charter)
	since.After = reply.GetInReplyTo() - 1
	if err := workflow.ExecuteActivity(ctx, ListMessagesName, since).Get(ctx, &list); err != nil {
		return analysis.Ends(err)
	}
	if why := unanswered(list, reply.GetInReplyTo()); why != "" {
		return analysis.Feedback(why)
	}
	if p := reply.GetProposal(); p != nil {
		if err := settle(ctx, charter, p); err != nil {
			return err
		}
	}
	err := workflow.ExecuteActivity(analysis.Posting(ctx), ReplyName, reply).Get(ctx, nil)
	var app *temporal.ApplicationError
	// A member saved a revision since settle read it.
	if errors.As(err, &app) && routes.Code(app.Type()) == routes.CodeStaleRevision && reply.GetProposal() != nil {
		approved, err := latest(ctx, charter)
		if err != nil {
			return analysis.Ends(err)
		}
		return behind(reply.GetProposal(), approved)
	}
	if errors.As(err, &app) && slices.Contains(replyInvalid, routes.Code(app.Type())) {
		return analysis.Feedback(app.Message())
	}
	if errors.As(err, &app) && routes.Code(app.Type()) == routes.CodeAlreadyExists {
		workflow.GetLogger(ctx).Error("the answer lost its key to an earlier message", "inReplyTo", reply.GetInReplyTo())
		return nil
	}
	return analysis.Ends(err)
}

const setReplyTo = "set inReplyTo to the seq of the newest member message the reply answers"

// unanswered is why seq is no member message of list that no Agent message
// answers, "" when it is one.
func unanswered(list *mcv1.RunChatMessageList, seq uint32) string {
	member := false
	for _, m := range list.GetItems() {
		switch {
		case m.GetRole() == mcv1.AnalysisChatMessage_Agent && m.GetInReplyTo() == seq:
			return fmt.Sprintf("message %d already has a reply: answer one that has none, and %s", seq, setReplyTo)
		case m.GetRole() == mcv1.AnalysisChatMessage_Member && m.GetSeq() == seq:
			member = true
		}
	}
	if !member {
		return fmt.Sprintf("inReplyTo %d names no member message: %s", seq, setReplyTo)
	}
	return ""
}

// settle holds p to the run's latest approved version: its baseRevision that
// revision, and every removal it holds restated. A restated removal posts as
// the version holds it, with its member's act; any other is the agent's,
// produced for the member.
func settle(ctx workflow.Context, charter *mcv1.RunChatMessageListRequest, p *mcv1.RunChatMessage_Proposal) error {
	approved, err := latest(ctx, charter)
	if err != nil {
		return analysis.Ends(err)
	}
	if p.GetBaseRevision() != approved.GetRevision() {
		return behind(p, approved)
	}
	held := map[string]*mcv1.ApprovedRun_Removal{}
	for _, r := range approved.GetRemoved() {
		held[r.GetPaperId()] = r
	}
	restated := map[string]bool{}
	for i, r := range p.GetRemoved() {
		restated[r.GetPaperId()] = true
		if h, ok := held[r.GetPaperId()]; ok {
			p.Removed[i] = h
			continue
		}
		r.Acts = []*mcv1.Provenance{{
			Producer: &mcv1.Producer{UserId: charter.GetUserId(), Model: &mcv1.Model{Provider: provider, Name: model}},
			Act:      mcv1.Provenance_Produced,
			Time:     timestamppb.New(workflow.Now(ctx)),
		}}
	}
	for _, r := range approved.GetRemoved() {
		if !restated[r.GetPaperId()] {
			return analysis.Feedback(fmt.Sprintf("the proposal leaves out the removal of %s that revision %d holds: a proposal is the whole list, so restate every removal held", r.GetPaperId(), approved.GetRevision()))
		}
	}
	return nil
}

// behind is the feedback on p, a proposal on an earlier revision than
// approved, naming approved's removals.
func behind(p *mcv1.RunChatMessage_Proposal, approved *mcv1.ApprovedRun) error {
	held, err := removals(approved)
	if err != nil {
		return analysis.Ends(err)
	}
	return analysis.Feedback(fmt.Sprintf("the proposal's baseRevision is %d, but the run's latest approved revision is %d, whose removals are %s: set baseRevision to %d and restate each of them",
		p.GetBaseRevision(), approved.GetRevision(), held, approved.GetRevision()))
}

// removals is approved's removals as JSON on one line.
func removals(approved *mcv1.ApprovedRun) (string, error) {
	data, err := protojson.Marshal(&mcv1.ApprovedRun{Removed: approved.GetRemoved()})
	if err != nil {
		return "", err
	}
	// protojson's spacing varies by build; a replay compares the feedback.
	compact := new(bytes.Buffer)
	err = json.Compact(compact, data)
	return compact.String(), err
}
