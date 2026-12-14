package analysis

import (
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// The Operants that answer a spec's conversation, one per sandbox. A
// ConverseSpec workflow starts one and sends it each member message.
const (
	AnswerPythonName = "AnswerSpecPython"
	AnswerRName      = "AnswerSpecR"
)

// What prepareAnswer stages, under /workspace.
const (
	SpecFile     = "spec.json"
	MessagesFile = "messages.json"
	// artifactMax is the most of one artifact a reply carries.
	artifactMax = 64 << 10
)

// replyInvalid is the codes of ReplyAnalysisMessage's refusals of the reply
// itself: 400 message_invalid and 422 invalid_content.
var replyInvalid = []string{"message_invalid", "invalid_content"}

// once runs an activity a single time: a reply posted twice is seen twice.
func once(ctx workflow.Context) workflow.Context {
	opts := workflow.GetActivityOptions(ctx)
	opts.RetryPolicy = &temporal.RetryPolicy{MaximumAttempts: 1}
	return workflow.WithActivityOptions(ctx, opts)
}

//go:embed answer.md
var answerPrompt string

// Answerer is the Operant that answers a spec's conversation in sandbox.
func Answerer(name, sandbox string) operant.Operant[*mcv1.AnalysisMessageListRequest, *mcv1.AnalysisMessageReplyRequest] {
	return operant.Operant[*mcv1.AnalysisMessageListRequest, *mcv1.AnalysisMessageReplyRequest]{
		Name: name,
		Agent: agent.Def{
			Provider: "anthropic",
			Model:    "claude-opus-5-5",
			Sandbox:  sandbox,
			Tools:    []agent.Toolset{agent.Command, agent.Filesystem},
			Prompt: agent.Prompt{
				Fixed:   answerPrompt,
				Charter: "Answer the newest member messages in the conversation on analysis spec {{.AnalysisSpecId}} of topic {{.TopicId}}.",
			},
		},
		Prepare: prepareAnswer,
		After:   afterAnswer,
	}
}

// prepareAnswer stages the spec's latest revision and its conversation so
// far. It overwrites both, so it runs again on each new sandbox.
func prepareAnswer(ctx workflow.Context, charter *mcv1.AnalysisMessageListRequest, sandbox *sandboxv1.Handle) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	var spec *mcv1.AnalysisSpec
	read := &mcv1.AnalysisSpecGetRequest{TopicId: charter.GetTopicId(), AnalysisSpecId: charter.GetAnalysisSpecId()}
	if err := workflow.ExecuteActivity(ctx, ReadSpecName, read).Get(ctx, &spec); err != nil {
		return err
	}
	var messages *mcv1.AnalysisMessageList
	list := &mcv1.AnalysisMessageListRequest{TopicId: charter.GetTopicId(), AnalysisSpecId: charter.GetAnalysisSpecId()}
	if err := workflow.ExecuteActivity(ctx, ListMessagesName, list).Get(ctx, &messages); err != nil {
		return err
	}
	staged := map[string]proto.Message{SpecFile: spec, MessagesFile: messages}
	// One at a time: each Put rides in the workflow task's request.
	for _, path := range []string{SpecFile, MessagesFile} {
		data, err := protojson.MarshalOptions{Multiline: true}.Marshal(staged[path])
		if err != nil {
			return err
		}
		if err := handle.Put(ctx, sandbox, path, data); err != nil {
			return err
		}
	}
	return nil
}

// afterAnswer posts the agent's reply, each artifact it names appended as
// text, read here before the sandbox is released. An artifact it cannot read
// or a reply cannot carry, and a reply the API calls invalid, are feedback to
// the agent. The reply posts at most once: any other failure ends the
// Operant, and the session notes it.
func afterAnswer(ctx workflow.Context, charter *mcv1.AnalysisMessageListRequest, result *operant.Result[*mcv1.AnalysisMessageReplyRequest], sandbox *sandboxv1.Handle) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	reply := proto.Clone(result.Output).(*mcv1.AnalysisMessageReplyRequest)
	reply.TopicId, reply.AnalysisSpecId = charter.GetTopicId(), charter.GetAnalysisSpecId()
	var text strings.Builder
	text.WriteString(reply.GetText())
	for _, path := range result.Artifacts {
		data, err := handle.Get(ctx, sandbox, path)
		if err != nil {
			return feedback(fmt.Sprintf("%s could not be read: %v. Name only files this sandbox holds, or [] for none", path, err))
		}
		if !utf8.Valid(data) || len(data) > artifactMax {
			return feedback(fmt.Sprintf("%s is not text a reply can carry: name only text artifacts under %d KiB, or describe it in the reply", path, artifactMax>>10))
		}
		fmt.Fprintf(&text, "\n\n%s:\n```\n%s\n```", path, strings.TrimRight(string(data), "\n"))
	}
	reply.Text = text.String()
	if strings.TrimSpace(reply.Text) == "" {
		return feedback("the reply has no text")
	}
	err := workflow.ExecuteActivity(once(ctx), ReplyName, reply).Get(ctx, nil)
	var app *temporal.ApplicationError
	if errors.As(err, &app) && slices.Contains(replyInvalid, app.Type()) {
		return feedback(app.Message())
	}
	return ends(err)
}
