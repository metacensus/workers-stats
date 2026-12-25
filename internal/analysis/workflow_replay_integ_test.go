//go:build integration

package analysis

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/temporalproto"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/metacensus/library-agents/gen/agent/v1"
	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// The recordings' invented records: a spec of three studies, its analysis,
// and an analysis already complete that a member asks about.
const (
	replayTopic    = "topic:replay"
	replaySpec     = "analysisspec:replay"
	replayAnalysis = "analysis:replay-1"
	replayFinished = "analysis:replay-0"
	replayMember   = "user:replay-a"
	// The sandbox the stand-in orchestrator assigns, and the ids
	// sandbox.proto fixes for the orchestrator and a sandbox's workflow.
	replaySandbox = "sb-1"
	orchestrator  = "sandboxes"
	sandboxQueue  = "sandbox-" + replaySandbox
)

var replayRows = []Row{
	{RowID: "row-a", PaperID: "paper-a", TreatmentEvents: 4, TreatmentTotal: 120, ControlEvents: 9, ControlTotal: 118},
	{RowID: "row-b", PaperID: "paper-b", TreatmentEvents: 7, TreatmentTotal: 210, ControlEvents: 15, ControlTotal: 205},
	{RowID: "row-c", PaperID: "paper-c", TreatmentEvents: 2, TreatmentTotal: 64, ControlEvents: 5, ControlTotal: 66},
}

// replayPlan is the spec's: each study's risk ratio, pooled by fixed effect.
func replayPlan() []*mcv1.AnalysisStep {
	return []*mcv1.AnalysisStep{
		{Step: "s1", Call: "effect_sizes", Params: []*mcv1.AnalysisStep_Param{{Name: "input", Value: rowsInput}, {Name: "measure", Value: "risk_ratio"}}, Why: "Each study's risk ratio."},
		{Step: "s2", Call: "pool", Params: []*mcv1.AnalysisStep_Param{{Name: "effect_sizes", Value: "s1"}, {Name: "method", Value: "fixed_effect"}}, Why: "The studies pooled."},
	}
}

func replaySpecRecord() *mcv1.AnalysisSpec {
	spec := &mcv1.AnalysisSpec{
		TopicId: replayTopic, Id: replaySpec, Revision: 1,
		Selection: &mcv1.AnalysisSelection{
			RunId: "run:replay", Measure: mcv1.AnalysisMeasure_RiskRatio,
			Counts: &mcv1.AnalysisCounts{Events: "n_events", Total: "n_total"},
		},
		Comparability: &mcv1.AnalysisComparability{},
		Plan:          replayPlan(),
	}
	for _, r := range replayRows {
		spec.Comparability.Studies = append(spec.Comparability.Studies, &mcv1.AnalysisComparability_Study{PaperId: r.PaperID, ExposedRowId: r.RowID, ComparatorRowId: r.RowID + "-c"})
	}
	return spec
}

// replayFindings is the Analyzer's finish: s2's pool over s1's ratios.
func replayFindings() *mcv1.AnalysisUpdateRequest {
	p := &mcv1.AnalysisPooledEstimate{Step: "s2", Measure: mcv1.AnalysisMeasure_RiskRatio, Estimate: "s2/estimate", Ci95Lower: "s2/ci95_lower", Ci95Upper: "s2/ci95_upper"}
	for _, r := range replayRows {
		p.Rows = append(p.Rows, &mcv1.AnalysisStudyEstimate{
			PaperId: r.PaperID, RowId: r.RowID,
			Estimate: "s1/estimate/" + r.PaperID, Ci95Lower: "s1/ci95_lower/" + r.PaperID, Ci95Upper: "s1/ci95_upper/" + r.PaperID,
			Weight: "s2/weight/" + r.PaperID,
		})
	}
	return &mcv1.AnalysisUpdateRequest{Findings: []*mcv1.AnalysisFinding{
		{Kind: mcv1.AnalysisFinding_PooledEstimate, PooledEstimate: p},
		{Kind: mcv1.AnalysisFinding_Narrative, Narrative: &mcv1.AnalysisNarrative{Text: "Pooled by fixed effect, the risk ratio is {s2/estimate}."}},
	}}
}

// TestRecord records the histories testdata/replay lacks, on the SDK's dev
// server over the temporal CLI on PATH. The workflows run as Register
// registers them; their activities are fakes over invented records, the
// model a script, the orchestrator and sandbox workflows placeholders this
// test signals for, and the sandbox a directory whose commands run on the
// host, stats-run through uv:
//
//	REPLAY_RECORD=1 go test -tags=integration -run Record ./internal/analysis/
func TestRecord(t *testing.T) {
	if os.Getenv("REPLAY_RECORD") != "1" {
		t.Skip("REPLAY_RECORD=1 records the missing histories")
	}
	finish := func(output proto.Message) []*agentv1.CallModelOutput {
		data, err := protojson.Marshal(output)
		if err != nil {
			t.Fatal(err)
		}
		call := &agentv1.ToolCall{Id: "f-1", Name: "finish", Input: `{"output": ` + string(data) + `}`}
		return []*agentv1.CallModelOutput{{Reply: &agentv1.Message{Role: "assistant", ToolCalls: []*agentv1.ToolCall{call}}}}
	}
	reply := &mcv1.AnalysisChatMessageReplyRequest{Text: "The pool weighs all three studies.", InReplyTo: 1}
	proposal := &mcv1.AnalysisChatMessageReplyRequest{Text: "Pooling by random effects may suit these studies.", InReplyTo: 1, Proposal: &mcv1.AnalysisChatMessage_Proposal{
		Selection:     replaySpecRecord().GetSelection(),
		Comparability: replaySpecRecord().GetComparability(),
		Plan: []*mcv1.AnalysisStep{
			replayPlan()[0],
			{Step: "s2", Call: "pool", Params: []*mcv1.AnalysisStep_Param{{Name: "effect_sizes", Value: "s1"}, {Name: "method", Value: "random_effects"}}, Why: "The studies pooled by random effects."},
		},
	}}
	tests := []struct {
		workflow, name string
		// text and about are the member's message, seq 1.
		text  string
		about *mcv1.AnalysisChatMessage_About
		// turns is the model's, for the one Operant that calls it.
		turns []*agentv1.CallModelOutput
		// rowsErr refuses ReadRows.
		rowsErr error
		// continued has the answerer reply, then signals the Conversation
		// until it continues as new.
		continued bool
	}{
		{workflow: ConversePythonName, name: "about-nothing", text: "Which studies does the pool weigh?"},
		{workflow: ConversePythonName, name: "about-finding", text: "What does this estimate mean?", about: &mcv1.AnalysisChatMessage_About{AnalysisId: replayFinished, Step: "s2"}},
		{workflow: ConversePythonName, name: "about-cell", text: "Where does this count come from?", about: &mcv1.AnalysisChatMessage_About{Cell: &mcv1.AnalysisCell{RowId: "row-a", Field: "n_events"}}},
		{workflow: ConversePythonName, name: "continued-as-new", text: "Which studies does the pool weigh?", turns: finish(reply), continued: true},
		{workflow: AnalyzePythonName, name: "completed", turns: finish(replayFindings())},
		{
			workflow: AnalyzePythonName, name: "failed-in-prepare",
			rowsErr: temporal.NewNonRetryableApplicationError("study paper-b has no row with counts: name another row", "RowsNotCounts", nil),
		},
		{workflow: AnswerPythonName, name: "replied", text: "Which studies does the pool weigh?", turns: finish(reply)},
		{workflow: AnswerPythonName, name: "replied-with-proposal", text: "Would random effects suit these studies?", turns: finish(proposal)},
	}

	temporalCLI, err := exec.LookPath("temporal")
	if err != nil {
		t.Fatal(err)
	}
	stats, err := filepath.Abs(filepath.Join("..", "..", "stats"))
	if err != nil {
		t.Fatal(err)
	}
	// Every identity reads replay, as the recorded histories do.
	const replay = "replay"
	options := worker.Options{Identity: replay}
	server, err := testsuite.StartDevServer(t.Context(), testsuite.DevServerOptions{ExistingPath: temporalCLI, ClientOptions: &client.Options{Identity: replay}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Stop() }()
	c := server.Client()
	ctx := t.Context()
	for _, id := range []string{orchestrator, "sandbox/" + replaySandbox} {
		if _, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: id, TaskQueue: "unpolled"}, "placeholder"); err != nil {
			t.Fatal(err)
		}
	}

	for _, tt := range tests {
		t.Run(tt.workflow+"/"+tt.name, func(t *testing.T) {
			file := filepath.Join("testdata", "replay", tt.workflow, tt.name+".json")
			if _, err := os.Stat(file); err == nil {
				t.Skipf("%s is recorded", file)
			}
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			api := &replayAPI{rowsErr: tt.rowsErr}
			if tt.text != "" {
				api.messages = []*mcv1.AnalysisChatMessage{{Seq: 1, Role: mcv1.AnalysisChatMessage_Member, UserId: replayMember, Text: tt.text, About: tt.about}}
			}
			box := &replayBox{dir: t.TempDir(), stats: stats}

			tools := worker.New(c, sandboxQueue, options)
			sandboxv1.RegisterPutFileActivity(tools, box.put)
			sandboxv1.RegisterGetFileActivity(tools, box.get)
			sandboxv1.RegisterRunActivity(tools, box.run)
			if err := tools.Start(); err != nil {
				t.Fatal(err)
			}
			defer tools.Stop()
			w := worker.New(c, "operant", options)
			Register(w)
			api.register(w)
			agentv1.RegisterCallModelActivity(w, func(_ context.Context, in *agentv1.CallModelInput) (*agentv1.CallModelOutput, error) {
				replies := 0
				for _, m := range in.GetContext().GetMessages() {
					if m.GetRole() == "assistant" {
						replies++
					}
				}
				if replies >= len(tt.turns) {
					return nil, temporal.NewNonRetryableApplicationError("the script has no more turns", "Unscripted", nil)
				}
				return tt.turns[replies], nil
			})
			if err := w.Start(); err != nil {
				t.Fatal(err)
			}
			defer w.Stop()

			var charter proto.Message = &mcv1.AnalysisChatMessageListRequest{TopicId: replayTopic, AnalysisSpecId: replaySpec}
			if tt.workflow == AnalyzePythonName {
				charter = &mcv1.AnalysisGetRequest{TopicId: replayTopic, AnalysisId: replayAnalysis}
			}
			run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: replayID, TaskQueue: "operant"}, tt.workflow, charter)
			if err != nil {
				t.Fatal(err)
			}
			// Get follows continue-as-new; the history recorded is this run's.
			started := c.GetWorkflow(ctx, run.GetID(), run.GetRunID())
			switch tt.workflow {
			case ConversePythonName:
				signal(t, c, replayID, MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: replayTopic, AnalysisSpecId: replaySpec})
				asked(t, c, run, operant.MessageSignalName, 1)
				answerer := replayID + "/answer-1"
				if tt.continued {
					lease(t, c, child(t, c, answerer))
					for !api.replied() {
						time.Sleep(100 * time.Millisecond)
					}
					for range signalsPerRun - 1 {
						signal(t, c, replayID, MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: replayTopic, AnalysisSpecId: replaySpec, After: 1})
					}
					continuedAsNew(t, c, started)
				}
				cancel(t, c, run)
				// Its parent's close cancels the answerer; the next scenario starts one of the same id.
				_ = c.GetWorkflow(ctx, answerer, "").Get(ctx, nil)
			case AnalyzePythonName:
				lease(t, c, run)
				err := run.Get(ctx, nil)
				if tt.rowsErr == nil && err != nil {
					t.Fatalf("want completed, got %v", err)
				}
				if tt.rowsErr != nil && err == nil {
					t.Fatal("want failed, got completed")
				}
				if posts := api.posts(); len(posts) != 1 || (posts[0].GetStatus() == mcv1.Analysis_Complete) != (tt.rowsErr == nil) {
					t.Fatalf("posted %v", posts)
				}
			case AnswerPythonName:
				signal(t, c, replayID, operant.MessageSignalName, &operantv1.MessageInput{From: replayMember, Text: "[seq] 1\n\n" + tt.text})
				lease(t, c, run)
				resulted(t, c, run)
				if !api.replied() {
					t.Fatal("the answerer posted no reply")
				}
				cancel(t, c, run)
			}
			write(t, c, started, file)
		})
	}
}

// replayAPI is the activities' fake, over the invented records.
type replayAPI struct {
	mu       sync.Mutex
	messages []*mcv1.AnalysisChatMessage
	posted   []*mcv1.AnalysisUpdateRequest
	rowsErr  error
}

func (a *replayAPI) register(w worker.ActivityRegistry) {
	reg := func(name string, fn any) { w.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name}) }
	reg(ReadAnalysisName, func(_ context.Context, in *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
		analysis := &mcv1.Analysis{
			Id: in.GetAnalysisId(), TopicId: replayTopic, AnalysisSpecId: replaySpec, SpecRevision: 1,
			Sandbox: mcv1.AnalysisSandbox_StatsPython, Status: mcv1.Analysis_Running,
		}
		if in.GetAnalysisId() == replayFinished {
			analysis.Status, analysis.Findings = mcv1.Analysis_Complete, replayFindings().GetFindings()[:1]
			analysis.Receipt = &mcv1.AnalysisReceipt{Library: "stats", Values: []*mcv1.AnalysisReceipt_Value{
				{Ref: "s2/estimate", Value: "0.45"}, {Ref: "s2/ci95_lower", Value: "0.24"}, {Ref: "s2/ci95_upper", Value: "0.84"},
			}}
		}
		return analysis, nil
	})
	reg(ReadSpecName, func(context.Context, *mcv1.AnalysisSpecGetRequest) (*mcv1.AnalysisSpec, error) {
		return replaySpecRecord(), nil
	})
	reg(ReadRowsName, func(context.Context, *mcv1.AnalysisSpec) ([]byte, error) {
		if a.rowsErr != nil {
			return nil, a.rowsErr
		}
		return RowsCSV(replayRows)
	})
	reg(PostAnalysisName, func(_ context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.posted = append(a.posted, in)
		return &mcv1.Analysis{Id: in.GetAnalysisId(), Status: in.GetStatus()}, nil
	})
	reg(ListMessagesName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
		return a.list(in.GetAfter()), nil
	})
	reg(TranscriptName, func(context.Context, *mcv1.AnalysisChatMessageListRequest) ([]byte, error) {
		return pretty(a.list(0))
	})
	reg(ReplyName, func(_ context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		m := &mcv1.AnalysisChatMessage{
			Seq: uint32(len(a.messages)) + 1, Role: mcv1.AnalysisChatMessage_Agent, Text: in.GetText(),
			InReplyTo: in.GetInReplyTo(), About: in.GetAbout(), Proposal: in.GetProposal(),
		}
		a.messages = append(a.messages, m)
		return m, nil
	})
	reg(ReadCellName, func(_ context.Context, _ *mcv1.AnalysisSpecGetRequest, cell *mcv1.AnalysisCell) (*mcv1.Result, error) {
		return &mcv1.Result{Id: "result:replay-a", RunId: "run:replay", PaperId: "paper-a", SchemaVersion: "v1", Rows: []*mcv1.ResultRow{{
			Entity: "arm", Key: cell.GetRowId(), ParentKey: "study-a",
			Cells: []*mcv1.ResultCell{{Field: cell.GetField(), Values: []*mcv1.Value{number("4")}}},
		}}}, nil
	})
}

func (a *replayAPI) list(after uint32) *mcv1.AnalysisChatMessageList {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := &mcv1.AnalysisChatMessageList{}
	for _, m := range a.messages {
		if m.GetSeq() > after {
			out.Items = append(out.Items, m)
		}
	}
	return out
}

func (a *replayAPI) replied() bool {
	return slices.ContainsFunc(a.list(0).GetItems(), func(m *mcv1.AnalysisChatMessage) bool { return m.GetRole() == mcv1.AnalysisChatMessage_Agent })
}

func (a *replayAPI) posts() []*mcv1.AnalysisUpdateRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.posted)
}

// replayBox is the sandbox: a directory standing for /workspace, whose
// commands run on the host, under the stats project's environment.
type replayBox struct {
	dir, stats string
}

func (b *replayBox) put(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
	path := filepath.Join(b.dir, in.GetPath())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return &sandboxv1.PutFileResult{}, os.WriteFile(path, in.GetData(), 0o644)
}

func (b *replayBox) get(_ context.Context, in *sandboxv1.GetFileInput) (*sandboxv1.GetFileResult, error) {
	data, err := os.ReadFile(filepath.Join(b.dir, in.GetPath()))
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError(in.GetPath()+": no such file", "NotFound", nil)
	}
	return &sandboxv1.GetFileResult{Data: data}, nil
}

// run runs a command with /workspace and /tmp read as the box's own, and its
// output read back as the sandbox's.
func (b *replayBox) run(ctx context.Context, in *sandboxv1.RunInput) (*sandboxv1.RunResult, error) {
	command := strings.NewReplacer("/workspace", b.dir, "/tmp/", b.dir+"/tmp/").Replace(in.GetArgs().GetCommand())
	cmd := exec.CommandContext(ctx, "uv", "run", "--quiet", "--frozen", "--project", b.stats, "--", "sh", "-c", command)
	cmd.Dir = b.dir
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, err
	}
	state := &execdv1.State{Status: execdv1.Status_STATUS_EXITED}
	if exit != nil {
		state.Exit = int32(exit.ExitCode())
	}
	return &sandboxv1.RunResult{Process: "p1", State: state, Output: strings.ReplaceAll(strings.TrimSpace(string(output)), b.dir, "/workspace")}, nil
}

// lease answers run's request for a sandbox and its request for a lease on it.
func lease(t *testing.T, c client.Client, run client.WorkflowRun) {
	t.Helper()
	asked(t, c, run, sandboxv1.RequestSignalName, 1)
	signal(t, c, run.GetID(), sandboxv1.SandboxAssignSignalName, &sandboxv1.SandboxAssignInput{SandboxId: replaySandbox})
	asked(t, c, run, sandboxv1.LeaseRequestSignalName, 1)
	signal(t, c, run.GetID(), sandboxv1.SandboxLeaseGrantSignalName, &sandboxv1.SandboxLeaseGrantInput{Lease: &sandboxv1.Lease{
		SandboxId: replaySandbox, TaskQueue: sandboxQueue, Mode: sandboxv1.Mode_MODE_WRITE,
		Expiry: timestamppb.New(time.Now().Add(time.Hour)), RenewBefore: durationpb.New(5 * time.Minute),
	}})
}

func signal(t *testing.T, c client.Client, id, name string, arg any) {
	t.Helper()
	if err := c.SignalWorkflow(t.Context(), id, "", name, arg); err != nil {
		t.Fatal(err)
	}
}

// cancel cancels run and waits until it has.
func cancel(t *testing.T, c client.Client, run client.WorkflowRun) {
	t.Helper()
	if err := c.CancelWorkflow(t.Context(), run.GetID(), ""); err != nil {
		t.Fatal(err)
	}
	if err := run.Get(t.Context(), nil); !temporal.IsCanceledError(err) {
		t.Fatalf("want cancelled, got %v", err)
	}
}

// write writes run's history to file, as `temporal workflow show --output
// json` writes it, the recording host's name in sticky queues reading replay.
func write(t *testing.T, c client.Client, run client.WorkflowRun, file string) {
	t.Helper()
	data, err := temporalproto.CustomJSONMarshalOptions{Indent: "  "}.Marshal(history(t, c, run))
	if err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte(`"`+host+`:`), []byte(`"replay:`))
	if err := os.WriteFile(file, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// asked waits until the run has sent signal the n-th time and gone back to waiting.
func asked(t *testing.T, c client.Client, run client.WorkflowRun, signal string, n int) {
	t.Helper()
	for {
		var sent, delivered int64
		sends := 0
		for _, e := range history(t, c, run).GetEvents() {
			switch {
			case e.GetSignalExternalWorkflowExecutionInitiatedEventAttributes().GetSignalName() == signal:
				if sends++; sends == n {
					sent = e.GetEventId()
				}
			case sent > 0 && e.GetExternalWorkflowExecutionSignaledEventAttributes().GetInitiatedEventId() == sent:
				delivered = e.GetEventId()
			case delivered > 0 && e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED:
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// child waits until the workflow id has started, and is its run.
func child(t *testing.T, c client.Client, id string) client.WorkflowRun {
	t.Helper()
	for {
		if _, err := c.DescribeWorkflow(t.Context(), id, ""); err == nil {
			return c.GetWorkflow(t.Context(), id, "")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func continuedAsNew(t *testing.T, c client.Client, run client.WorkflowRun) {
	t.Helper()
	for {
		for _, e := range history(t, c, run).GetEvents() {
			if e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// resulted waits until the Operant's Result holds an output.
func resulted(t *testing.T, c client.Client, run client.WorkflowRun) {
	t.Helper()
	for {
		value, err := c.QueryWorkflow(t.Context(), run.GetID(), "", operant.GetResultQueryName)
		if err != nil {
			t.Fatal(err)
		}
		var r *operantv1.Result
		if err := value.Get(&r); err != nil {
			t.Fatal(err)
		}
		if r.GetOutput() != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func history(t *testing.T, c client.Client, run client.WorkflowRun) *historypb.History {
	t.Helper()
	var h historypb.History
	events := c.GetWorkflowHistory(t.Context(), run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for events.HasNext() {
		e, err := events.Next()
		if err != nil {
			t.Fatal(err)
		}
		h.Events = append(h.Events, e)
	}
	return &h
}
