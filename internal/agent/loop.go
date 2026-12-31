package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Tool is something Claude can call. An error from Run goes back to Claude, which can correct itself.
type Tool struct {
	Name        string
	Description string
	Properties  map[string]any
	Required    []string
	Run         func(ctx context.Context, input json.RawMessage) (string, error)
	// Final ends the phase when Run succeeds.
	Final bool
}

// StopError is returned by a tool's Run to end the phase as failed,
// instead of letting Claude try again.
type StopError struct{ Err error }

func (e *StopError) Error() string { return e.Err.Error() }
func (e *StopError) Unwrap() error { return e.Err }

// Session is one phase's conversation.
type Session struct {
	Model    Model
	System   string
	Prompt   string
	Tools    []Tool
	MaxTurns int
	// Log receives a readable transcript.
	Log io.Writer
	// Progress is called with one short line per step.
	Progress func(string)
	Usage    Usage
}

const maxNudges = 3

// Run talks to Claude until a final tool succeeds.
func (s *Session) Run(ctx context.Context) error {
	tools := make([]anthropic.ToolUnionParam, len(s.Tools))
	byName := map[string]Tool{}
	for i, tool := range s.Tools {
		byName[tool.Name] = tool
		tools[i] = anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
			Name:        tool.Name,
			Description: anthropic.String(tool.Description),
			InputSchema: anthropic.ToolInputSchemaParam{Properties: tool.Properties, Required: tool.Required},
		}}
	}
	fmt.Fprintf(s.Log, "# Prompt\n\n%s\n", s.Prompt)
	messages := []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(s.Prompt))}
	nudges := 0

	for range s.MaxTurns {
		response, err := s.Model.Send(ctx, Request{System: s.System, Tools: tools, Messages: messages})
		if err != nil {
			return fmt.Errorf("Claude API: %w", err)
		}
		s.Usage.add(response.Usage)
		messages = append(messages, response.ToParam())
		for _, block := range response.Content {
			if text, ok := block.AsAny().(anthropic.TextBlock); ok && strings.TrimSpace(text.Text) != "" {
				fmt.Fprintf(s.Log, "\n## Claude\n\n%s\n", text.Text)
			}
		}

		switch response.StopReason {
		case anthropic.StopReasonToolUse:
			results, done, err := s.runTools(ctx, response, byName)
			if err != nil || done {
				return err
			}
			messages = append(messages, anthropic.NewUserMessage(results...))
		case anthropic.StopReasonEndTurn:
			if nudges++; nudges > maxNudges {
				return errors.New("Claude stopped without finishing the phase")
			}
			messages = append(messages, anthropic.NewUserMessage(anthropic.NewTextBlock(
				"The phase is still open. Continue, or finish it by calling the tool for that. If you cannot continue, call report_blocked.")))
		case anthropic.StopReasonMaxTokens:
			// The cut-off response may hold half a tool call, so nothing in it can be used.
			return errors.New("Claude's answer was cut off at the output limit. Split the spec into smaller ones, or run again")
		case anthropic.StopReasonRefusal:
			return fmt.Errorf("Claude declined this request (category %q)", response.StopDetails.Category)
		default:
			return fmt.Errorf("Claude stopped unexpectedly: %s", response.StopReason)
		}
	}
	return fmt.Errorf("phase not finished after %d turns (max_turns)", s.MaxTurns)
}

func (s *Session) runTools(ctx context.Context, response *anthropic.Message, tools map[string]Tool) ([]anthropic.ContentBlockParamUnion, bool, error) {
	var results []anthropic.ContentBlockParamUnion
	for _, block := range response.Content {
		call, ok := block.AsAny().(anthropic.ToolUseBlock)
		if !ok {
			continue
		}
		input := json.RawMessage(call.JSON.Input.Raw())
		fmt.Fprintf(s.Log, "\n## Tool: %s\n\n```json\n%s\n```\n", call.Name, input)
		s.Progress(describe(call.Name, input))

		tool, known := tools[call.Name]
		output, err := "", fmt.Errorf("unknown tool %q", call.Name)
		if known {
			output, err = tool.Run(ctx, input)
		}
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		var stop *StopError
		if errors.As(err, &stop) {
			fmt.Fprintf(s.Log, "\nStopped: %s\n", err)
			return nil, false, stop.Err
		}
		if err != nil {
			output = "Error: " + err.Error()
		}
		fmt.Fprintf(s.Log, "\n```\n%s\n```\n", output)
		if err == nil && tool.Final {
			return nil, true, nil
		}
		if output == "" {
			output = "(empty)"
		}
		results = append(results, anthropic.NewToolResultBlock(call.ID, output, err != nil))
	}
	if len(results) == 0 {
		return nil, false, errors.New("Claude asked for a tool without naming one")
	}
	return results, false, nil
}

func describe(name string, input json.RawMessage) string {
	var fields struct{ Path, Pattern, Query string }
	_ = json.Unmarshal(input, &fields) // only used for display
	for _, detail := range []string{fields.Path, fields.Pattern, fields.Query} {
		if detail != "" {
			return name + " " + strings.Join(strings.Fields(detail), " ")
		}
	}
	return name
}

// Decode parses a tool's input and rejects fields the tool doesn't have.
func Decode(input json.RawMessage, target any) error {
	decoder := json.NewDecoder(strings.NewReader(string(input)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid input: %w", err)
	}
	return nil
}

func Text(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}
