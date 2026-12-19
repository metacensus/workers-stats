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
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// A lease denial ends the Operant before Prepare, which no hook sees.
func RegisterAnalyzer(w worker.WorkflowRegistry, name, sandbox string, kind mcv1.AnalysisSandbox_Kind) {
	operant.Register(sealed{w}, Analyzer(name, sandbox, kind))
}

type sealed struct{ worker.WorkflowRegistry }

func (s sealed) RegisterWorkflowWithOptions(w any, options workflow.RegisterOptions) {
	run, ok := w.(func(workflow.Context, converter.RawValue, *operantv1.Resume) error)
	if !ok {
		panic(fmt.Sprintf("operant %q: workflow is %T, not func(workflow.Context, converter.RawValue, *operantv1.Resume) error", options.Name, w))
	}
	s.WorkflowRegistry.RegisterWorkflowWithOptions(func(ctx workflow.Context, charter converter.RawValue, resume *operantv1.Resume) error {
		return failUnsealed(ctx, charter, run(ctx, charter, resume))
	}, options)
}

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
	return fault(ctx, charter, "the stats sandbox is not sealed: "+reason)
}
