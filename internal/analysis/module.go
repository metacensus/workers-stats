package analysis

import (
	"errors"
	"net/http"
	"os"
	"time"

	"go.temporal.io/sdk/worker"
	"go.uber.org/fx"

	"github.com/metacensus/workers-stats/internal/api"
)

// Module serves the Operant's activities against METACENSUS_API_URL, with
// the bearer token in METACENSUS_API_TOKEN_FILE.
var Module = fx.Module("analysis",
	fx.Provide(clientFromEnv, func(c *api.Client) Rows { return ResultRows{API: c} }),
	fx.Invoke(func(w worker.ActivityRegistry, c *api.Client, r Rows) {
		(&Activities{API: c, Rows: r}).Register(w)
	}),
)

func clientFromEnv() (*api.Client, error) {
	c := &api.Client{
		BaseURL:   os.Getenv("METACENSUS_API_URL"),
		TokenFile: os.Getenv("METACENSUS_API_TOKEN_FILE"),
		HTTP:      &http.Client{Timeout: time.Minute},
	}
	if c.BaseURL == "" || c.TokenFile == "" {
		return nil, errors.New("METACENSUS_API_URL and METACENSUS_API_TOKEN_FILE are required")
	}
	return c, nil
}
