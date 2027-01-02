//go:build integration

package analysis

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
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/workers/config"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
	"github.com/metacensus/workers-stats/internal/project"
	"github.com/metacensus/workers-stats/internal/record"
)

// The recordings' invented records: a spec of three studies, its analysis,
// and an analysis already complete that a member asks about.
const (
	replayTopic    = "topic:replay"
	replaySpec     = "analysisspec:replay"
	replayAnalysis = "analysis:replay-1"
	replayFinished = "analysis:replay-0"
	replayMember   = "user:replay-a"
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

// chosenRoute is the one route a chosen history's model config answers.
var chosenRoute = &agentv1.Route{Provider: "anthropic", Model: "claude-haiku-5-5"}

// TestRecord records the histories testdata/replay lacks, on a dev server that needs the temporal CLI and uv on PATH:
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
	// unvalued is findings Check refuses: an estimate that is no value of the run's.
	unvalued := replayFindings()
	unvalued.Findings[0].PooledEstimate.Estimate = "0.49"
	tests := []struct {
		workflow, name string
		// text and about are the member's message, seq 1.
		text  string
		about *mcv1.AnalysisChatMessage_About
		// turns is the model's, for the one Operant that calls it.
		turns []*agentv1.CallModelOutput
		// rowsErr refuses ReadRows.
		rowsErr error
		// refused is the category the model refuses every call under.
		refused string
		// continued has the answerer reply, then signals the Conversation
		// until it continues as new.
		continued bool
		// expired has the store refuse the first fetch, as it refuses a URL
		// past its expiry.
		expired bool
		// chosen has the worker read a model config, which routes every job
		// to route, or to none where route is nil.
		chosen bool
		route  *agentv1.Route
	}{
		{workflow: ConversePythonName, name: "about-nothing", text: "Which studies does the pool weigh?"},
		{workflow: ConversePythonName, name: "about-finding", text: "What does this estimate mean?", about: &mcv1.AnalysisChatMessage_About{AnalysisId: replayFinished, Step: "s2"}},
		{workflow: ConversePythonName, name: "about-cell", text: "Where does this count come from?", about: &mcv1.AnalysisChatMessage_About{Cell: &mcv1.AnalysisCell{RowId: "row-a", Field: "n_events"}}},
		{workflow: ConversePythonName, name: "continued-as-new", text: "Which studies does the pool weigh?", turns: finish(reply), continued: true},
		{workflow: AnalyzePythonName, name: "completed-rc11", turns: finish(replayFindings())},
		{
			workflow: AnalyzePythonName, name: "failed-in-prepare-by-url",
			rowsErr: temporal.NewNonRetryableApplicationError("study paper-b has no row with counts: name another row", "RowsNotCounts", nil),
		},
		{workflow: AnswerPythonName, name: "replied-rc11", text: "Which studies does the pool weigh?", turns: finish(reply)},
		{workflow: AnswerPythonName, name: "replied-with-proposal-by-url", text: "Would random effects suit these studies?", turns: finish(proposal)},
		{workflow: AnalyzePythonName, name: "failed-on-refusal", refused: "cyber"},
		{workflow: AnalyzePythonName, name: "completed-regranted", turns: finish(replayFindings()), expired: true},
		{workflow: AnswerPythonName, name: "replied-regranted", text: "Which studies does the pool weigh?", turns: finish(reply), expired: true},
		{workflow: AnalyzePythonName, name: "completed-after-feedback", turns: slices.Concat(finish(unvalued), finish(replayFindings()))},
		{workflow: AnalyzePythonName, name: "completed-by-deposit", turns: finish(replayFindings())},
		{workflow: AnalyzePythonName, name: "completed-after-feedback-by-deposit", turns: slices.Concat(finish(unvalued), finish(replayFindings()))},
		{workflow: AnalyzePythonName, name: "completed-rc18", turns: finish(replayFindings())},
		{workflow: AnswerPythonName, name: "replied-rc18", text: "Which studies does the pool weigh?", turns: finish(reply)},
		{workflow: AnalyzePythonName, name: "completed-rc21", turns: finish(replayFindings())},
		{workflow: AnswerPythonName, name: "replied-rc21", text: "Which studies does the pool weigh?", turns: finish(reply)},
		{workflow: AnalyzePythonName, name: "completed-rc23", turns: finish(replayFindings())},
		{workflow: AnswerPythonName, name: "replied-rc23", text: "Which studies does the pool weigh?", turns: finish(reply)},
		{workflow: PrepareProjectName, name: "prepared", turns: finish(&agentv1.Instructions{Text: "The project is checked out."})},
		{workflow: AnalyzePythonName, name: "completed-chosen", turns: finish(replayFindings()), chosen: true, route: chosenRoute},
		{workflow: AnswerPythonName, name: "replied-chosen", text: "Which studies does the pool weigh?", turns: finish(reply), chosen: true, route: chosenRoute},
		{workflow: AnalyzePythonName, name: "completed-chosen-rc23", turns: finish(replayFindings()), chosen: true, route: chosenRoute},
		{workflow: AnalyzePythonName, name: "failed-on-no-route", chosen: true},
	}

	stats, err := filepath.Abs(filepath.Join("..", "..", "stats"))
	if err != nil {
		t.Fatal(err)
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
			store, bucket := newStore(t)
			if tt.expired {
				bucket.expired = 1
			}
			server := &postAPI{spec: replaySpecRecord()}
			api := &replayAPI{rowsErr: tt.rowsErr, store: store, server: server, client: server.client(t)}
			if tt.text != "" {
				api.messages = []*mcv1.AnalysisChatMessage{{Seq: 1, Role: mcv1.AnalysisChatMessage_Member, UserId: replayMember, Text: tt.text, About: tt.about}}
			}
			box := &record.Box{Dir: t.TempDir(), Stats: stats}
			record.Serve(t, c, box)
			w := worker.New(c, "operant", record.Options)
			Register(w, &config.Config{}, Models{Chosen: tt.chosen})
			operant.Register(w, &config.Config{}, PrepareProject())
			api.register(w)
			switch {
			case tt.refused != "":
				record.Refuses(w, tt.refused)
			case tt.chosen:
				record.Chooses(w, tt.turns, tt.route)
			default:
				record.Model(w, tt.turns)
			}
			if err := w.Start(); err != nil {
				t.Fatal(err)
			}
			defer w.Stop()

			var charter proto.Message = &mcv1.AnalysisChatMessageListRequest{TopicId: replayTopic, AnalysisSpecId: replaySpec}
			switch tt.workflow {
			case AnalyzePythonName:
				charter = &mcv1.AnalysisGetRequest{TopicId: replayTopic, AnalysisId: replayAnalysis}
			case PrepareProjectName:
				files := project.Files(t)
				for path, data := range files {
					if err := store.put(ctx, "corpus/"+path, data); err != nil {
						t.Fatal(err)
					}
				}
				charter = project.Corpus(files, 1, func(path string) string { return "corpus/" + path })
			}
			run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: record.ID, TaskQueue: "operant"}, tt.workflow, charter)
			if err != nil {
				t.Fatal(err)
			}
			// Get follows continue-as-new; the history recorded is this run's.
			started := c.GetWorkflow(ctx, run.GetID(), run.GetRunID())
			switch tt.workflow {
			case ConversePythonName:
				record.Signal(t, c, record.ID, MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: replayTopic, AnalysisSpecId: replaySpec})
				record.Asked(t, c, run, operant.MessageSignalName, 1)
				answerer := record.ID + "/answer-1"
				if tt.continued {
					record.Lease(t, c, record.Child(t, c, answerer))
					for !api.replied() {
						time.Sleep(100 * time.Millisecond)
					}
					for range signalsPerRun - 1 {
						record.Signal(t, c, record.ID, MessageSignalName, &mcv1.AnalysisChatMessageListRequest{TopicId: replayTopic, AnalysisSpecId: replaySpec, After: 1})
					}
					record.ContinuedAsNew(t, c, started)
				}
				record.Cancel(t, c, run)
				// Its parent's close cancels the answerer; the next scenario starts one of the same id.
				_ = c.GetWorkflow(ctx, answerer, "").Get(ctx, nil)
			case AnalyzePythonName:
				// A job with no route fails before the run asks for a sandbox.
				unrouted := tt.chosen && tt.route == nil
				if !unrouted {
					record.Lease(t, c, run)
				}
				err := run.Get(ctx, nil)
				failed := tt.rowsErr != nil || tt.refused != "" || unrouted
				if !failed && err != nil {
					t.Fatalf("want completed, got %v", err)
				}
				if failed && err == nil {
					t.Fatal("want failed, got completed")
				}
				if posts := api.posts(); len(posts) != 1 || (posts[0].GetStatus() == mcv1.Analysis_Complete) == failed || (tt.refused != "") != (posts[0].GetError() == refusedWhy) {
					t.Fatalf("posted %v", posts)
				}
			case PrepareProjectName:
				record.Lease(t, c, run)
				record.Resulted(t, c, run)
				for _, tree := range []string{project.Tree, project.Submodule} {
					if _, err := os.Stat(filepath.Join(box.Dir, tree, ".git")); err != nil {
						t.Fatalf("%s is not checked out: %v", tree, err)
					}
				}
				record.Cancel(t, c, run)
			case AnswerPythonName:
				record.Signal(t, c, record.ID, operant.MessageSignalName, &operantv1.MessageInput{From: replayMember, Text: "[seq] 1\n\n" + tt.text})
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
	messages []*mcv1.AnalysisChatMessage
	posted   []*mcv1.AnalysisUpdateRequest
	rowsErr  error
	store    *Store
	// server is the API FinishAnalysis posts to, through client.
	server *postAPI
	client *api.Client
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
	sandboxv1.RegisterGrantsActivities(w, a.store.Grants)
	reg(StageAnalysisName, func(ctx context.Context, _ *mcv1.AnalysisSpecGetRequest) ([]Staged, error) {
		if a.rowsErr != nil {
			return nil, a.rowsErr
		}
		plan, err := Plan(replayPlan())
		if err != nil {
			return nil, err
		}
		rows, err := RowsCSV(replayRows)
		if err != nil {
			return nil, err
		}
		files := map[string][]byte{PlanFile: plan, RowsFile: rows}
		files[ChecksumsFile] = Checksums(files)
		return a.store.stage(ctx, files, PlanFile, RowsFile, ChecksumsFile)
	})
	reg(DigestAnalysisName, func(context.Context, *mcv1.AnalysisSpecGetRequest) (Digests, error) {
		plan, err := Plan(replayPlan())
		if err != nil {
			return Digests{}, err
		}
		rows, err := RowsCSV(replayRows)
		return Digests{Plan: digest(PlanFile, plan), Rows: digest(RowsFile, rows)}, err
	})
	reg(ReadNamedSpecName, func(context.Context, *mcv1.AnalysisSpecGetRequest, []string) (*mcv1.AnalysisSpec, error) {
		return replaySpecRecord(), nil
	})
	reg(StageAnswerName, func(ctx context.Context, _ *mcv1.AnalysisChatMessageListRequest) ([]Staged, error) {
		spec, err := Pretty(replaySpecRecord())
		if err != nil {
			return nil, err
		}
		messages, err := Pretty(a.list(0))
		if err != nil {
			return nil, err
		}
		return a.store.stage(ctx, map[string][]byte{SpecFile: spec, MessagesFile: messages}, SpecFile, MessagesFile)
	})
	reg(PostAnalysisName, func(_ context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.posted = append(a.posted, in)
		return &mcv1.Analysis{Id: in.GetAnalysisId(), Status: in.GetStatus()}, nil
	})
	reg(FinishAnalysisName, (&Activities{API: a.client, Store: a.store}).FinishAnalysis)
	reg(ListMessagesName, func(_ context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
		return a.list(in.GetAfter()), nil
	})
	reg(TranscriptName, func(context.Context, *mcv1.AnalysisChatMessageListRequest) ([]byte, error) {
		return Pretty(a.list(0))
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
	return slices.Concat(a.posted, a.server.posted)
}
