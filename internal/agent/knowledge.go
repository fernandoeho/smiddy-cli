package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// KnowledgeBase is a connection to a BrainHub server.
type KnowledgeBase struct {
	session *mcp.ClientSession
	tools   map[string]*mcp.Tool
}

const captureTool = "capture_note"

var readTools = []string{"get_brain", "search_brain", "read_note"}

type headers struct {
	token  string
	brains []string
}

func (h headers) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+h.token)
	if len(h.brains) > 0 {
		request.Header.Set("X-Brains", strings.Join(h.brains, ","))
	}
	return http.DefaultTransport.RoundTrip(request)
}

func ConnectKnowledgeBase(ctx context.Context, endpoint, token string, brains []string) (*KnowledgeBase, error) {
	target, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(target.Hostname())
	local := target.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if target.Scheme != "https" && !(target.Scheme == "http" && local) {
		return nil, errors.New("the knowledge base URL must use https, so the token is not sent in the clear")
	}
	client := &http.Client{
		Transport: headers{token, brains},
		Timeout:   time.Minute,
		// The transport adds the token to every request, so never follow a redirect with it.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "smiddy-cli", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, MaxRetries: -1, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return nil, err
	}
	kb := &KnowledgeBase{session: session, tools: map[string]*mcp.Tool{}}
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			session.Close()
			return nil, err
		}
		kb.tools[tool.Name] = tool
	}
	return kb, nil
}

func (k *KnowledgeBase) Close() error { return k.session.Close() }

// Tools exposes a fixed set of the server's tools: reading, plus drafting notes
// if propose is set. Tools that edit or publish are never passed on.
func (k *KnowledgeBase) Tools(propose bool) []Tool {
	names := readTools
	if propose {
		names = append(names[:len(names):len(names)], captureTool)
	}
	var tools []Tool
	for _, name := range names {
		remote, ok := k.tools[name]
		if !ok {
			continue
		}
		var schema struct {
			Properties map[string]any `json:"properties"`
			Required   []string       `json:"required"`
		}
		raw, err := json.Marshal(remote.InputSchema)
		if err != nil || json.Unmarshal(raw, &schema) != nil {
			continue
		}
		description := remote.Description
		if name == captureTool {
			schema.Properties = maps.Clone(schema.Properties)
			delete(schema.Properties, "live")
			description = "Propose a note for the knowledge base. It is saved as a draft for a person to review. " +
				"One idea per note. Never include secrets, personal data or source code."
		}
		tools = append(tools, Tool{Name: name, Description: description, Properties: schema.Properties, Required: schema.Required,
			Run: func(ctx context.Context, input json.RawMessage) (string, error) { return k.call(ctx, name, input) }})
	}
	return tools
}

func (k *KnowledgeBase) call(ctx context.Context, name string, input json.RawMessage) (string, error) {
	var arguments map[string]any
	if err := json.Unmarshal(input, &arguments); err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}
	if name == captureTool {
		delete(arguments, "live") // drafts only, whatever Claude asked for
	}
	result, err := k.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		return "", fmt.Errorf("knowledge base unavailable: %w", err)
	}
	var texts []string
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts = append(texts, text.Text)
		}
	}
	output := strings.Join(texts, "\n")
	if result.IsError {
		return "", errors.New(output)
	}
	return output, nil
}
