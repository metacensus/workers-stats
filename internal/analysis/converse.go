package analysis

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// A spec's agent session: the API signal-with-starts it, as
// analysis-session/<analysisSpecId>, on each member message, with the
// workflow type its spec's sandbox names.
const (
	ConversePythonName = "ConverseSpecPython"
	ConverseRName      = "ConverseSpecR"
	// MessageSignalName takes an AnalysisMessageListRequest whose after is
	// the seq before the new messages.
	MessageSignalName = "message"
)

const (
	// signalsPerRun bounds history before continue-as-new.
	signalsPerRun = 100
	// replyPoll and replyWait pace a run past signalsPerRun waiting on the
	// answerer's reply, so continue-as-new cancels no answer in flight.
	replyPoll = time.Minute
	replyWait = 30 * time.Minute
	// noteMax is the most of a failure a note quotes.
	noteMax = 300
)

// Conversation is a ConverseSpec workflow, which hands each new member
// message to one long-lived Operant, Answerer, that replies itself.
type Conversation struct {
	Name     string
	Answerer string
}

func (c Conversation) Register(w worker.WorkflowRegistry) {
	w.RegisterWorkflowWithOptions(c.run, workflow.RegisterOptions{Name: c.Name})
}

type session struct {
	Conversation
	spec *mcv1.AnalysisMessageListRequest
	// seen is the newest seq handed on; it rides continue-as-new as after.
	seen     uint32
	answerer workflow.ChildWorkflowFuture
}

func (c Conversation) run(ctx workflow.Context, spec *mcv1.AnalysisMessageListRequest) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5},
	})
	s := &session{Conversation: c, spec: spec, seen: spec.GetAfter()}
	signals := workflow.GetSignalChannel(ctx, MessageSignalName)
	received := 0
	waited := time.Duration(0)
	for {
		sel := workflow.NewSelector(ctx)
		sel.AddReceive(signals, func(ch workflow.ReceiveChannel, _ bool) {
			var in *mcv1.AnalysisMessageListRequest
			ch.Receive(ctx, &in)
			received++
			s.answer(ctx, in.GetAfter())
		})
		if s.answerer != nil {
			sel.AddFuture(s.answerer, func(f workflow.Future) { s.ended(ctx, f.Get(ctx, nil)) })
		}
		sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
		polling := received >= signalsPerRun
		if polling {
			sel.AddFuture(workflow.NewTimer(ctx, replyPoll), func(workflow.Future) { waited += replyPoll })
		}
		sel.Select(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if polling && signals.Len() == 0 && (waited >= replyWait || s.replied(ctx)) {
			next := &mcv1.AnalysisMessageListRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetAnalysisSpecId(), After: s.seen}
			return workflow.NewContinueAsNewError(ctx, c.Name, next)
		}
	}
}

// answer hands the answerer each member message after both after and the
// last it was handed, starting one if none runs. Older messages reach it
// through the transcript Prepare stages.
func (s *session) answer(ctx workflow.Context, after uint32) {
	var list *mcv1.AnalysisMessageList
	req := &mcv1.AnalysisMessageListRequest{TopicId: s.spec.GetTopicId(), AnalysisSpecId: s.spec.GetAnalysisSpecId(), After: max(after, s.seen)}
	if err := workflow.ExecuteActivity(ctx, ListMessagesName, req).Get(ctx, &list); err != nil {
		s.note(ctx, "I could not read the conversation", err)
		return
	}
	var fresh []*mcv1.AnalysisMessage
	for _, m := range list.GetItems() {
		if m.GetSeq() > req.GetAfter() && m.GetRole() == mcv1.AnalysisMessage_Member {
			fresh = append(fresh, m)
		}
	}
	slices.SortFunc(fresh, func(a, b *mcv1.AnalysisMessage) int { return cmp.Compare(a.GetSeq(), b.GetSeq()) })
	if len(fresh) == 0 {
		return
	}
	if s.answerer == nil {
		if err := s.start(ctx, fresh[0].GetSeq()); err != nil {
			s.note(ctx, "I could not start", err)
			return
		}
	}
	for _, m := range fresh {
		in := &operantv1.MessageInput{From: m.GetUserId(), Text: m.GetText()}
		if err := s.answerer.SignalChildWorkflow(ctx, operant.MessageSignalName, in).Get(ctx, nil); err != nil {
			s.note(ctx, "I could not read your message", err)
			return
		}
		s.seen = m.GetSeq()
	}
}

// start runs a new answerer, named for the first seq it answers. Continuing
// as new cancels it, and its cancellation releases its sandbox.
func (s *session) start(ctx workflow.Context, seq uint32) error {
	opts := workflow.ChildWorkflowOptions{
		WorkflowID:        fmt.Sprintf("%s/answer-%d", workflow.GetInfo(ctx).WorkflowExecution.ID, seq),
		ParentClosePolicy: enums.PARENT_CLOSE_POLICY_REQUEST_CANCEL,
	}
	charter := &mcv1.AnalysisMessageListRequest{TopicId: s.spec.GetTopicId(), AnalysisSpecId: s.spec.GetAnalysisSpecId()}
	child := workflow.ExecuteChildWorkflow(workflow.WithChildOptions(ctx, opts), s.Answerer, charter)
	if err := child.GetChildWorkflowExecution().Get(ctx, nil); err != nil {
		return err
	}
	s.answerer = child
	return nil
}

// ended notes an answerer that stopped; the next message starts another.
func (s *session) ended(ctx workflow.Context, err error) {
	s.answerer = nil
	if err == nil {
		err = errors.New("it ended")
	}
	s.note(ctx, "I stopped before answering", err)
}

// note replies with what went wrong; the conversation goes on regardless.
func (s *session) note(ctx workflow.Context, what string, err error) {
	reply := &mcv1.AnalysisMessageReplyRequest{
		TopicId: s.spec.GetTopicId(), AnalysisSpecId: s.spec.GetAnalysisSpecId(),
		Text: fmt.Sprintf("%s: %s. Send another message to try again.", what, short(err)),
	}
	if err := workflow.ExecuteActivity(ctx, ReplyName, reply).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Error("failure note not posted", "error", err)
	}
}

// replied reports whether the answerer has replied since the newest member
// message it was handed, or none runs.
func (s *session) replied(ctx workflow.Context) bool {
	if s.answerer == nil || s.seen == 0 {
		return true
	}
	var list *mcv1.AnalysisMessageList
	req := &mcv1.AnalysisMessageListRequest{TopicId: s.spec.GetTopicId(), AnalysisSpecId: s.spec.GetAnalysisSpecId(), After: s.seen}
	if err := workflow.ExecuteActivity(ctx, ListMessagesName, req).Get(ctx, &list); err != nil {
		return false
	}
	return slices.ContainsFunc(list.GetItems(), func(m *mcv1.AnalysisMessage) bool { return m.GetRole() == mcv1.AnalysisMessage_Agent })
}

// short is err's own message, the root's where it wraps an
// ApplicationError, cut to noteMax.
func short(err error) string {
	why := err.Error()
	var app *temporal.ApplicationError
	if errors.As(err, &app) {
		why = app.Message()
	}
	if len(why) <= noteMax {
		return why
	}
	cut := noteMax
	for cut > 0 && !utf8.RuneStart(why[cut]) {
		cut--
	}
	return why[:cut] + "…"
}
