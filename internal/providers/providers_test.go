package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/fx"

	agentv1 "github.com/metacensus/library-agents/gen/agent/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	"github.com/metacensus/library-agents/lib/workers/config/configtest"
)

// start builds the model-calling activities from the chat provider beside the
// library's built-in Anthropic provider, under env.
func start(t *testing.T, env map[string]string) error {
	t.Helper()
	var activities struct {
		fx.In
		Providers []agent.Provider `group:"providers"`
	}
	app := fx.New(
		fx.NopLogger,
		Module,
		fx.Provide(fx.Annotate(agent.NewAnthropic, fx.As(new(agent.Provider)), fx.ResultTags(`group:"providers"`))),
		fx.Supply(configtest.New(t, env)),
		fx.Provide(func(in agent.ProvidersIn) (agentv1.AgentsActivities, error) { return agent.NewProviders(in) }),
		fx.Populate(&activities),
		fx.Invoke(func(agentv1.AgentsActivities) {}),
	)
	return app.Err()
}

func TestModule(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("sk-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{
			name: "success - a worker that does not list the chat provider starts unchanged",
			env:  map[string]string{"MODEL_PROVIDERS": "anthropic", "MODEL_PROVIDER_ANTHROPIC_KEY_FILE": key},
		},
		{
			name: "success - a worker that lists it serves it from its own key file",
			env: map[string]string{
				"MODEL_PROVIDERS":                         "anthropic," + Chat,
				"MODEL_PROVIDER_ANTHROPIC_KEY_FILE":       key,
				"MODEL_PROVIDER_CHAT_OPENROUTER_KEY_FILE": key,
			},
		},
		{
			name:    "error - listing it without its key file stops the start",
			env:     map[string]string{"MODEL_PROVIDERS": Chat},
			wantErr: "MODEL_PROVIDER_CHAT_OPENROUTER_KEY_FILE is required",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := start(t, tt.env)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("got error %v, want one holding %q", err, tt.wantErr)
			}
		})
	}
}

func TestChat_nameIsAccepted(t *testing.T) {
	if _, err := newChat(); err != nil {
		t.Fatal(err)
	}
}

// The library refuses the names openrouter and openrouter-<suffix>, which its
// own OpenRouter provider and its second keys hold.
func TestChat_reservedNameIsRefused(t *testing.T) {
	if _, err := agent.NewOpenAICompatibleAs("openrouter-chat", chatURL); err == nil {
		t.Fatal("openrouter-chat was accepted")
	}
}
