//go:build integration

// Package e2e prepares stats sandboxes through library-agents' e2e harness:
// Temporal, its workers, an object store and a cluster in containers, the
// sandbox the stats-python image make test-integration builds.
package e2e

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"go.temporal.io/sdk/worker"

	"github.com/metacensus/library-agents/e2e/harness"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/grant"
	"github.com/metacensus/library-agents/lib/workers/config"
	"github.com/metacensus/workers-stats/internal/analysis"
)

// bucket is the harness's bucket the corpus is staged in.
const bucket = "data"

func TestMain(m *testing.M) {
	harness.Main(m, harness.App{
		Operants: func(w worker.WorkflowRegistry, cfg *config.Config) {
			operant.Register(w, cfg, analysis.PrepareProject())
		},
		// Grant runs on the operant worker, as the stats worker serves it.
		Activities: func(w worker.ActivityRegistry) {
			sandboxv1.RegisterGrantsActivities(w, podGrants{})
		},
		Types: func(context.Context, harness.Env) ([]harness.Type, error) {
			image := os.Getenv("STATS_SANDBOX_IMAGE")
			if image == "" {
				return nil, errors.New("STATS_SANDBOX_IMAGE is unset; make test-integration builds and sets it")
			}
			return []harness.Type{{Name: analysis.PythonSandbox, Image: image, Toolsets: []string{"command"}}}, nil
		},
	})
}

// pods mints URLs to the store at the address pods reach it by, its
// PodEndpoint, which the harness hands a Scenario; stage sets it before any
// Operant asks for a grant.
var pods atomic.Pointer[grant.S3]

// podGrants serves Grant through pods.
type podGrants struct{}

func (podGrants) Grant(ctx context.Context, in *sandboxv1.GrantInput) (*sandboxv1.GrantResult, error) {
	g := pods.Load()
	if g == nil {
		return nil, errors.New("no test has staged a corpus, so no grant reaches the store")
	}
	return g.Grant(ctx, in)
}

func credentials(id, secret string) aws.CredentialsProvider {
	return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: id, SecretAccessKey: secret}, nil
	})
}
