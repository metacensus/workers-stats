//go:build integration

// Package e2e prepares stats sandboxes through library-agents' e2e harness:
// Temporal, its workers, an object store and a cluster in containers, the
// sandbox the stats-python image make test-integration builds.
package e2e

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"go.temporal.io/sdk/worker"

	"github.com/metacensus/library-agents/e2e/harness"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/grant"
	"github.com/metacensus/workers-stats/internal/analysis"
)

// bucket is the harness's bucket the corpus is staged in.
const bucket = "data"

func TestMain(m *testing.M) {
	harness.Main(m, harness.App{
		Operants: func(w worker.WorkflowRegistry) {
			operant.Register(w, analysis.PrepareProject())
		},
		// Grant runs on the operant worker, as the stats worker serves it,
		// minting URLs to the store at the address pods reach it by. The
		// harness sets that address and the store's credential before any
		// worker starts.
		Activities: func(w worker.ActivityRegistry) {
			sandboxv1.RegisterGrantsActivities(w, &grant.S3{
				Bucket: "http://" + os.Getenv("SANDBOX_STORE_ADDRESS") + "/" + bucket, Region: "us-east-1",
				Credentials: credentials(os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY")),
			})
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

func credentials(id, secret string) aws.CredentialsProvider {
	return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: id, SecretAccessKey: secret}, nil
	})
}
