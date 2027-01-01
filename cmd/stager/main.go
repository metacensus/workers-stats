// Command stager stages a research project in the stats store as the
// stats.v1.ProjectCorpus the stats agent's Prepare reads, and prints it.
//
//	stager -name demo -url https://github.com/org/demo.git -prefix stats/corpus/demo -phase 1
//
// The store is STATS_STORE_BUCKET in AWS_REGION, its credential the AWS SDK's
// default chain, as the operant worker reads it. The research repositories'
// read credential is the file STAGER_TOKEN_FILE names, or -token-file; it is
// sent only over https to the origin of the project's repository, and is
// never logged. Everything is written under -prefix.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"

	statsv1 "github.com/metacensus/workers-stats/gen/stats/v1"
	"github.com/metacensus/workers-stats/internal/analysis"
	"github.com/metacensus/workers-stats/internal/stager"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "stager:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		name      = flag.String("name", "", "the project's work tree under /workspace")
		url       = flag.String("url", "", "the project repository's URL")
		prefix    = flag.String("prefix", "", "where in the store every object is written")
		phase     = flag.Uint("phase", 0, "the project's phase")
		tokenFile = flag.String("token-file", os.Getenv("STAGER_TOKEN_FILE"), "a file holding the read credential; empty reads without one")
	)
	flag.Parse()

	var token string
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			return fmt.Errorf("the credential file: %w", err)
		}
		if token = strings.TrimSpace(string(b)); token == "" {
			return fmt.Errorf("the credential file %s is empty", *tokenFile)
		}
	}
	grants, err := analysis.GrantsFromEnv()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	s := &stager.Stager{
		Name: *name, URL: *url, Prefix: *prefix, Phase: uint32(*phase),
		Grants: grants, Token: token,
		Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
	}
	corpus, err := s.Stage(ctx)
	if err != nil {
		return err
	}
	return show(corpus)
}

func show(corpus *statsv1.ProjectCorpus) error {
	out, err := stager.MarshalCorpus(corpus)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(out))
	return err
}
