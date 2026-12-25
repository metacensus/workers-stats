package runchat

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/analysis"
)

const (
	// ConverseName is a member's agent session on a run: the API
	// signal-with-starts it, as run-chat/<topicId>/<runId>/<userId>, on each
	// of that member's messages there.
	ConverseName = "ConverseRun"
	// MessageSignalName takes a RunChatMessageListRequest whose after is the
	// seq before the new message.
	MessageSignalName = "message"
)

const (
	// signalsPerRun bounds history before continue-as-new.
	signalsPerRun = 100
	// replyPoll and replyWait pace a run past signalsPerRun waiting on the
	// answerer's reply, so continue-as-new cancels no answer unnoted.
	replyPoll = time.Minute
	replyWait = 30 * time.Minute
	// idleEnd is how long a session waits with no message before it completes
	// and cancels its answerer.
	idleEnd = 12 * time.Hour
)

// Converse is the ConverseRun workflow: it hands each new member message to
// one AnswerRun Operant, which replies itself. Its input names the run and
// member, after 0.
func Converse(ctx workflow.Context, key *mcv1.RunChatMessageListRequest) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5},
	})
	s := &session{key: key, seen: key.GetAfter()}
	// A continued run answers any message signalled while the last drained;
	// a read that fails here is only logged, since no one may be waiting.
	if s.seen > 0 {
		if fresh, err := s.fresh(ctx, s.seen); err != nil {
			workflow.GetLogger(ctx).Error("conversation not read on continuing", "error", err)
		} else {
			s.hand(ctx, fresh)
		}
	}
	signals := workflow.GetSignalChannel(ctx, MessageSignalName)
	received := 0
	waited := time.Duration(0)
	for {
		sel := workflow.NewSelector(ctx)
		sel.AddReceive(signals, func(ch workflow.ReceiveChannel, _ bool) {
			var in *mcv1.RunChatMessageListRequest
			ch.Receive(ctx, &in)
			received++
			s.answer(ctx, in.GetAfter())
		})
		if s.answerer != nil {
			sel.AddFuture(s.answerer, func(f workflow.Future) { s.ended(ctx, f.Get(ctx, nil)) })
		}
		sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
		polling := received >= signalsPerRun
		timerCtx, cancelTimer := workflow.WithCancel(ctx)
		if polling {
			sel.AddFuture(workflow.NewTimer(timerCtx, replyPoll), func(workflow.Future) { waited += replyPoll })
		}
		idle := false
		sel.AddFuture(workflow.NewTimer(timerCtx, idleEnd), func(workflow.Future) { idle = true })
		sel.Select(ctx)
		cancelTimer()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Completing cancels the answerer, so ended never runs and nothing
		// is posted; the next message starts a new run and answerer.
		if idle && signals.Len() == 0 {
			return nil
		}
		if polling && signals.Len() == 0 && s.drained(ctx, waited) {
			return workflow.NewContinueAsNewError(ctx, ConverseName, s.conversation(s.seen))
		}
	}
}

type session struct {
	// key names the run and member.
	key *mcv1.RunChatMessageListRequest
	// seen is the newest seq handed on; it rides continue-as-new as after.
	seen     uint32
	answerer workflow.ChildWorkflowFuture
}

// conversation is the request reading the member's messages after after.
func (s *session) conversation(after uint32) *mcv1.RunChatMessageListRequest {
	return &mcv1.RunChatMessageListRequest{TopicId: s.key.GetTopicId(), RunId: s.key.GetRunId(), UserId: s.key.GetUserId(), After: after}
}

// answer hands the answerer each member message after both after and the
// last it was handed, starting one if none runs, so a re-signal of a message
// already handed on is a no-op. Older messages reach it through the
// transcript Prepare stages. A read that fails is noted as the answer to the
// first seq fresh would have read; a seq that is no member message leaves the
// note refused, and only logged. A re-signal's failed read is only logged:
// its message was handed on, and the seq past it may be a message whose own
// signal is still to come, which the note would take the key of.
func (s *session) answer(ctx workflow.Context, after uint32) {
	fresh, err := s.fresh(ctx, after)
	if err != nil && after < s.seen {
		workflow.GetLogger(ctx).Error("conversation not read on a re-signal", "error", err)
		return
	}
	if err != nil {
		s.note(ctx, max(after, s.seen)+1, "conversation not read", err)
		return
	}
	s.hand(ctx, fresh)
}

// fresh reads the member messages after both after and the last handed on,
// oldest first.
func (s *session) fresh(ctx workflow.Context, after uint32) ([]*mcv1.RunChatMessage, error) {
	var list *mcv1.RunChatMessageList
	req := s.conversation(max(after, s.seen))
	if err := workflow.ExecuteActivity(ctx, ListMessagesName, req).Get(ctx, &list); err != nil {
		return nil, err
	}
	var fresh []*mcv1.RunChatMessage
	for _, m := range list.GetItems() {
		if m.GetSeq() > req.GetAfter() && m.GetRole() == mcv1.AnalysisChatMessage_Member {
			fresh = append(fresh, m)
		}
	}
	slices.SortFunc(fresh, func(a, b *mcv1.RunChatMessage) int { return cmp.Compare(a.GetSeq(), b.GetSeq()) })
	return fresh, nil
}

// hand hands the answerer fresh, each headed with its seq and followed by
// the cell it is about, starting one if none runs. A failure is noted as the
// answer to the newest of fresh.
func (s *session) hand(ctx workflow.Context, fresh []*mcv1.RunChatMessage) {
	if len(fresh) == 0 {
		return
	}
	newest := fresh[len(fresh)-1].GetSeq()
	if s.answerer == nil {
		if err := s.start(ctx, fresh[0].GetSeq()); err != nil {
			s.note(ctx, newest, "answerer not started", err)
			return
		}
	}
	for _, m := range fresh {
		text := fmt.Sprintf("[seq] %d\n\n%s%s", m.GetSeq(), m.GetText(), about(ctx, m.GetAbout()))
		in := &operantv1.MessageInput{From: m.GetUserId(), Text: text}
		if err := s.answerer.SignalChildWorkflow(ctx, operant.MessageSignalName, in).Get(ctx, nil); err != nil {
			s.note(ctx, newest, "message not handed on", err)
			return
		}
		s.seen = m.GetSeq()
	}
}

// about is the line naming the cell a message is about, "" for none.
func about(ctx workflow.Context, cell *mcv1.AnalysisCell) string {
	if proto.Size(cell) == 0 {
		return ""
	}
	data, err := protojson.Marshal(cell)
	named := new(bytes.Buffer)
	if err == nil {
		// protojson's spacing varies by build; a replay compares what is handed on.
		err = json.Compact(named, data)
	}
	if err != nil {
		workflow.GetLogger(ctx).Error("about not marshalled", "error", err)
		return ""
	}
	return "\n\n[about] " + named.String()
}

// start runs a new answerer, named for the first seq it answers. Continuing
// as new, or completing when idle, cancels it, and its cancellation releases
// its sandbox.
func (s *session) start(ctx workflow.Context, seq uint32) error {
	opts := workflow.ChildWorkflowOptions{
		WorkflowID:        fmt.Sprintf("%s/answer-%d", workflow.GetInfo(ctx).WorkflowExecution.ID, seq),
		ParentClosePolicy: enums.PARENT_CLOSE_POLICY_REQUEST_CANCEL,
	}
	child := workflow.ExecuteChildWorkflow(workflow.WithChildOptions(ctx, opts), AnswerName, s.conversation(0))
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
	s.note(ctx, s.seen, "answerer ended", err)
}

// note logs what went wrong and replies with the member's view of it as the
// answer to member message seq, which a real answer already holding it
// leaves unposted; with no seq it is only logged. The conversation goes on
// regardless.
func (s *session) note(ctx workflow.Context, seq uint32, what string, err error) {
	text, category := analysis.Note, ""
	if analysis.Spent(err) {
		text = analysis.SpentNote
	} else if c, ok := analysis.Refusal(err); ok {
		text, category = analysis.RefusedNote, c
	}
	workflow.GetLogger(ctx).Error(what, "error", err, "refusalCategory", category)
	if seq == 0 {
		return
	}
	reply := &mcv1.RunChatMessageReplyRequest{TopicId: s.key.GetTopicId(), RunId: s.key.GetRunId(), UserId: s.key.GetUserId(), Text: text, InReplyTo: seq}
	if err := workflow.ExecuteActivity(analysis.Posting(ctx), ReplyName, reply).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Error("failure note not posted", "error", err)
	}
}

// drained reports whether the run may continue as new: the answerer has
// replied, or waited is past replyWait, when the answer continuing as new
// cancels is noted.
func (s *session) drained(ctx workflow.Context, waited time.Duration) bool {
	if s.replied(ctx) {
		return true
	}
	if waited < replyWait {
		return false
	}
	s.note(ctx, s.seen, "answer cancelled by continue-as-new", fmt.Errorf("no reply in %v", replyWait))
	return true
}

// replied reports whether the answerer has replied since the newest member
// message it was handed, or none runs.
func (s *session) replied(ctx workflow.Context) bool {
	if s.answerer == nil || s.seen == 0 {
		return true
	}
	var list *mcv1.RunChatMessageList
	if err := workflow.ExecuteActivity(ctx, ListMessagesName, s.conversation(s.seen)).Get(ctx, &list); err != nil {
		return false
	}
	return slices.ContainsFunc(list.GetItems(), func(m *mcv1.RunChatMessage) bool { return m.GetRole() == mcv1.AnalysisChatMessage_Agent })
}
