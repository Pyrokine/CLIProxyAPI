// Package copilot adapts Copilot's Responses wire format without changing other providers.
package copilot

import (
	"context"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/claude"
	chat "github.com/Pyrokine/CLIProxyAPI/v6/internal/translator/codex/openai/chat-completions"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

var responses = func() *translator.Registry {
	r := translator.NewRegistry()
	register := func(
		format translator.Format,
		request translator.RequestTransform,
		response translator.ResponseTransform,
	) {
		nonStream := response.NonStream
		response.NonStream = func(ctx context.Context, model string, original, input, body []byte, state *any) []byte {
			kind := "response.completed"
			if gjson.GetBytes(body, "status").String() == "incomplete" {
				kind = "response.incomplete"
			}
			event := append([]byte(`{"type":"`+kind+`","response":`), body...)
			return nonStream(ctx, model, original, input, append(event, '}'), state)
		}
		r.Register(format, translator.FormatOpenAIResponse, request, response)
	}
	register(
		translator.FormatOpenAI, chat.ConvertOpenAIRequestToCodex, translator.ResponseTransform{
			Stream: chat.ConvertCodexResponseToOpenAI, NonStream: chat.ConvertCodexResponseToOpenAINonStream,
		},
	)
	register(
		translator.FormatClaude, claude.ConvertClaudeRequestToCodex, translator.ResponseTransform{
			Stream: claude.ConvertCodexResponseToClaude, NonStream: claude.ConvertCodexResponseToClaudeNonStream,
		},
	)
	return r
}()

func RegistryFor(client, upstream translator.Format) *translator.Registry {
	if upstream == translator.FormatOpenAIResponse && responses.HasRequestTransformer(client, upstream) {
		return responses
	}
	return translator.Default()
}
