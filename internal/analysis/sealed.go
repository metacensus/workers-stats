package analysis

import (
	"errors"
	"strings"
	"time"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	operantv1 "github.com/metacensus/library-agents/gen/operant/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// RegisterAnalyzer registers Analyzer(name, sandbox, kind) on w, a run whose
// sandbox lease is denied as not sealed posting the Analysis Failed: the
// denial ends the Operant before Prepare, which no hook of its sees.
func RegisterAnalyzer(w worker.WorkflowRegistry, name, sandbox string, kind mcv1.AnalysisSandbox_Kind) {
	operant.Register(sealed{w}, Analyzer(name, sandbox, kind))
}

// sealed registers an Analyzer's workflow wrapped in failUnsealed.
type sealed struct{ worker.WorkflowRegistry }

func (s sealed) RegisterWorkflowWithOptions(w any, options workflow.RegisterOptions) {
	run := w.(func(workflow.Context, converter.RawValue, *operantv1.Resume) error)
	s.WorkflowRegistry.RegisterWorkflowWithOptions(func(ctx workflow.Context, charter converter.RawValue, resume *operantv1.Resume) error {
		return failUnsealed(ctx, charter, run(ctx, charter, resume))
	}, options)
}

// failUnsealed posts the Analysis Failed when err denies the lease of a
// sandbox not sealed, and returns err otherwise.
func failUnsealed(ctx workflow.Context, raw converter.RawValue, err error) error {
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != "SandboxLeaseDenied" {
		return err
	}
	_, reason, ok := strings.Cut(app.Message(), "sandbox not sealed: ")
	if !ok {
		return err
	}
	reason, _, _ = strings.Cut(reason, " (type: ")
	var charter *mcv1.AnalysisGetRequest
	if converter.GetDefaultDataConverter().FromPayload(raw.Payload(), &charter) != nil {
		return err
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: bounded})
	return fail(ctx, charter, "the stats sandbox is not sealed: "+reason)
}
