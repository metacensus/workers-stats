//go:build integration

// Package record is what each package's TestRecord shares.
package record

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/temporalproto"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/metacensus/library-agents/gen/agent/v1"
	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	transcript "github.com/metacensus/library-agents/lib/transcript/v1"
	"github.com/metacensus/library-api/go/kit"
)

// The sandbox the stand-in orchestrator assigns, and the ids sandbox.proto
// fixes for the orchestrator and a sandbox's workflow.
const (
	Sandbox      = "sb-1"
	orchestrator = "sandboxes"
	SandboxQueue = "sandbox-" + Sandbox
)

// Options is every worker's: every identity reads replay, as the recorded
// histories do.
var Options = worker.Options{Identity: "replay"}

// Start starts the SDK's dev server over the temporal CLI on PATH, with the
// orchestrator and sandbox workflows as placeholders, and is its client.
func Start(t *testing.T) client.Client {
	t.Helper()
	temporalCLI, err := exec.LookPath("temporal")
	if err != nil {
		t.Fatal(err)
	}
	server, err := testsuite.StartDevServer(t.Context(), testsuite.DevServerOptions{ExistingPath: temporalCLI, ClientOptions: &client.Options{Identity: Options.Identity}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	c := server.Client()
	for _, id := range []string{orchestrator, "sandbox/" + Sandbox} {
		if _, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{ID: id, TaskQueue: "unpolled"}, "placeholder"); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// Serve runs box as the sandbox's activities until the test ends.
func Serve(t *testing.T, c client.Client, box *Box) {
	t.Helper()
	tools := worker.New(c, SandboxQueue, Options)
	sandboxv1.RegisterPutFileActivity(tools, box.Put)
	sandboxv1.RegisterGetFileActivity(tools, box.Get)
	sandboxv1.RegisterRunActivity(tools, box.Run)
	sandboxv1.RegisterFetchActivity(tools, box.Fetch)
	sandboxv1.RegisterDepositActivity(tools, box.Deposit)
	if err := tools.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tools.Stop)
}

// Model registers CallModel as the operant worker does, over an in-memory transcript.
func Model(w worker.Worker, turns []*agentv1.CallModelOutput) {
	agent.RegisterActivities(w, pinned{script(turns)}, transcript.New(transcript.NewMemory()))
}

// Chooses registers CallModel as Model does, and ChooseModel as a worker
// whose model config routes every job to route alone, or, with route nil,
// holds no route for any.
func Chooses(w worker.Worker, turns []*agentv1.CallModelOutput, route *agentv1.Route) {
	agent.RegisterActivities(w, chooser{script(turns), route}, transcript.New(transcript.NewMemory()))
}

// Refuses registers CallModel as Model does, every call refused as the
// library's Anthropic provider refuses one, under category.
func Refuses(w worker.Worker, category string) {
	agent.RegisterActivities(w, pinned{refusal(category)}, transcript.New(transcript.NewMemory()))
}

// pinned serves a model call and refuses ChooseModel as a worker that reads
// no model config does, where every definition pins its provider and model.
type pinned struct{ caller }

type caller interface {
	CallModel(context.Context, *agentv1.CallModelInput) (*agentv1.CallModelOutput, error)
}

func (pinned) ChooseModel(context.Context, *agentv1.ChooseModelInput) (*agentv1.ModelChoice, error) {
	return nil, temporal.NewNonRetryableApplicationError("the worker reads no model config", agent.NoModelConfigType, nil)
}

// chooser serves a model call and answers ChooseModel with its route, as a
// config named scripted at revision 1.
type chooser struct {
	caller
	route *agentv1.Route
}

func (c chooser) ChooseModel(_ context.Context, in *agentv1.ChooseModelInput) (*agentv1.ModelChoice, error) {
	if c.route == nil {
		return nil, temporal.NewNonRetryableApplicationError("no route for job "+strconv.Quote(in.GetJob())+" in an allowed, served provider", agent.NoRouteType, nil)
	}
	return &agentv1.ModelChoice{Job: in.GetJob(), Flex: agentv1.Flex_FLEX_PINNED, Config: "scripted", Revision: "1", Order: []*agentv1.Route{c.route}}, nil
}

type refusal string

func (r refusal) CallModel(context.Context, *agentv1.CallModelInput) (*agentv1.CallModelOutput, error) {
	return nil, temporal.NewNonRetryableApplicationError("model refused: the request is out of scope", "Refusal", nil, agent.Refusal{Category: string(r)})
}

// script answers with the turn after the assistant replies its context holds.
type script []*agentv1.CallModelOutput

func (s script) CallModel(_ context.Context, in *agentv1.CallModelInput) (*agentv1.CallModelOutput, error) {
	replies := 0
	for _, m := range in.GetContext().GetMessages() {
		if m.GetRole() == "assistant" {
			replies++
		}
	}
	if replies >= len(s) {
		return nil, temporal.NewNonRetryableApplicationError("the script has no more turns", "Unscripted", nil)
	}
	return s[replies], nil
}

// Box is the sandbox: a directory standing for /workspace, whose
// commands run on the host, under the stats project's environment.
type Box struct {
	Dir, Stats string
}

// Put writes a file under the box.
func (b *Box) Put(_ context.Context, in *sandboxv1.PutFileInput) (*sandboxv1.PutFileResult, error) {
	path := filepath.Join(b.Dir, in.GetPath())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return &sandboxv1.PutFileResult{}, os.WriteFile(path, in.GetData(), 0o644)
}

// Get reads a file under the box.
func (b *Box) Get(_ context.Context, in *sandboxv1.GetFileInput) (*sandboxv1.GetFileResult, error) {
	data, err := os.ReadFile(filepath.Join(b.Dir, in.GetPath()))
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError(in.GetPath()+": no such file", "NotFound", nil)
	}
	return &sandboxv1.GetFileResult{Data: data}, nil
}

// storeClient reaches the object store through the URLs a grant mints, bounded
// as every outbound call is.
var storeClient = kit.NewClient(5 * time.Minute)

// Fetch writes the object a URL names to its path under the box, once its
// size and sha256 match. A store's 4xx it refuses unretried, as the sandbox
// does.
func (b *Box) Fetch(ctx context.Context, in *sandboxv1.FetchInput) (*sandboxv1.FetchResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.GetUrl(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := storeClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 == 4 {
		return nil, temporal.NewNonRetryableApplicationError("the store answered "+resp.Status+" to fetch "+in.GetPath()+"; grant a new URL", execdv1.Code_CODE_FAILED_PRECONDITION.String(), nil)
	}
	data, err := kit.ReadAll(resp.Body, int64(in.GetSize())+1)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if resp.StatusCode != http.StatusOK || uint64(len(data)) != in.GetSize() || hex.EncodeToString(sum[:]) != in.GetSha256() {
		return nil, errors.New(in.GetPath() + ": not the object staged")
	}
	path := filepath.Join(b.Dir, strings.TrimPrefix(in.GetPath(), "/workspace/"))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return &sandboxv1.FetchResult{Path: in.GetPath()}, os.WriteFile(path, data, 0o644)
}

// Deposit uploads a file under the box to a URL, and is the object it wrote.
// A store's 4xx it refuses unretried, as the sandbox does.
func (b *Box) Deposit(ctx context.Context, in *sandboxv1.DepositInput) (*sandboxv1.DepositResult, error) {
	data, err := os.ReadFile(filepath.Join(b.Dir, strings.TrimPrefix(in.GetPath(), "/workspace/")))
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError(in.GetPath()+": no such file", "NotFound", nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, in.GetUrl(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	resp, err := storeClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 == 4 {
		return nil, temporal.NewNonRetryableApplicationError("the store answered "+resp.Status+" to deposit "+in.GetPath()+"; grant a new URL", execdv1.Code_CODE_FAILED_PRECONDITION.String(), nil)
	}
	if resp.StatusCode/100 != 2 {
		return nil, errors.New("the store answered " + resp.Status + " to deposit " + in.GetPath())
	}
	sum := sha256.Sum256(data)
	return &sandboxv1.DepositResult{Key: in.GetKey(), Sha256: hex.EncodeToString(sum[:]), Size: uint64(len(data))}, nil
}

// Run runs a command with /workspace and /tmp read as the box's own, and its
// output read back as the sandbox's.
func (b *Box) Run(ctx context.Context, in *sandboxv1.RunInput) (*sandboxv1.RunResult, error) {
	command := strings.NewReplacer("/workspace", b.Dir, "/tmp/", b.Dir+"/tmp/").Replace(in.GetArgs().GetCommand())
	cmd := exec.CommandContext(ctx, "uv", "run", "--quiet", "--frozen", "--project", b.Stats, "--", "sh", "-c", command)
	cmd.Dir = b.Dir
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, err
	}
	state := &execdv1.State{Status: execdv1.Status_STATUS_EXITED}
	if exit != nil {
		state.Exit = int32(exit.ExitCode())
	}
	return &sandboxv1.RunResult{Process: "p1", State: state, Output: strings.ReplaceAll(strings.TrimSpace(string(output)), b.Dir, "/workspace")}, nil
}

// Lease answers run's request for a sandbox and its request for a lease on it.
func Lease(t *testing.T, c client.Client, run client.WorkflowRun) {
	t.Helper()
	Asked(t, c, run, sandboxv1.RequestSignalName, 1)
	Signal(t, c, run.GetID(), sandboxv1.SandboxAssignSignalName, &sandboxv1.SandboxAssignInput{SandboxId: Sandbox})
	Asked(t, c, run, sandboxv1.LeaseRequestSignalName, 1)
	Signal(t, c, run.GetID(), sandboxv1.SandboxLeaseGrantSignalName, &sandboxv1.SandboxLeaseGrantInput{Lease: &sandboxv1.Lease{
		SandboxId: Sandbox, TaskQueue: SandboxQueue, Mode: sandboxv1.Mode_MODE_WRITE,
		Expiry: timestamppb.New(time.Now().Add(time.Hour)), RenewBefore: durationpb.New(5 * time.Minute),
	}})
}

// Signal signals the workflow id.
func Signal(t *testing.T, c client.Client, id, name string, arg any) {
	t.Helper()
	if err := c.SignalWorkflow(t.Context(), id, "", name, arg); err != nil {
		t.Fatal(err)
	}
}

// Cancel cancels run and waits until it has.
func Cancel(t *testing.T, c client.Client, run client.WorkflowRun) {
	t.Helper()
	if err := c.CancelWorkflow(t.Context(), run.GetID(), ""); err != nil {
		t.Fatal(err)
	}
	if err := run.Get(t.Context(), nil); !temporal.IsCanceledError(err) {
		t.Fatalf("want cancelled, got %v", err)
	}
}

// Write writes run's history to file, as `temporal workflow show --output
// json` writes it, the recording host's name in sticky queues reading replay.
func Write(t *testing.T, c client.Client, run client.WorkflowRun, file string) {
	t.Helper()
	data, err := temporalproto.CustomJSONMarshalOptions{Indent: "  "}.Marshal(History(t, c, run))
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

// Asked waits until the run has sent signal the n-th time and gone back to waiting.
func Asked(t *testing.T, c client.Client, run client.WorkflowRun, signal string, n int) {
	t.Helper()
	for {
		var sent, delivered int64
		sends := 0
		for _, e := range History(t, c, run).GetEvents() {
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

// Child waits until the workflow id has started, and is its run.
func Child(t *testing.T, c client.Client, id string) client.WorkflowRun {
	t.Helper()
	for {
		if _, err := c.DescribeWorkflow(t.Context(), id, ""); err == nil {
			return c.GetWorkflow(t.Context(), id, "")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// ContinuedAsNew waits until run has continued as new.
func ContinuedAsNew(t *testing.T, c client.Client, run client.WorkflowRun) {
	t.Helper()
	for {
		for _, e := range History(t, c, run).GetEvents() {
			if e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Resulted waits until the Operant's Result holds an output.
func Resulted(t *testing.T, c client.Client, run client.WorkflowRun) {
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

// History is run's history, every event.
func History(t *testing.T, c client.Client, run client.WorkflowRun) *historypb.History {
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
