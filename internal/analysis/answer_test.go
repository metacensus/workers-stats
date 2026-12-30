package analysis

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	sandboxmocks "github.com/metacensus/library-agents/mocks/sandbox/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/workers-stats/internal/api"
)

var conversation = &mcv1.AnalysisChatMessageListRequest{TopicId: "topic:bcg", AnalysisSpecId: "analysisspec:bcg"}

func TestPrepareAnswer(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	store := newStaging(env)
	files := map[string][]byte{SpecFile: []byte(`{"revision": 4}`), MessagesFile: []byte(`{"items": []}`)}
	register(env, StageAnswerName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) ([]Staged, error) {
		require.True(t, proto.Equal(conversation, in), "staged for %v", in)
		return store.stage(files, SpecFile, MessagesFile), nil
	})

	env.ExecuteWorkflow(func(ctx workflow.Context) error { return prepareAnswer(ctx, conversation, sandbox) })

	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []string{SpecFile, MessagesFile}, store.order)
	require.Equal(t, files, store.fetched)
}

// TestPrepareAnswer_ByPut replays runs from before stageByURLChange, which
// put the files through the sandbox's handle.
func TestPrepareAnswer_ByPut(t *testing.T) {
	tests := []struct {
		name string
		// before replays a run from before ReadTranscript.
		before   bool
		wantRead string
	}{
		{name: "success - the transcript ReadTranscript answers is staged", wantRead: TranscriptName},
		{name: "success - a run from before ReadTranscript lists the messages itself", before: true, wantRead: ListMessagesName},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.OnGetVersion(stageByURLChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			register(env, ReadSpecName, func(_ context.Context, in *mcv1.AnalysisSpecGetRequest) (*mcv1.AnalysisSpec, error) {
				require.Zero(t, in.GetRevision())
				return &mcv1.AnalysisSpec{Id: in.GetAnalysisSpecId(), Revision: 4}, nil
			})
			list := &mcv1.AnalysisChatMessageList{Items: []*mcv1.AnalysisChatMessage{{Seq: 1, Text: "why RR?"}}}
			transcript, err := Pretty(list)
			require.NoError(t, err)
			var read []string
			register(env, ListMessagesName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				require.Zero(t, in.GetAfter())
				read = append(read, ListMessagesName)
				return list, nil
			})
			register(env, TranscriptName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) ([]byte, error) {
				require.Zero(t, in.GetAfter())
				read = append(read, TranscriptName)
				return transcript, nil
			})
			if tt.before {
				env.OnGetVersion(transcriptChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			var put []string
			staged := map[string][]byte{}
			register(env, sandboxv1.PutFileActivityName, func(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
				put = append(put, in.GetPath())
				staged[in.GetPath()] = in.GetData()
				return &sandboxv1.PutFileResult{}, nil
			})

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return prepareAnswer(ctx, conversation, sandbox) })

			require.NoError(t, env.GetWorkflowError())
			require.Equal(t, []string{tt.wantRead}, read)
			require.Equal(t, []string{SpecFile, MessagesFile}, put)
			require.Equal(t, string(transcript), string(staged[MessagesFile]))
		})
	}
}

// prepareAnswer run again overwrites what it staged before with the spec's
// latest revision; TestPrepareWarm holds that a warm wake runs it.
func TestPrepareAnswer_AgainStagesTheLatestRevision(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	store := newStaging(env)
	revision := uint32(3)
	register(env, StageAnswerName, func(context.Context, *mcv1.AnalysisChatMessageListRequest) ([]Staged, error) {
		revision++
		spec, err := Pretty(&mcv1.AnalysisSpec{Id: conversation.GetAnalysisSpecId(), Revision: revision})
		require.NoError(t, err)
		return store.stage(map[string][]byte{SpecFile: spec, MessagesFile: []byte("{}")}, SpecFile, MessagesFile), nil
	})

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		if err := prepareAnswer(ctx, conversation, sandbox); err != nil {
			return err
		}
		return prepareAnswer(ctx, conversation, sandbox)
	})

	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []string{SpecFile, MessagesFile, SpecFile, MessagesFile}, store.order)
	spec := &mcv1.AnalysisSpec{}
	require.NoError(t, protojson.Unmarshal(store.fetched[SpecFile], spec))
	require.Equal(t, uint32(5), spec.GetRevision())
}

func TestReadTranscript_TheNewestMessagesThatFit(t *testing.T) {
	// Twenty messages of 100 KiB each: about twice what a file may move.
	list := &mcv1.AnalysisChatMessageList{}
	for seq := uint32(1); seq <= 20; seq++ {
		list.Items = append(list.Items, &mcv1.AnalysisChatMessage{Seq: seq, Role: mcv1.AnalysisChatMessage_Member, Text: strings.Repeat("x", 100<<10)})
	}
	body, err := protojson.Marshal(list)
	require.NoError(t, err)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	defer s.Close()
	path := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(path, []byte("t"), 0o600))
	a := &Activities{API: &api.Client{BaseURL: s.URL, TokenFile: path, HTTP: s.Client()}}

	got, err := a.ReadTranscript(context.Background(), conversation)

	require.NoError(t, err)
	require.LessOrEqual(t, len(got), handle.MaxFileBytes)
	staged := &mcv1.AnalysisChatMessageList{}
	require.NoError(t, protojson.Unmarshal(got, staged))
	var seqs []uint32
	for _, m := range staged.GetItems() {
		seqs = append(seqs, m.GetSeq())
	}
	require.Equal(t, []uint32{11, 12, 13, 14, 15, 16, 17, 18, 19, 20}, seqs)
}

func TestAfterAnswer(t *testing.T) {
	tests := []struct {
		name      string
		text      string
		artifacts map[string]string
		// missing names an artifact the sandbox does not hold, or getErr
		// fails reading it.
		missing  string
		getErr   error
		about    *mcv1.AnalysisChatMessage_About
		proposal *mcv1.AnalysisChatMessage_Proposal
		// unchecked replays a run from before proposals were held to Plan.
		unchecked bool
		// unmeasured replays one from before proposalMeasureChange.
		unmeasured bool
		// unkept replays one from before proposalLeftOutChange.
		unkept bool
		// unadjusted replays one from before proposalAdjustmentChange.
		unadjusted bool
		// sandbox is the answerer's, PythonSandbox when unset.
		sandbox string
		// checked: stats-run checks the proposal's plan and exits with
		// checkExit.
		checked   bool
		checkExit int32
		// version replays a run that recorded planProposalChange at it;
		// rBefore one in RSandbox from before planProposalRChange.
		version      workflow.Version
		rBefore      bool
		replyErr     error
		wantText     string
		wantFeedback string
		noFeedback   string // not in the feedback
		wantEnds     string
		wantPosts    int
	}{
		{
			name:      "success - the reply posted with its artifacts' text",
			text:      "Pooled RR is 0.49.",
			artifacts: map[string]string{"/workspace/out/table.txt": "a 1\nb 2\n"},
			wantText:  "Pooled RR is 0.49.\n\n/workspace/out/table.txt:\n```\na 1\nb 2\n```",
			wantPosts: 1,
		},
		{
			name:         "error - a binary artifact is feedback",
			text:         "See the plot.",
			artifacts:    map[string]string{"/workspace/out/forest.png": "\x89PNG\xff"},
			wantFeedback: "/workspace/out/forest.png is not text a reply can carry",
		},
		{
			name:         "error - an artifact the sandbox does not hold is feedback",
			text:         "See the table.",
			missing:      "/workspace/out/table.txt",
			wantFeedback: "/workspace/out/table.txt could not be read",
		},
		{
			name:     "error - an artifact the sandbox cannot be reached for ends the Operant",
			text:     "See the table.",
			missing:  "/workspace/out/table.txt",
			getErr:   errors.New("sandbox unreachable"),
			wantEnds: "sandbox unreachable",
		},
		{
			name: "success - a proposal whose plan reads the staged rows, which stats-run accepts, posts with its reasons",
			text: "x",
			proposal: &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{
				Step: "s1", Call: "effect_sizes", Params: []*mcv1.AnalysisStep_Param{{Name: "input", Value: rowsInput}},
			}}},
			checked:   true,
			wantText:  "x",
			wantPosts: 1,
		},
		{
			name: "success - a run from before the check posts a proposal as it did",
			text: "x",
			proposal: &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{
				Step: "s1", Call: "effect_sizes", Params: []*mcv1.AnalysisStep_Param{{Name: "input", Value: "studies.csv"}},
			}}},
			unchecked: true,
			wantText:  "x",
			wantPosts: 1,
		},
		{
			name:      "success - in stats-r, a proposal stats-run accepts posts",
			text:      "x",
			proposal:  &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{Step: "s1", Call: "pool"}}},
			sandbox:   RSandbox,
			checked:   true,
			wantText:  "x",
			wantPosts: 1,
		},
		{
			name:      "success - a run that recorded the Plan check alone posts without stats-run",
			text:      "x",
			proposal:  &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{Step: "s1", Call: "pool"}}},
			version:   1,
			wantText:  "x",
			wantPosts: 1,
		},
		{
			name:      "success - a run in stats-r from before its stats-run check posts without it",
			text:      "x",
			proposal:  &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{Step: "s1", Call: "pool"}}},
			sandbox:   RSandbox,
			rBefore:   true,
			wantText:  "x",
			wantPosts: 1,
		},
		{
			name:      "error - stats-run failing other than by refusal ends the Operant",
			text:      "x",
			proposal:  &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{Step: "s1", Call: "pool"}}},
			checked:   true,
			checkExit: 127,
			wantEnds:  "stats-run --check",
		},
		{
			name:         "error - a proposal stats-run refuses is feedback",
			text:         "x",
			proposal:     &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{Step: "s1", Call: "effect_size_2proportions"}}},
			checked:      true,
			checkExit:    1,
			wantFeedback: "stats-run refused the proposal's plan:\nstats-run: step 's1': unknown call",
		},
		{
			name:         "error - in stats-r, a proposal stats-run refuses is feedback",
			text:         "x",
			proposal:     &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{Step: "s1", Call: "effect_size_2proportions"}}},
			sandbox:      RSandbox,
			checked:      true,
			checkExit:    1,
			wantFeedback: "stats-run refused the proposal's plan:\nstats-run: step 's1': unknown call",
		},
		{
			name: "error - a proposal whose plan reads another input than the staged rows is feedback",
			text: "x",
			proposal: &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{
				Step: "s1", Call: "effect_sizes", Params: []*mcv1.AnalysisStep_Param{{Name: "input", Value: "studies.csv"}},
			}}},
			wantFeedback: "step s1 of the plan reads studies.csv, which is not the studies' rows. An effect_sizes step reads " + rowsInput,
		},
		{
			name: "error - a proposal whose plan is over the size an analysis holds is feedback without the rows hint",
			text: "x",
			proposal: &mcv1.AnalysisChatMessage_Proposal{Plan: []*mcv1.AnalysisStep{{
				Step: "s1", Call: "effect_sizes", Why: strings.Repeat("x", handle.MaxFileBytes),
			}}},
			wantFeedback: "the proposal's plan: the plan is ",
			noFeedback:   "An effect_sizes step reads",
		},
		{
			name: "error - a proposal whose plan computes another measure than its selection's is feedback",
			text: "x",
			proposal: &mcv1.AnalysisChatMessage_Proposal{
				Selection: &mcv1.AnalysisSelection{Measure: mcv1.AnalysisMeasure_OddsRatio},
				Plan:      effectSizes("risk_ratio"),
			},
			wantFeedback: "the proposal: step s1 of the plan computes the risk ratio, but the measure is set to odds ratio",
		},
		{
			name: "success - a run from before proposals were held to their measure posts one as it did",
			text: "x",
			proposal: &mcv1.AnalysisChatMessage_Proposal{
				Selection: &mcv1.AnalysisSelection{Measure: mcv1.AnalysisMeasure_OddsRatio},
				Plan:      effectSizes("risk_ratio"),
			},
			unmeasured: true,
			checked:    true,
			wantText:   "x",
			wantPosts:  1,
		},
		{
			name:         "error - a proposal whose plan marks an excluded study's row is feedback",
			text:         "x",
			proposal:     marking(exclude("paper-a")),
			wantFeedback: "the proposal: step s2 of the plan marks row a-exp as not poolable, but the spec leaves out its study, paper-a",
		},
		{
			name:         "error - a proposal whose plan marks the row of an overlap's dropped paper is feedback",
			text:         "x",
			proposal:     marking(overlap("paper-b", "paper-a")),
			wantFeedback: "the proposal: step s2 of the plan marks row a-exp as not poolable, but the spec leaves out its study, paper-a",
		},
		{
			name:      "success - a proposal whose plan marks a study it keeps posts",
			text:      "x",
			proposal:  marking(overlap("paper-a", "paper-b")),
			checked:   true,
			wantText:  "x",
			wantPosts: 1,
		},
		{
			name:      "success - a run from before proposals were held to the studies they keep posts one as it did",
			text:      "x",
			proposal:  marking(exclude("paper-a")),
			unkept:    true,
			checked:   true,
			wantText:  "x",
			wantPosts: 1,
		},
		{
			name: "error - a proposal whose plan marks rows as mixing adjusted ratios under counts is feedback",
			text: "x",
			proposal: &mcv1.AnalysisChatMessage_Proposal{
				Selection: countsSpec().GetSelection(), Plan: marked("mixed_adjustment"),
			},
			wantFeedback: "the proposal: step s2 of the plan sets rows aside as mixing adjusted and unadjusted ratios",
		},
		{
			name: "success - a run from before proposals were held to their counts posts one as it did",
			text: "x",
			proposal: &mcv1.AnalysisChatMessage_Proposal{
				Selection: countsSpec().GetSelection(), Plan: marked("mixed_adjustment"),
			},
			unadjusted: true,
			checked:    true,
			wantText:   "x",
			wantPosts:  1,
		},
		{
			name:         "error - a 400 message_invalid is feedback",
			text:         "x",
			replyErr:     temporal.NewNonRetryableApplicationError("400 message_invalid: proposal base", "message_invalid", nil),
			wantFeedback: "400 message_invalid: proposal base",
			wantPosts:    1,
		},
		{
			name:         "error - a 422 invalid_content is feedback",
			text:         "x",
			replyErr:     temporal.NewNonRetryableApplicationError("422 invalid_content: text", "invalid_content", nil),
			wantFeedback: "422 invalid_content: text",
			wantPosts:    1,
		},
		{
			name:         "error - a 404 of the about's Analysis is feedback",
			text:         "x",
			about:        &mcv1.AnalysisChatMessage_About{AnalysisId: "analysisspec:bcg"},
			replyErr:     temporal.NewNonRetryableApplicationError("404 not_found: analysis", "not_found", nil),
			wantFeedback: `about.analysisId "analysisspec:bcg" names no Analysis`,
			wantPosts:    1,
		},
		{
			name:      "error - a 404 of a reply with no about ends the Operant",
			text:      "x",
			replyErr:  temporal.NewNonRetryableApplicationError("404 not_found: spec", "not_found", nil),
			wantEnds:  "404 not_found: spec",
			wantPosts: 1,
		},
		{
			name:         "error - a 409 stale_revision of the proposal is feedback",
			text:         "x",
			replyErr:     temporal.NewNonRetryableApplicationError("409 stale_revision: base 3", "stale_revision", nil),
			wantFeedback: "409 stale_revision: base 3",
			wantPosts:    1,
		},
		{
			name:         "error - a 409 sandbox_changed of the proposal is feedback",
			text:         "x",
			replyErr:     temporal.NewNonRetryableApplicationError("409 sandbox_changed: Unspecified", "sandbox_changed", nil),
			wantFeedback: "409 sandbox_changed: Unspecified",
			wantPosts:    1,
		},
		{
			name:      "error - a 403 ends the Operant",
			text:      "x",
			replyErr:  temporal.NewNonRetryableApplicationError("403 not_member: no", "not_member", nil),
			wantEnds:  "403 not_member: no",
			wantPosts: 1,
		},
		{
			name:      "error - a reply that fails past its retries ends the Operant",
			text:      "x",
			replyErr:  errors.New("connection reset"),
			wantEnds:  "connection reset",
			wantPosts: 5,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			var posted []*mcv1.AnalysisChatMessageReplyRequest
			register(env, ReplyName, func(_ context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
				posted = append(posted, in)
				return &mcv1.AnalysisChatMessage{}, tt.replyErr
			})
			register(env, ListMessagesName, func(context.Context, *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				return &mcv1.AnalysisChatMessageList{Items: []*mcv1.AnalysisChatMessage{{Seq: 1, Role: mcv1.AnalysisChatMessage_Member}}}, nil
			})
			register(env, sandboxv1.GetFileActivityName, func(_ context.Context, in *sandboxv1.GetFileInput) (*sandboxv1.GetFileResult, error) {
				data, ok := tt.artifacts[in.GetPath()]
				if !ok && tt.getErr != nil {
					return nil, tt.getErr
				}
				if !ok {
					return nil, temporal.NewNonRetryableApplicationError("no such file", "NotFound", nil)
				}
				return &sandboxv1.GetFileResult{Data: []byte(data)}, nil
			})
			paths := []string{}
			for p := range tt.artifacts {
				paths = append(paths, p)
			}
			if tt.missing != "" {
				paths = append(paths, tt.missing)
			}
			result := &operant.Result[*mcv1.AnalysisChatMessageReplyRequest]{Output: &mcv1.AnalysisChatMessageReplyRequest{TopicId: "other", Text: tt.text, About: tt.about, Proposal: tt.proposal, InReplyTo: 1}, Artifacts: paths}

			var checked []byte
			register(env, sandboxv1.PutFileActivityName, func(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
				require.Equal(t, ProposalFile, in.GetPath())
				checked = in.GetData()
				return &sandboxv1.PutFileResult{}, nil
			})
			commands := sandboxmocks.NewMockCommandsActivities(t)
			sandboxv1.RegisterCommandsActivities(env, commands)
			if tt.version != 0 {
				env.OnGetVersion(planProposalChange, workflow.DefaultVersion, 2).Return(tt.version)
			}
			if tt.unmeasured {
				env.OnGetVersion(proposalMeasureChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			if tt.unkept {
				env.OnGetVersion(proposalLeftOutChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			if tt.unadjusted {
				env.OnGetVersion(proposalAdjustmentChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			if tt.rBefore {
				env.OnGetVersion(planProposalRChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			if tt.checked {
				commands.EXPECT().Run(mock.Anything, mock.MatchedBy(func(in *sandboxv1.RunInput) bool { return in.GetArgs().GetCommand() == checkProposal })).
					Return(&sandboxv1.RunResult{State: &execdv1.State{Status: execdv1.Status_STATUS_EXITED, Exit: tt.checkExit}, Output: "stats-run: step 's1': unknown call"}, nil).Once()
			}
			if tt.unchecked {
				env.OnGetVersion(planProposalChange, workflow.DefaultVersion, 2).Return(workflow.DefaultVersion)
			}
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return afterAnswer(ctx, conversation, result, sandbox, cmp.Or(tt.sandbox, PythonSandbox))
			})
			err := env.GetWorkflowError()

			require.Len(t, posted, tt.wantPosts)
			if tt.checked {
				want, err := Plan(tt.proposal.GetPlan())
				require.NoError(t, err)
				require.Equal(t, string(want), string(checked))
			}
			var app *temporal.ApplicationError
			switch {
			case tt.wantFeedback != "":
				require.ErrorAs(t, err, &app)
				require.Equal(t, "FindingsRefused", app.Type())
				require.Contains(t, app.Message(), tt.wantFeedback)
				if tt.noFeedback != "" {
					require.NotContains(t, app.Message(), tt.noFeedback)
				}
			case tt.wantEnds != "":
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantEnds)
				if errors.As(err, &app) {
					require.NotEqual(t, "FindingsRefused", app.Type())
				}
			default:
				require.NoError(t, err)
				require.Equal(t, "topic:bcg", posted[0].GetTopicId())
				require.Equal(t, "analysisspec:bcg", posted[0].GetAnalysisSpecId())
				require.Equal(t, tt.wantText, posted[0].GetText())
				require.True(t, proto.Equal(tt.proposal, posted[0].GetProposal()), "the proposal posts as the agent wrote it")
			}
		})
	}
}

// marking proposes countsSpec, changed by leave, with a plan that marks
// paper-a's row as not poolable, and the reason for that row.
func marking(leave func(*mcv1.AnalysisSpec)) *mcv1.AnalysisChatMessage_Proposal {
	spec := countsSpec()
	leave(spec)
	return &mcv1.AnalysisChatMessage_Proposal{
		Selection: spec.GetSelection(), Comparability: spec.GetComparability(),
		Plan: append(effectSizes("risk_ratio"), &mcv1.AnalysisStep{Step: "s2", Call: "not_poolable", Params: []*mcv1.AnalysisStep_Param{
			{Name: "effect_sizes", Value: "s1"}, {Name: "reason", Value: "declined"}, {Name: "row", Value: "a-exp"},
		}}),
		Reasons: []*mcv1.AnalysisChatMessage_Proposal_Reason{
			{Part: mcv1.AnalysisSpec_Step, Key: "s2", Param: "row", Why: "Its counts are too small to trust."},
		},
	}
}

func TestAnswerPrompt_NamesTheStagedRows(t *testing.T) {
	require.Contains(t, answerPrompt, "`"+rowsInput+"`")
	require.NotContains(t, answerPrompt, "{{")
}

func TestAnswerer_EachSandboxIsToldOfStatsRun(t *testing.T) {
	require.Contains(t, Answerer(AnswerPythonName, PythonSandbox, Models{}).Agent.Prompt.Fixed, "stats-run --calls")
	require.Contains(t, Answerer(AnswerRName, RSandbox, Models{}).Agent.Prompt.Fixed, "stats-run --calls")
}

func TestAfterAnswer_About(t *testing.T) {
	asked := &mcv1.AnalysisChatMessage_About{AnalysisId: "analysis:1", Step: "s2", Ref: "s2/estimate"}
	own := &mcv1.AnalysisChatMessage_About{AnalysisId: "analysis:2"}
	member := func(seq uint32, about *mcv1.AnalysisChatMessage_About) *mcv1.AnalysisChatMessage {
		return &mcv1.AnalysisChatMessage{Seq: seq, Role: mcv1.AnalysisChatMessage_Member, About: about}
	}
	agent := &mcv1.AnalysisChatMessage{Seq: 2, Role: mcv1.AnalysisChatMessage_Agent}
	tests := []struct {
		name     string
		messages []*mcv1.AnalysisChatMessage
		about    *mcv1.AnalysisChatMessage_About
		before   bool
		listErr  error
		wantList bool
		want     *mcv1.AnalysisChatMessage_About
	}{
		{name: "success - an omitted about is the newest member message's", messages: []*mcv1.AnalysisChatMessage{member(1, nil), agent, member(3, nil), member(4, asked)}, wantList: true, want: asked},
		{name: "success - an empty about is dropped and the newest member message's applies", messages: []*mcv1.AnalysisChatMessage{member(1, asked)}, about: &mcv1.AnalysisChatMessage_About{}, wantList: true, want: asked},
		{name: "success - the model's own about is kept", messages: []*mcv1.AnalysisChatMessage{member(1, asked)}, about: own, want: own},
		{name: "success - no member message with an about leaves the reply unchanged", messages: []*mcv1.AnalysisChatMessage{member(1, nil), member(2, nil)}, wantList: true},
		{name: "success - an omitted about skips a later message with none", messages: []*mcv1.AnalysisChatMessage{member(3, asked), member(4, nil)}, wantList: true, want: asked},
		{name: "success - an omitted about is the later of two messages with one", messages: []*mcv1.AnalysisChatMessage{member(3, asked), member(4, own)}, wantList: true, want: own},
		{name: "success - a list that fails posts the reply without an about", listErr: errors.New("down"), wantList: true},
		{name: "success - an about already answered is not the reply's", messages: []*mcv1.AnalysisChatMessage{member(1, asked), {Seq: 2, Role: mcv1.AnalysisChatMessage_Agent}, member(3, nil)}, wantList: true},
		{name: "success - a run from before answerAboutChange posts the reply as written", messages: []*mcv1.AnalysisChatMessage{member(1, asked)}, about: &mcv1.AnalysisChatMessage_About{}, before: true, want: &mcv1.AnalysisChatMessage_About{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			var posted []*mcv1.AnalysisChatMessageReplyRequest
			var listed bool
			register(env, ReplyName, func(_ context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
				posted = append(posted, in)
				return &mcv1.AnalysisChatMessage{}, nil
			})
			register(env, ListMessagesName, func(context.Context, *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				listed = true
				return &mcv1.AnalysisChatMessageList{Items: tt.messages}, tt.listErr
			})
			env.OnGetVersion(answerKeyChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			if tt.before {
				env.OnGetVersion(answerAboutChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			result := &operant.Result[*mcv1.AnalysisChatMessageReplyRequest]{Output: &mcv1.AnalysisChatMessageReplyRequest{Text: "x", About: tt.about}}
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return afterAnswer(ctx, conversation, result, nil, PythonSandbox)
			})
			require.NoError(t, env.GetWorkflowError())
			require.Len(t, posted, 1)
			require.Equal(t, tt.wantList, listed)
			if tt.want == nil {
				require.Nil(t, posted[0].GetAbout())
				return
			}
			require.True(t, proto.Equal(tt.want, posted[0].GetAbout()), "about %v", posted[0].GetAbout())
		})
	}
}

func TestAfterAnswer_Key(t *testing.T) {
	asked := &mcv1.AnalysisChatMessage_About{AnalysisId: "analysis:1"}
	// Seq 5 is a failure note on 4, newer than 3, which no reply answers.
	messages := []*mcv1.AnalysisChatMessage{
		{Seq: 1, Role: mcv1.AnalysisChatMessage_Member},
		{Seq: 2, Role: mcv1.AnalysisChatMessage_Agent, InReplyTo: 1},
		{Seq: 3, Role: mcv1.AnalysisChatMessage_Member},
		{Seq: 4, Role: mcv1.AnalysisChatMessage_Member},
		{Seq: 5, Role: mcv1.AnalysisChatMessage_Agent, Text: Note, InReplyTo: 4},
		{Seq: 6, Role: mcv1.AnalysisChatMessage_Member, About: asked},
	}
	tests := []struct {
		name         string
		inReplyTo    uint32
		before       bool
		listErr      error
		taken        bool // Reply refuses the post as already_exists: a note took the key after the read.
		wantFeedback string
		wantEnds     string
		wantAbout    *mcv1.AnalysisChatMessage_About
		wantLog      string
	}{
		{name: "success - a reply naming an unanswered member message posts, its about from the same read", inReplyTo: 6, wantAbout: asked},
		{name: "success - a reply to an older message posts beside a note holding a newer key", inReplyTo: 3, wantAbout: asked},
		{name: "success - a run from before answerKeyChange posts an unset inReplyTo", before: true, wantAbout: asked},
		{name: "success - a key a note took after the read is logged as lost, not reported posted", inReplyTo: 6, taken: true, wantAbout: asked, wantLog: "the answer lost its key to an earlier message"},
		{name: "error - an unset inReplyTo is feedback", wantFeedback: "inReplyTo is unset"},
		{name: "error - an inReplyTo naming an Agent message is feedback", inReplyTo: 2, wantFeedback: "inReplyTo 2 names no member message"},
		{name: "error - an inReplyTo naming no message is feedback", inReplyTo: 9, wantFeedback: "inReplyTo 9 names no member message"},
		{name: "error - an inReplyTo naming an answered member message is feedback", inReplyTo: 4, wantFeedback: "message 4 already has a reply"},
		{name: "error - a conversation that cannot be read ends the Operant", inReplyTo: 6, listErr: errors.New("down"), wantEnds: "down"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logged bytes.Buffer
			suite := &testsuite.WorkflowTestSuite{}
			suite.SetLogger(log.NewStructuredLogger(slog.New(slog.NewJSONHandler(&logged, nil))))
			env := suite.NewTestWorkflowEnvironment()
			var posted []*mcv1.AnalysisChatMessageReplyRequest
			lists := 0
			register(env, ReplyName, func(_ context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
				posted = append(posted, in)
				if tt.taken {
					return nil, temporal.NewNonRetryableApplicationError("taken", "already_exists", nil)
				}
				return &mcv1.AnalysisChatMessage{}, nil
			})
			register(env, ListMessagesName, func(context.Context, *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
				lists++
				return &mcv1.AnalysisChatMessageList{Items: messages}, tt.listErr
			})
			if tt.before {
				env.OnGetVersion(answerKeyChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			result := &operant.Result[*mcv1.AnalysisChatMessageReplyRequest]{Output: &mcv1.AnalysisChatMessageReplyRequest{Text: "x", InReplyTo: tt.inReplyTo}}
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return afterAnswer(ctx, conversation, result, nil, PythonSandbox)
			})
			err := env.GetWorkflowError()

			var app *temporal.ApplicationError
			switch {
			case tt.wantFeedback != "":
				require.ErrorAs(t, err, &app)
				require.Equal(t, "FindingsRefused", app.Type())
				require.Contains(t, app.Message(), tt.wantFeedback)
				require.Empty(t, posted)
			case tt.wantEnds != "":
				require.ErrorContains(t, err, tt.wantEnds)
				require.False(t, errors.As(err, &app) && app.Type() == "FindingsRefused")
				require.Empty(t, posted)
			default:
				require.NoError(t, err)
				require.Len(t, posted, 1)
				require.Equal(t, tt.inReplyTo, posted[0].GetInReplyTo())
				require.True(t, proto.Equal(tt.wantAbout, posted[0].GetAbout()), "about %v", posted[0].GetAbout())
				require.Equal(t, 1, lists)
				if tt.wantLog != "" {
					require.Contains(t, logged.String(), tt.wantLog)
				} else {
					require.NotContains(t, logged.String(), "lost its key")
				}
			}
		})
	}
}

func TestReplyInvalid_Codes(t *testing.T) {
	for _, code := range replyInvalid {
		t.Run("success - "+string(code)+" is a library-api code", func(t *testing.T) {
			if _, ok := routes.Codes[code]; !ok {
				t.Errorf("replyInvalid holds %q, which is no key of routes.Codes", code)
			}
		})
	}
}

func TestAnalysisInvalid_Codes(t *testing.T) {
	for _, code := range analysisInvalid {
		t.Run("success - "+string(code)+" is a library-api code", func(t *testing.T) {
			if _, ok := routes.Codes[code]; !ok {
				t.Errorf("analysisInvalid holds %q, which is no key of routes.Codes", code)
			}
		})
	}
}
