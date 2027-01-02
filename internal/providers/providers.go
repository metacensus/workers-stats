// Package providers holds the model providers the workers offer beside the
// library's anthropic, openrouter and openai.
package providers

import (
	"go.uber.org/fx"

	agent "github.com/metacensus/library-agents/lib/agent/v1"
)

// Chat is the name of the OpenRouter Chat Completions provider, whose key file
// MODEL_PROVIDER_CHAT_OPENROUTER_KEY_FILE names. A worker serves it only where
// MODEL_PROVIDERS lists it, and no job routes to it unless its config does.
const Chat = "chat-openrouter"

// chatURL is the base URL the chat provider posts to, at /chat/completions.
const chatURL = "https://openrouter.ai/api/v1"

// Module provides the chat provider to the fx group providers.
var Module = fx.Module("providers",
	fx.Provide(
		fx.Annotate(newChat, fx.As(new(agent.Provider)), fx.ResultTags(`group:"providers"`)),
	),
)

func newChat() (*agent.OpenAI, error) { return agent.NewOpenAICompatibleAs(Chat, chatURL) }
