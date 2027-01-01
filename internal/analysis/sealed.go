package analysis

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/workers/config"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// spendLimitChange gates failing an Analysis the agent's spent budget stopped.
const spendLimitChange = "spend-limit-fails"

// analyzerRefusedChange gates failing an Analysis whose findings the model declined to write.
const analyzerRefusedChange = "analyzer-refused-fails"

// A lease denial ends the Operant before Prepare, which no hook sees.
func RegisterAnalyzer(w worker.WorkflowRegistry, cfg *config.Config, name, sandbox string, kind mcv1.AnalysisSandbox_Kind, models Models) {
	operant.Register(sealed{w}, cfg, Analyzer(name, sandbox, kind, models))
}

type sealed struct{ worker.WorkflowRegistry }

func (s sealed) RegisterWorkflowWithOptions(w any, options workflow.RegisterOptions) {
	run, ok := w.(func(workflow.Context, converter.RawValue, *operantv1.Resume, *operantv1.Origin) (*operantv1.Result, error))
	if !ok {
		panic(fmt.Sprintf("operant %q: workflow is %T, not func(workflow.Context, converter.RawValue, *operantv1.Resume, *operantv1.Origin) (*operantv1.Result, error)", options.Name, w))
	}
	s.WorkflowRegistry.RegisterWorkflowWithOptions(func(ctx workflow.Context, charter converter.RawValue, resume *operantv1.Resume, origin *operantv1.Origin) (*operantv1.Result, error) {
		result, err := run(ctx, charter, resume, origin)
		return result, failUnrouted(ctx, charter, failUnsealed(ctx, charter, failSpent(ctx, charter, failRefused(ctx, charter, err))))
	}, options)
}

// failRefused posts the Analysis Failed with refusedWhy when the model
// refused a turn, logging the cause; the post runs disconnected so a
// cancellation cannot drop it.
func failRefused(ctx workflow.Context, raw converter.RawValue, err error) error {
	category, ok := Refusal(err)
	if !ok || workflow.GetVersion(ctx, analyzerRefusedChange, workflow.DefaultVersion, 1) == workflow.DefaultVersion {
		return err
	}
	var charter *mcv1.AnalysisGetRequest
	if converter.GetDefaultDataConverter().FromPayload(raw.Payload(), &charter) != nil {
		return err
	}
	workflow.GetLogger(ctx).Error("analysis stopped by the model's refusal", "analysisId", charter.GetAnalysisId(), "detail", err.Error(), "refusalCategory", category)
	ctx, _ = workflow.NewDisconnectedContext(ctx)
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
	return fail(ctx, charter, refusedWhy)
}

// failSpent posts the Analysis Failed with spentWhy when the agent's spent
// budget ended its run, logging the cause.
func failSpent(ctx workflow.Context, raw converter.RawValue, err error) error {
	if !Spent(err) || workflow.GetVersion(ctx, spendLimitChange, workflow.DefaultVersion, 1) == workflow.DefaultVersion {
		return err
	}
	var charter *mcv1.AnalysisGetRequest
	if converter.GetDefaultDataConverter().FromPayload(raw.Payload(), &charter) != nil {
		return err
	}
	workflow.GetLogger(ctx).Error("analysis stopped by the agent's spent budget", "analysisId", charter.GetAnalysisId(), "detail", err.Error())
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
	return fail(ctx, charter, spentWhy)
}

// failUnrouted posts a fault when the worker's model config holds no route
// for the job, or the worker reads none, either of which ends the run before
// its first lease. No marker gates it: a run meets it only where it chose its
// model, which no run recorded before it did.
func failUnrouted(ctx workflow.Context, raw converter.RawValue, err error) error {
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || (app.Type() != agent.NoRouteType && app.Type() != agent.NoModelConfigType) {
		return err
	}
	var charter *mcv1.AnalysisGetRequest
	if converter.GetDefaultDataConverter().FromPayload(raw.Payload(), &charter) != nil {
		return err
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
	return fault(ctx, charter, "no model for job "+AnalyzeJob+": "+app.Message())
}

func failUnsealed(ctx workflow.Context, raw converter.RawValue, err error) error {
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != operant.LeaseDeniedType {
		return err
	}
	var denied operant.LeaseDenied
	if app.Details(&denied) != nil || denied.Cause != sandboxv1.DenyCause_DENY_CAUSE_NOT_SEALED {
		return err
	}
	// The reason is what follows the library's prefix; a denial worded
	// otherwise carries it after the lease's, or is the whole message.
	reason, found := strings.CutPrefix(app.Message(), "sandbox lease denied: ")
	if !found {
		reason = app.Message()
	}
	reason = strings.TrimPrefix(reason, "sandbox not sealed: ")
	reason, _, _ = strings.Cut(reason, " (type: ")
	var charter *mcv1.AnalysisGetRequest
	if converter.GetDefaultDataConverter().FromPayload(raw.Payload(), &charter) != nil {
		return err
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
	return fault(ctx, charter, "the stats sandbox is not sealed: "+reason)
}
