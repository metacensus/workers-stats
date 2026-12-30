package analysis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/grant"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	"github.com/metacensus/library-api/go/kit"
)

// stageByURLChange gates staging each file in the store for the sandbox to
// fetch, and After holding the staged plan and rows to their sha256 there.
const stageByURLChange = "stage-by-url"

// sandboxFaultChange gates ending the Operant when sha256sum leaves a staged
// file without a sum and does not exit 1, as it does naming a file it cannot
// read: the sandbox is at fault, not the agent.
const sandboxFaultChange = "staged-sandbox-fault"

// regrantChange gates granting a staged file's URL again, and fetching it
// once more, when the sandbox refuses the first as a store refuses a URL past
// its expiry: a URL lives for grant.Expiry, which a backed-up sandbox queue,
// or Fetch's retries, can outlast.
const regrantChange = "regrant-refused-url"

// resultsByDepositChange gates After having the sandbox deposit the results
// in the store, and FinishAnalysis reading them there, so neither the file
// nor the post rides in history.
const resultsByDepositChange = "results-by-deposit"

// Staged is a file staged in the store: the path under /workspace a sandbox
// fetches it to, and the object holding it.
type Staged struct {
	Path string `json:"path"`
	Key  string `json:"key"`
	// Sha256 is in lowercase hex.
	Sha256 string `json:"sha256"`
	Size   uint64 `json:"size"`
}

// Digests is the plan and rows After holds the sandbox's to.
type Digests struct {
	Plan Staged `json:"plan"`
	Rows Staged `json:"rows"`
}

// digest is data as a file at path, under no key.
func digest(path string, data []byte) Staged {
	sum := sha256.Sum256(data)
	return Staged{Path: path, Sha256: hex.EncodeToString(sum[:]), Size: uint64(len(data))}
}

// GrantsFromEnv is the store STATS_STORE_BUCKET names, in AWS_REGION, its
// credential the AWS SDK's default chain.
func GrantsFromEnv() (*grant.S3, error) {
	bucket, region := os.Getenv("STATS_STORE_BUCKET"), os.Getenv("AWS_REGION")
	if bucket == "" || region == "" {
		return nil, errors.New("STATS_STORE_BUCKET and AWS_REGION are required")
	}
	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
	if err != nil {
		return nil, err
	}
	return &grant.S3{Bucket: bucket, Region: region, Credentials: cfg.Credentials}, nil
}

// Store is the bucket Grants mints URLs to. The operant worker writes and
// reads a file there through a URL of its own minting, as a sandbox does.
// storeClient reaches the object store through the URLs a grant mints, bounded
// as every outbound call is.
var storeClient = kit.NewClient(storeTimeout)

// storeTimeout bounds one transfer to or from the object store.
const storeTimeout = 5 * time.Minute

type Store struct {
	Grants *grant.S3
}

// stage writes each of paths' files to the store under a key of the
// activity's own, and is each as Fetch takes it, in order.
func (s *Store) stage(ctx context.Context, files map[string][]byte, paths ...string) ([]Staged, error) {
	info := activity.GetInfo(ctx)
	staged := make([]Staged, 0, len(paths))
	for _, path := range paths {
		f := digest(path, files[path])
		f.Key = "stats/" + info.WorkflowExecution.RunID + "/" + info.ActivityID + "/" + path
		if err := s.put(ctx, f.Key, files[path]); err != nil {
			return nil, err
		}
		activity.RecordHeartbeat(ctx)
		staged = append(staged, f)
	}
	return staged, nil
}

func (s *Store) put(ctx context.Context, key string, data []byte) error {
	resp, err := s.do(ctx, key, sandboxv1.GrantAccess_GRANT_ACCESS_WRITE, bytes.NewReader(data))
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// get reads f's object, held to its size and sha256.
func (s *Store) get(ctx context.Context, f Staged) ([]byte, error) {
	resp, err := s.do(ctx, f.Key, sandboxv1.GrantAccess_GRANT_ACCESS_READ, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := kit.ReadAll(resp.Body, int64(f.Size)+1)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", f.Key, err)
	}
	if digest(f.Path, data) != (Staged{Path: f.Path, Sha256: f.Sha256, Size: f.Size}) {
		return nil, fmt.Errorf("read %s: not the object deposited", f.Key)
	}
	return data, nil
}

// do reaches key's object, with body, through a URL of access the worker
// mints, and is the store's 2xx answer.
func (s *Store) do(ctx context.Context, key string, access sandboxv1.GrantAccess, body io.Reader) (*http.Response, error) {
	g, err := s.Grants.Grant(ctx, &sandboxv1.GrantInput{Key: key, Access: access})
	if err != nil {
		return nil, err
	}
	method, verb := http.MethodGet, "read"
	if access == sandboxv1.GrantAccess_GRANT_ACCESS_WRITE {
		method, verb = http.MethodPut, "write"
	}
	req, err := http.NewRequestWithContext(ctx, method, g.GetUrl(), body)
	if err != nil {
		return nil, unsigned(verb, key, err)
	}
	resp, err := storeClient.Do(req)
	if err != nil {
		return nil, unsigned(verb, key, err)
	}
	if resp.StatusCode/100 != 2 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%s %s: the store answered %s", verb, key, resp.Status)
	}
	return resp, nil
}

// unsigned is err naming key and not the URL, whose signature stays out of
// the error, which history holds.
func unsigned(verb, key string, err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return fmt.Errorf("%s %s: %s: %w", verb, key, u.Op, u.Err)
	}
	return fmt.Errorf("%s %s: %w", verb, key, err)
}

// fetch has the sandbox fetch each staged file, through a read URL Grant
// mints on this worker's queue. A Fetch the sandbox refuses as a failed
// precondition, as it refuses a store's 4xx, is granted a new URL and fetched
// once more.
func fetch(ctx workflow.Context, sandbox *sandboxv1.Handle, staged []Staged) error {
	for _, f := range staged {
		if err := fetchRegranted(ctx, sandbox, f); err != nil {
			return err
		}
	}
	return nil
}

// fetchRegranted has the sandbox fetch f, granting it a new URL and fetching
// it once more when the sandbox refuses the first.
func fetchRegranted(ctx workflow.Context, sandbox *sandboxv1.Handle, f Staged) error {
	err := fetchOne(ctx, sandbox, f)
	if refusedURL(err) && workflow.GetVersion(ctx, regrantChange, workflow.DefaultVersion, 1) == 1 {
		err = fetchOne(ctx, sandbox, f)
	}
	return err
}

// fetchOne grants a read URL to f's object and has the sandbox fetch it.
func fetchOne(ctx workflow.Context, sandbox *sandboxv1.Handle, f Staged) error {
	g, err := sandboxv1.Grant(ctx, &sandboxv1.GrantInput{Key: f.Key, Access: sandboxv1.GrantAccess_GRANT_ACCESS_READ})
	if err != nil {
		return err
	}
	in := &sandboxv1.FetchInput{Url: g.GetUrl(), Path: "/workspace/" + f.Path, Sha256: f.Sha256, Size: f.Size}
	_, err = sandboxv1.Fetch(ctx, in, sandboxv1.NewFetchActivityOptions().WithTaskQueue(sandbox.GetTaskQueue()))
	return err
}

// deposit has the sandbox upload path to the store, under a key of the run's
// own, through a write URL Grant mints on this worker's queue, and is the
// object it wrote, under the key granted. A Deposit the sandbox refuses as a
// failed precondition is granted a new URL and deposited once more; one
// answering another key is refused.
func deposit(ctx workflow.Context, sandbox *sandboxv1.Handle, path string) (Staged, error) {
	key := "stats/" + workflow.GetInfo(ctx).WorkflowExecution.RunID + "/" + path
	r, err := depositOne(ctx, sandbox, path, key)
	if refusedURL(err) {
		r, err = depositOne(ctx, sandbox, path, key)
	}
	if err == nil && r.GetKey() != key {
		err = fmt.Errorf("the sandbox deposited %s as %q, not the key granted", path, r.GetKey())
	}
	return Staged{Path: path, Key: key, Sha256: r.GetSha256(), Size: r.GetSize()}, err
}

func depositOne(ctx workflow.Context, sandbox *sandboxv1.Handle, path, key string) (*sandboxv1.DepositResult, error) {
	g, err := sandboxv1.Grant(ctx, &sandboxv1.GrantInput{Key: key, Access: sandboxv1.GrantAccess_GRANT_ACCESS_WRITE})
	if err != nil {
		return nil, err
	}
	in := &sandboxv1.DepositInput{Path: "/workspace/" + path, Url: g.GetUrl(), Key: key}
	return sandboxv1.Deposit(ctx, in, sandboxv1.NewDepositActivityOptions().WithTaskQueue(sandbox.GetTaskQueue()))
}

// refusedURL is whether the sandbox refused err's transfer as a failed
// precondition, as it refuses a store's 4xx.
func refusedURL(err error) bool {
	var app *temporal.ApplicationError
	return errors.As(err, &app) && app.Type() == execdv1.Code_CODE_FAILED_PRECONDITION.String()
}

// holdsStaged holds each file in the sandbox to want's sha256, by sha256sum
// there: a file that differs, or that sha256sum exits 1 without a sum of, is
// feedback, naming it. A file left without a sum otherwise ends the Operant.
func holdsStaged(ctx workflow.Context, sandbox *sandboxv1.Handle, want ...Staged) error {
	command := "cd /workspace && sha256sum"
	for _, f := range want {
		command += " " + f.Path
	}
	exit, err := handle.Run(ctx, sandbox, command, time.Minute)
	if err != nil {
		return Ends(err)
	}
	sums := map[string]string{}
	for line := range strings.Lines(exit.Output) {
		if sum, path, ok := strings.Cut(strings.TrimSpace(line), "  "); ok {
			sums[path] = sum
		}
	}
	unread := exit.State.GetStatus() == execdv1.Status_STATUS_EXITED && exit.State.GetExit() == 1
	for _, f := range want {
		sum, ok := sums[f.Path]
		if !ok && !unread && workflow.GetVersion(ctx, sandboxFaultChange, workflow.DefaultVersion, 1) == 1 {
			return Ends(fmt.Errorf("sha256sum ended %s, exit %d, without a sum of %s", exit.State.GetStatus(), exit.State.GetExit(), f.Path))
		}
		if sum != f.Sha256 {
			return Feedback(fmt.Sprintf("%s is not the file staged: leave the plan and inputs as they are", f.Path))
		}
	}
	return nil
}
