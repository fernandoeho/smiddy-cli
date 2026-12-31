// Package agent runs one phase of the pipeline as a Claude tool-use loop.
package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Request is one model call. Messages only ever grow, which keeps the prompt cache valid.
type Request struct {
	System   string
	Tools    []anthropic.ToolUnionParam
	Messages []anthropic.MessageParam
}

// Model is the part of the Claude API the loop needs. Tests replace it.
type Model interface {
	Send(ctx context.Context, request Request) (*anthropic.Message, error)
}

// Claude calls the Claude API.
type Claude struct {
	client anthropic.Client
	model  string
	effort string
}

// NewClaude resolves credentials from the environment or an `ant auth login` profile.
func NewClaude(model, effort string, options ...option.RequestOption) *Claude {
	return &Claude{client: anthropic.NewClient(options...), model: model, effort: effort}
}

func (c *Claude) Send(ctx context.Context, request Request) (*anthropic.Message, error) {
	params := anthropic.MessageNewParams{
		Model:        c.model,
		MaxTokens:    64000,
		System:       []anthropic.TextBlockParam{{Text: request.System}},
		Tools:        request.Tools,
		Messages:     request.Messages,
		CacheControl: anthropic.NewCacheControlEphemeralParam(),
	}
	if c.effort != "" {
		params.OutputConfig = anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(c.effort)}
	}
	// Large responses outlast HTTP timeouts unless they are streamed.
	stream := c.client.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	message := &anthropic.Message{}
	for stream.Next() {
		if err := message.Accumulate(stream.Current()); err != nil {
			return nil, err
		}
	}
	err := stream.Err()
	var apiError *anthropic.Error
	if errors.As(err, &apiError) && apiError.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("not signed in to the Claude API. Run `ant auth login` or set ANTHROPIC_API_KEY: %w", err)
	}
	return message, err
}
