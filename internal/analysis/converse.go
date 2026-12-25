package analysis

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
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"

	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// A spec's agent session: the API signal-with-starts it, as
// analysis-session/<analysisSpecId>, on each member message, with the
// workflow type its spec's sandbox names.
const (
	ConversePythonName = "ConverseSpecPython"
	ConverseRName      = "ConverseSpecR"
	// MessageSignalName takes an AnalysisChatMessageListRequest whose after is
	// the seq before the new messages.
	MessageSignalName = "message"
)

// Note is the member's whole view of a failure; its detail is logged.
const Note = "I stopped before answering. Send another message to try again."

// RefusedNote is Note for a refused turn.
const RefusedNote = "The model declined to answer that. Rewording the request may help; sending it again as it is will not."

// SpentNote is Note for a turn the agent's spent budget stopped.
const SpentNote = "The agent's budget is spent for now, so I can't answer. Try again later."

const (
	// signalsPerRun bounds history before continue-as-new.
	signalsPerRun = 100
	// replyPoll and replyWait pace a run past signalsPerRun waiting on the
	// answerer's reply, so continue-as-new cancels no answer in flight.
	replyPoll = time.Minute
	replyWait = 30 * time.Minute
	// idleEnd is how long a session waits with no message before it completes
	// and cancels its answerer. A quiet chat's model context leaves
	// Temporal's history the namespace's retention after it.
	idleEnd = 12 * time.Hour
	// noteDroppedChange gates noting the answer continue-as-new cancels, and
	// a continued run's reading what arrived as it continued.
	noteDroppedChange = "note-dropped-answer"
	// explainAboutChange gates appending the finding a message is about.
	explainAboutChange = "explain-about"
	// explainCellChange gates appending the run cell a message is about.
	explainCellChange = "explain-cell"
	// idleEndChange gates the session's ending when idle.
	idleEndChange = "idle-end"
	// replyKeyChange gates handing each message on with its seq, and keying
	// a failure note to the member message it answers.
	replyKeyChange = "reply-key"
)

// Conversation is a ConverseSpec workflow, which hands each new member
// message to one Operant, Answerer, that replies itself.
type Conversation struct {
	Name     string
	Answerer string
}

func (c Conversation) Register(w worker.WorkflowRegistry) {
	w.RegisterWorkflowWithOptions(c.run, workflow.RegisterOptions{Name: c.Name})
}

type session struct {
	Conversation
	spec *mcv1.AnalysisChatMessageListRequest
	// seen is the newest seq handed on; it rides continue-as-new as after.
	seen     uint32
	answerer workflow.ChildWorkflowFuture
	// noting is noteDroppedChange's: a continued run picks up what the last
	// left unhanded, and a run that continues as new notes an answer it
	// cancels.
	noting     bool
	replyKeyed bool
}

func (c Conversation) run(ctx workflow.Context, spec *mcv1.AnalysisChatMessageListRequest) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5},
	})
	s := &session{Conversation: c, spec: spec, seen: spec.GetAfter()}
	s.noting = workflow.GetVersion(ctx, noteDroppedChange, workflow.DefaultVersion, 1) == 1
	s.replyKeyed = workflow.GetVersion(ctx, replyKeyChange, workflow.DefaultVersion, 1) == 1
	ending := workflow.GetVersion(ctx, idleEndChange, workflow.DefaultVersion, 1) == 1
	// A continued run answers any message signalled while the last drained;
	// a read that fails here is only logged, since no one may be waiting.
	if s.noting && spec.GetAfter() > 0 {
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
			var in *mcv1.AnalysisChatMessageListRequest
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
		if ending {
			sel.AddFuture(workflow.NewTimer(timerCtx, idleEnd), func(workflow.Future) { idle = true })
		}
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
			next := &mcv1.AnalysisChatMessageListRequest{TopicId: spec.GetTopicId(), AnalysisSpecId: spec.GetAnalysisSpecId(), After: s.seen}
			return workflow.NewContinueAsNewError(ctx, c.Name, next)
		}
	}
}

// answer hands the answerer each member message after both after and the
// last it was handed, starting one if none runs. Older messages reach it
// through the transcript Prepare stages. A read that fails is noted as the
// answer to the first seq fresh would have read, which no answerer was
// handed; a seq that is no member message leaves the note refused, and only
// logged.
func (s *session) answer(ctx workflow.Context, after uint32) {
	fresh, err := s.fresh(ctx, after)
	if err != nil {
		s.note(ctx, max(after, s.seen)+1, "conversation not read", err)
		return
	}
	s.hand(ctx, fresh)
}

// fresh reads the member messages after both after and the last handed on,
// oldest first.
func (s *session) fresh(ctx workflow.Context, after uint32) ([]*mcv1.AnalysisChatMessage, error) {
	var list *mcv1.AnalysisChatMessageList
	req := &mcv1.AnalysisChatMessageListRequest{TopicId: s.spec.GetTopicId(), AnalysisSpecId: s.spec.GetAnalysisSpecId(), After: max(after, s.seen)}
	if err := workflow.ExecuteActivity(ctx, ListMessagesName, req).Get(ctx, &list); err != nil {
		return nil, err
	}
	var fresh []*mcv1.AnalysisChatMessage
	for _, m := range list.GetItems() {
		if m.GetSeq() > req.GetAfter() && m.GetRole() == mcv1.AnalysisChatMessage_Member {
			fresh = append(fresh, m)
		}
	}
	slices.SortFunc(fresh, func(a, b *mcv1.AnalysisChatMessage) int { return cmp.Compare(a.GetSeq(), b.GetSeq()) })
	return fresh, nil
}

// hand hands the answerer fresh, starting one if none runs. A failure is
// noted as the answer to the newest of fresh, which no answerer was handed.
func (s *session) hand(ctx workflow.Context, fresh []*mcv1.AnalysisChatMessage) {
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
		text := m.GetText()
		if s.replyKeyed {
			text = fmt.Sprintf("[seq] %d\n\n%s", m.GetSeq(), text)
		}
		in := &operantv1.MessageInput{From: m.GetUserId(), Text: text + s.explain(ctx, m.GetAbout())}
		if err := s.answerer.SignalChildWorkflow(ctx, operant.MessageSignalName, in).Get(ctx, nil); err != nil {
			s.note(ctx, newest, "message not handed on", err)
			return
		}
		s.seen = m.GetSeq()
	}
}

// explain is the block of the finding, or else the run cell, a message is
// about.
func (s *session) explain(ctx workflow.Context, about *mcv1.AnalysisChatMessage_About) string {
	cell, finding := about.GetCell(), about.GetAnalysisId() != ""
	switch {
	case finding:
		if workflow.GetVersion(ctx, explainAboutChange, workflow.DefaultVersion, 1) == workflow.DefaultVersion {
			return ""
		}
	case cell.GetRowId() != "" && cell.GetField() != "":
		if workflow.GetVersion(ctx, explainCellChange, workflow.DefaultVersion, 1) == workflow.DefaultVersion {
			return ""
		}
	default:
		return ""
	}
	data, err := protojson.Marshal(about)
	named := new(bytes.Buffer)
	if err == nil {
		// protojson's spacing varies by build; a replay compares what is handed on.
		err = json.Compact(named, data)
	}
	if err != nil {
		workflow.GetLogger(ctx).Error("about not marshalled", "error", err)
		return ""
	}
	text := "\n\n[about] " + named.String()
	if !finding {
		return text + s.explainCell(ctx, cell)
	}
	var analysis *mcv1.Analysis
	req := &mcv1.AnalysisGetRequest{TopicId: s.spec.GetTopicId(), AnalysisId: about.GetAnalysisId()}
	if err := workflow.ExecuteActivity(ctx, ReadAnalysisName, req).Get(ctx, &analysis); err != nil {
		workflow.GetLogger(ctx).Error("analysis not read for a message about it", "error", err)
		return text
	}
	block, err := explainBlock(analysis, about)
	if err != nil {
		workflow.GetLogger(ctx).Error("finding not staged for a message about it", "error", err)
		return text
	}
	return text + block
}

// explainCell is the block of the run cell a message is about, or "" when it
// cannot be read.
func (s *session) explainCell(ctx workflow.Context, cell *mcv1.AnalysisCell) string {
	var result *mcv1.Result
	req := &mcv1.AnalysisSpecGetRequest{TopicId: s.spec.GetTopicId(), AnalysisSpecId: s.spec.GetAnalysisSpecId()}
	if err := workflow.ExecuteActivity(readingRows(ctx), ReadCellName, req, cell).Get(ctx, &result); err != nil {
		workflow.GetLogger(ctx).Error("cell not read for a message about it", "error", err)
		return ""
	}
	block, err := cellBlock(result, cell)
	if err != nil {
		workflow.GetLogger(ctx).Error("cell not staged for a message about it", "error", err)
		return ""
	}
	return block
}

// start runs a new answerer, named for the first seq it answers. Continuing
// as new, or completing when idle, cancels it, and its cancellation releases
// its sandbox.
func (s *session) start(ctx workflow.Context, seq uint32) error {
	opts := workflow.ChildWorkflowOptions{
		WorkflowID:        fmt.Sprintf("%s/answer-%d", workflow.GetInfo(ctx).WorkflowExecution.ID, seq),
		ParentClosePolicy: enums.PARENT_CLOSE_POLICY_REQUEST_CANCEL,
	}
	charter := &mcv1.AnalysisChatMessageListRequest{TopicId: s.spec.GetTopicId(), AnalysisSpecId: s.spec.GetAnalysisSpecId()}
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
	s.note(ctx, s.seen, "answerer ended", err)
}

// note logs what went wrong and replies with the member's view of it as the
// answer to member message seq, which a real answer already holding it
// leaves unposted; with no seq it is only logged. The conversation goes on
// regardless.
func (s *session) note(ctx workflow.Context, seq uint32, what string, err error) {
	text, category := Note, ""
	if Spent(err) {
		text = SpentNote
	} else if c, ok := Refusal(err); ok {
		text, category = RefusedNote, c
	}
	workflow.GetLogger(ctx).Error(what, "error", err, "refusalCategory", category)
	reply := &mcv1.AnalysisChatMessageReplyRequest{TopicId: s.spec.GetTopicId(), AnalysisSpecId: s.spec.GetAnalysisSpecId(), Text: text}
	if s.replyKeyed {
		if seq == 0 {
			return
		}
		reply.InReplyTo = seq
	}
	if err := workflow.ExecuteActivity(Posting(ctx), ReplyName, reply).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Error("failure note not posted", "error", err)
	}
}

// Refusal reports whether err is the model's refusal, and its category:
// empty when the response names none or the refusal predates the library
// carrying it.
func Refusal(err error) (string, bool) {
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != "Refusal" {
		return "", false
	}
	var r agent.Refusal
	_ = app.Details(&r) //nolint:errcheck // a refusal without details is still a refusal, its category empty.
	return r.Category, true
}

// spendLimit is the type of the non-retryable ApplicationError the agent
// library fails a model call with when the organization's spend limit is
// reached; the library exports no name for it, so it is matched by its type.
const spendLimit = "SpendLimit"

// Spent reports whether err is the agent's spent budget.
func Spent(err error) bool {
	var app *temporal.ApplicationError
	return errors.As(err, &app) && app.Type() == spendLimit
}

// drained reports whether the run may continue as new: the answerer has
// replied, or waited is past replyWait, when the answer continuing as new
// cancels is noted. An answer posting as the note does can lose to it, the
// note then holding its message: that takes no reply in replyWait and then
// one in that moment, and is accepted.
func (s *session) drained(ctx workflow.Context, waited time.Duration) bool {
	if !s.noting {
		return waited >= replyWait || s.replied(ctx)
	}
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
	var list *mcv1.AnalysisChatMessageList
	req := &mcv1.AnalysisChatMessageListRequest{TopicId: s.spec.GetTopicId(), AnalysisSpecId: s.spec.GetAnalysisSpecId(), After: s.seen}
	if err := workflow.ExecuteActivity(ctx, ListMessagesName, req).Get(ctx, &list); err != nil {
		return false
	}
	return slices.ContainsFunc(list.GetItems(), func(m *mcv1.AnalysisChatMessage) bool { return m.GetRole() == mcv1.AnalysisChatMessage_Agent })
}
