package analysis

import (
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
)

// The Operants that answer a spec's conversation, one per sandbox. A
// ConverseSpec workflow starts one and sends it each member message.
const (
	AnswerPythonName = "AnswerSpecPython"
	AnswerRName      = "AnswerSpecR"
)

// What prepareAnswer stages, under /workspace, and where afterAnswer puts a
// proposal's plan for stats-run to check.
const (
	SpecFile     = "spec.json"
	MessagesFile = "messages.json"
	ProposalFile = "proposal.json"
	// checkProposal parses a proposal's plan as a run would, and runs nothing.
	checkProposal = "stats-run --check /workspace/" + ProposalFile
	// artifactMax is the most of one artifact a reply carries.
	artifactMax = 64 << 10
)

// replyInvalid is the codes of ReplyAnalysisChatMessage's refusals of the reply
// itself. A not_found is one only when the reply names an Analysis in its
// about; any other ends the Operant.
var replyInvalid = []routes.Code{routes.CodeMessageInvalid, routes.CodeStaleRevision, routes.CodeSandboxChanged, routes.CodeInvalidContent}

// Posting runs a reply's post. Its timeout outlasts the API client's, so a
// call that hangs fails in the activity.
func Posting(ctx workflow.Context) workflow.Context {
	opts := workflow.GetActivityOptions(ctx)
	opts.StartToCloseTimeout = 2 * time.Minute
	opts.RetryPolicy = Bounded
	return workflow.WithActivityOptions(ctx, opts)
}

// transcriptChange gates reading the transcript through ReadTranscript.
const transcriptChange = "read-transcript"

// planProposalChange gates holding a proposal's plan to Plan before it
// posts, and, from version 2, to stats-run in PythonSandbox.
const planProposalChange = "plan-proposal"

// planProposalRChange gates holding a proposal's plan to stats-run in
// RSandbox.
const planProposalRChange = "plan-proposal-r"

// proposalMeasureChange gates holding a proposal's plan to its selection's
// measure.
const proposalMeasureChange = "proposal-measure"

// proposalLeftOutChange gates holding a proposal's plan to the studies the
// proposal keeps.
const proposalLeftOutChange = "proposal-left-out"

// proposalAdjustmentChange gates holding a proposal's plan to the counts its
// selection computes every ratio from.
const proposalAdjustmentChange = "proposal-adjustment"

// answerAboutChange gates the reply's about.
const answerAboutChange = "answer-about"

// answerKeyChange gates holding the reply's inReplyTo to a member message no
// Agent message answers.
const answerKeyChange = "answer-reply-key"

// Bounded retries an activity a few times over about a minute.
var Bounded = &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 30 * time.Second, MaximumAttempts: 5}

//go:embed answer.md
var answerTemplate string

var answerPrompt = strings.ReplaceAll(answerTemplate, "{{rows}}", rowsInput)

//go:embed answer_runner.md
var answerRunnerPrompt string

// Answerer is the Operant that answers a spec's conversation in sandbox,
// whose stats-run checks a proposal's plan before it posts, its model for the
// job answer-spec as models says.
func Answerer(name, sandbox string, models Models) operant.Operant[*mcv1.AnalysisChatMessageListRequest, *mcv1.AnalysisChatMessageReplyRequest] {
	return operant.Operant[*mcv1.AnalysisChatMessageListRequest, *mcv1.AnalysisChatMessageReplyRequest]{
		Name: name,
		Agent: models.def(AnswerSpecJob, agent.Def{
			Sandbox: sandbox,
			Tools:   []agent.Toolset{agent.Command, agent.Filesystem},
			Prompt: agent.Prompt{
				Fixed:   answerPrompt + "\n" + answerRunnerPrompt,
				Charter: "Answer the newest member messages in the conversation on analysis spec {{.AnalysisSpecId}} of topic {{.TopicId}}.",
			},
		}),
		Prepare: prepareAnswer,
		// A member edits the spec between messages, so a warm wake restages it.
		PrepareWarm: true,
		After: func(ctx workflow.Context, charter *mcv1.AnalysisChatMessageListRequest, result *operant.Result[*mcv1.AnalysisChatMessageReplyRequest], sb *sandboxv1.Handle) error {
			return afterAnswer(ctx, charter, result, sb, sandbox)
		},
	}
}

// prepareAnswer stages the spec's latest revision and its conversation so
// far, the newest messages that fit in a file, through the store. It
// overwrites both, so it runs again on each new sandbox and on each warm wake.
func prepareAnswer(ctx workflow.Context, charter *mcv1.AnalysisChatMessageListRequest, sandbox *sandboxv1.Handle) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
	if workflow.GetVersion(ctx, stageByURLChange, workflow.DefaultVersion, 1) == 1 {
		var staged []Staged
		if err := workflow.ExecuteActivity(ctx, StageAnswerName, charter).Get(ctx, &staged); err != nil {
			return err
		}
		return fetch(ctx, sandbox, staged)
	}
	var spec *mcv1.AnalysisSpec
	read := &mcv1.AnalysisSpecGetRequest{TopicId: charter.GetTopicId(), AnalysisSpecId: charter.GetAnalysisSpecId()}
	if err := workflow.ExecuteActivity(ctx, ReadSpecName, read).Get(ctx, &spec); err != nil {
		return err
	}
	list := &mcv1.AnalysisChatMessageListRequest{TopicId: charter.GetTopicId(), AnalysisSpecId: charter.GetAnalysisSpecId()}
	var messagesData []byte
	if workflow.GetVersion(ctx, transcriptChange, workflow.DefaultVersion, 1) == workflow.DefaultVersion {
		var messages *mcv1.AnalysisChatMessageList
		if err := workflow.ExecuteActivity(ctx, ListMessagesName, list).Get(ctx, &messages); err != nil {
			return err
		}
		var err error
		if messagesData, err = newest(messages); err != nil {
			return err
		}
	} else if err := workflow.ExecuteActivity(ctx, TranscriptName, list).Get(ctx, &messagesData); err != nil {
		return err
	}
	specData, err := Pretty(spec)
	if err != nil {
		return err
	}
	// One at a time: each Put rides in the workflow task's request.
	if err := handle.Put(ctx, sandbox, SpecFile, specData); err != nil {
		return err
	}
	return handle.Put(ctx, sandbox, MessagesFile, messagesData)
}

// Pretty is m as a staged file holds it: protojson, one field per line.
func Pretty(m proto.Message) ([]byte, error) {
	return protojson.MarshalOptions{Multiline: true}.Marshal(m)
}

// newest stages the longest tail of the conversation that fits in a file.
func newest(messages *mcv1.AnalysisChatMessageList) ([]byte, error) {
	items := messages.GetItems()
	var failed error
	from := sort.Search(len(items)+1, func(from int) bool {
		data, err := Pretty(&mcv1.AnalysisChatMessageList{Items: items[from:]})
		if err != nil {
			failed = err
			return true
		}
		return len(data) <= handle.MaxFileBytes
	})
	if failed != nil {
		return nil, failed
	}
	return Pretty(&mcv1.AnalysisChatMessageList{Items: items[from:]})
}

// afterAnswer posts the agent's reply, each artifact it names appended as
// text, read here before the sandbox is released. An artifact the sandbox
// does not hold or a reply cannot carry, and a reply Plan, measures,
// planNamesLeftOut, adjusted, stats-run or the API refuses as invalid, are
// feedback to the agent, and so is an inReplyTo naming no member message
// without an answer. An inReplyTo an earlier message took since is logged and
// the reply dropped, since the agent cannot take the key back. Any other
// failure, a retryable artifact read among them, ends the Operant, and the
// session notes it.
func afterAnswer(ctx workflow.Context, charter *mcv1.AnalysisChatMessageListRequest, result *operant.Result[*mcv1.AnalysisChatMessageReplyRequest], sandbox *sandboxv1.Handle, sandboxName string) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	reply := proto.Clone(result.Output).(*mcv1.AnalysisChatMessageReplyRequest)
	reply.TopicId, reply.AnalysisSpecId = charter.GetTopicId(), charter.GetAnalysisSpecId()
	var text strings.Builder
	text.WriteString(reply.GetText())
	for _, path := range result.Artifacts {
		data, err := handle.Get(ctx, sandbox, path)
		var missing *temporal.ApplicationError
		if errors.As(err, &missing) && missing.NonRetryable() {
			return Feedback(fmt.Sprintf("%s could not be read: %v. Name only files this sandbox holds, or [] for none", path, err))
		}
		if err != nil {
			return Ends(err)
		}
		if !utf8.Valid(data) || len(data) > artifactMax {
			return Feedback(fmt.Sprintf("%s is not text a reply can carry: name only text artifacts under %d KiB, or describe it in the reply", path, artifactMax>>10))
		}
		fmt.Fprintf(&text, "\n\n%s:\n```\n%s\n```", path, strings.TrimRight(string(data), "\n")) //workflowcheck:ignore it formats strings alone.
	}
	reply.Text = text.String()
	if strings.TrimSpace(reply.Text) == "" {
		return Feedback("the reply has no text")
	}
	if v := workflow.GetVersion(ctx, planProposalChange, workflow.DefaultVersion, 2); v >= 1 {
		plan, err := Plan(reply.GetProposal().GetPlan())
		if err != nil {
			if errors.Is(err, errOtherInput) {
				return Feedback(fmt.Sprintf("the proposal's plan: %v. An effect_sizes step reads %s", err, rowsInput))
			}
			return Feedback(fmt.Sprintf("the proposal's plan: %v", err))
		}
		if p := reply.GetProposal(); p != nil && workflow.GetVersion(ctx, proposalMeasureChange, workflow.DefaultVersion, 1) == 1 {
			if err := measures(p.GetPlan(), p.GetSelection().GetMeasure()); err != nil {
				return Feedback("the proposal: " + err.Error())
			}
		}
		if p := reply.GetProposal(); p != nil && workflow.GetVersion(ctx, proposalLeftOutChange, workflow.DefaultVersion, 1) == 1 {
			if err := planNamesLeftOut(&mcv1.AnalysisSpec{Comparability: p.GetComparability(), Plan: p.GetPlan()}); err != nil {
				return Feedback("the proposal: " + err.Error())
			}
		}
		if p := reply.GetProposal(); p != nil && workflow.GetVersion(ctx, proposalAdjustmentChange, workflow.DefaultVersion, 1) == 1 {
			if err := adjusted(p.GetPlan(), p.GetSelection()); err != nil {
				return Feedback("the proposal: " + err.Error())
			}
		}
		if reply.GetProposal() != nil && checksProposals(ctx, sandboxName, v) {
			if err := handle.Put(ctx, sandbox, ProposalFile, plan); err != nil {
				return Ends(err)
			}
			exit, err := handle.Run(ctx, sandbox, checkProposal, time.Minute)
			if err != nil {
				return Ends(err)
			}
			exited := exit.State.GetStatus() == execdv1.Status_STATUS_EXITED
			switch {
			case exited && exit.State.GetExit() == 0:
			case exited && exit.State.GetExit() == 1:
				return Feedback("stats-run refused the proposal's plan:\n" + tail(exit.Output) + "\nstats-run --calls prints the calls and parameters a plan may use")
			default:
				return Ends(fmt.Errorf("%s: %s", checkProposal, tail(masked(exit.Output))))
			}
		}
	}
	var list *mcv1.AnalysisChatMessageList
	if workflow.GetVersion(ctx, answerKeyChange, workflow.DefaultVersion, 1) == 1 {
		var err error
		if list, err = messages(ctx, charter); err != nil {
			return Ends(err)
		}
		if why := unanswered(list, reply.GetInReplyTo()); why != "" {
			return Feedback(why)
		}
	}
	if workflow.GetVersion(ctx, answerAboutChange, workflow.DefaultVersion, 1) == 1 && proto.Size(reply.GetAbout()) == 0 {
		var err error
		if list == nil {
			list, err = messages(ctx, charter)
		}
		if err != nil {
			workflow.GetLogger(ctx).Error("about not read for the reply", "error", err)
		}
		reply.About = unansweredAbout(list)
	}
	err := workflow.ExecuteActivity(Posting(ctx), ReplyName, reply).Get(ctx, nil)
	var app *temporal.ApplicationError
	if errors.As(err, &app) && routes.Code(app.Type()) == routes.CodeNotFound && reply.GetAbout().GetAnalysisId() != "" {
		return Feedback(fmt.Sprintf("about.analysisId %q names no Analysis: name one a member's about names, or leave about unset", reply.GetAbout().GetAnalysisId()))
	}
	if errors.As(err, &app) && slices.Contains(replyInvalid, routes.Code(app.Type())) {
		return Feedback(app.Message())
	}
	if errors.As(err, &app) && routes.Code(app.Type()) == routes.CodeAlreadyExists {
		workflow.GetLogger(ctx).Error("the answer lost its key to an earlier message", "inReplyTo", reply.GetInReplyTo())
		return nil
	}
	return Ends(err)
}

// messages reads the whole conversation.
func messages(ctx workflow.Context, charter *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
	var list *mcv1.AnalysisChatMessageList
	req := &mcv1.AnalysisChatMessageListRequest{TopicId: charter.GetTopicId(), AnalysisSpecId: charter.GetAnalysisSpecId()}
	err := workflow.ExecuteActivity(ctx, ListMessagesName, req).Get(ctx, &list)
	return list, err
}

// unanswered is why seq is no member message of list that no Agent message
// answers, "" when it is one.
func unanswered(list *mcv1.AnalysisChatMessageList, seq uint32) string {
	const set = "set inReplyTo to the seq of the newest member message the reply answers"
	if seq == 0 {
		return "inReplyTo is unset: " + set
	}
	member := false
	for _, m := range list.GetItems() {
		switch {
		case m.GetRole() == mcv1.AnalysisChatMessage_Agent && m.GetInReplyTo() == seq:
			return fmt.Sprintf("message %d already has a reply: answer one that has none, and %s", seq, set)
		case m.GetRole() == mcv1.AnalysisChatMessage_Member && m.GetSeq() == seq:
			member = true
		}
	}
	if !member {
		return fmt.Sprintf("inReplyTo %d names no member message: %s", seq, set)
	}
	return ""
}

// unansweredAbout is the about of the newest member message of list after the
// last Agent reply that has one, nil when none does.
func unansweredAbout(list *mcv1.AnalysisChatMessageList) *mcv1.AnalysisChatMessage_About {
	var replied, seq uint32
	var about *mcv1.AnalysisChatMessage_About
	for _, m := range list.GetItems() {
		switch {
		case m.GetRole() == mcv1.AnalysisChatMessage_Agent:
			replied = max(replied, m.GetSeq())
		case m.GetRole() == mcv1.AnalysisChatMessage_Member && m.GetSeq() > seq && proto.Size(m.GetAbout()) > 0:
			seq, about = m.GetSeq(), m.GetAbout()
		}
	}
	if seq < replied {
		return nil
	}
	return about
}

// checksProposals reports whether stats-run checks a proposal's plan in
// sandbox, a run that recorded planProposalChange at v.
func checksProposals(ctx workflow.Context, sandbox string, v workflow.Version) bool {
	if sandbox == RSandbox {
		return workflow.GetVersion(ctx, planProposalRChange, workflow.DefaultVersion, 1) >= 1
	}
	return v >= 2
}
