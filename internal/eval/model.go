package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// The model side of the harness. The loop speaks a small, provider-shaped
// message type and a Client turns it into an API call. The real client
// (Anthropic) is a plain HTTPS call to the Messages API; CI uses Scripted, so a
// test never calls the API and never spends money.

// Block is one content block of a message.
type Block struct {
	Type      string          `json:"type"` // text, tool_use, tool_result
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`          // tool_use
	Name      string          `json:"name,omitempty"`        // tool_use
	Input     json.RawMessage `json:"input,omitempty"`       // tool_use
	ToolUseID string          `json:"tool_use_id,omitempty"` // tool_result
	Content   string          `json:"content,omitempty"`     // tool_result
	IsError   bool            `json:"is_error,omitempty"`    // tool_result

	// A thinking block must be sent back exactly as it came, or the next call is
	// refused (a 400, "thinking: Field required"). Thinking is a pointer so a block
	// whose text is empty (the display is omitted by default) still carries the
	// field; Signature is what the API checks; Data is a redacted_thinking block's
	// payload.
	Thinking  *string `json:"thinking,omitempty"`  // thinking
	Signature string  `json:"signature,omitempty"` // thinking
	Data      string  `json:"data,omitempty"`      // redacted_thinking
}

// Message is one turn.
type Message struct {
	Role    string  `json:"role"` // user, assistant
	Content []Block `json:"content"`
}

// Request is one model call. System and Tools are the fixed prefix: the client
// marks them for prompt caching.
type Request struct {
	Model     string
	System    string
	Tools     []Tool
	Messages  []Message
	MaxTokens int
}

// Usage is the token accounting the API returns for one call.
type Usage struct {
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadTokens     int64 `json:"cache_read_input_tokens"`
	// InferenceGeo is where the API says the call ran, as it returned it (usage.inference_geo),
	// so a cost priced for the default geography can be checked against it. Empty when the API
	// returned none; MixedGeo when one run's calls report different values.
	InferenceGeo string `json:"inference_geo,omitempty"`
}

// MixedGeo is the InferenceGeo of a Usage summed over calls that reported different values.
const MixedGeo = "mixed"

// Add returns the sum of two usages. A call that reported no geography does not change the
// sum's; two different reported values make it MixedGeo.
func (u Usage) Add(o Usage) Usage {
	geo := u.InferenceGeo
	switch {
	case geo == "":
		geo = o.InferenceGeo
	case o.InferenceGeo != "" && o.InferenceGeo != geo:
		geo = MixedGeo
	}
	return Usage{u.InputTokens + o.InputTokens, u.OutputTokens + o.OutputTokens,
		u.CacheCreationTokens + o.CacheCreationTokens, u.CacheReadTokens + o.CacheReadTokens, geo}
}

// Response is the model's reply.
type Response struct {
	Content    []Block
	StopReason string
	Usage      Usage
}

// Client is a model.
type Client interface {
	Complete(ctx context.Context, r Request) (*Response, error)
}

// ---- the Anthropic Messages API ----

// APIVersion is sent in the anthropic-version header.
const APIVersion = "2023-06-01"

// Anthropic calls the Messages API directly.
type Anthropic struct {
	// Key is the API key. It comes from Secret Manager at run time (decision 7)
	// and is never printed or stored.
	Key     string
	BaseURL string // default https://api.anthropic.com
	HTTP    *http.Client
}

type apiCache struct {
	Type string `json:"type"`
}

type apiSystem struct {
	Type         string    `json:"type"`
	Text         string    `json:"text"`
	CacheControl *apiCache `json:"cache_control,omitempty"`
}

type apiTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	CacheControl *apiCache       `json:"cache_control,omitempty"`
}

type apiRequest struct {
	Model     string      `json:"model"`
	MaxTokens int         `json:"max_tokens"`
	System    []apiSystem `json:"system,omitempty"`
	Tools     []apiTool   `json:"tools,omitempty"`
	Messages  []Message   `json:"messages"`
}

type apiResponse struct {
	Content    []Block `json:"content"`
	StopReason string  `json:"stop_reason"`
	Usage      Usage   `json:"usage"`
	Error      *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// buildBody is the request as sent. The system prompt and the last tool carry
// cache_control, so the fixed prefix (every tool definition, then the system
// prompt) is cached and a later turn or run reads it back at the cache rate.
func buildBody(r Request) ([]byte, error) {
	body := apiRequest{Model: r.Model, MaxTokens: r.MaxTokens, Messages: r.Messages}
	if r.System != "" {
		body.System = []apiSystem{{Type: "text", Text: r.System, CacheControl: &apiCache{Type: "ephemeral"}}}
	}
	for i, t := range r.Tools {
		at := apiTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema}
		if i == len(r.Tools)-1 {
			at.CacheControl = &apiCache{Type: "ephemeral"}
		}
		body.Tools = append(body.Tools, at)
	}
	return json.Marshal(body)
}

// Complete makes one Messages API call.
func (a *Anthropic) Complete(ctx context.Context, r Request) (*Response, error) {
	if a.Key == "" {
		return nil, errors.New("no Anthropic API key (decision 7: Secret Manager anthropic-api)")
	}
	body, err := buildBody(r)
	if err != nil {
		return nil, err
	}
	base := a.BaseURL
	if base == "" {
		base = "https://api.anthropic.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-api-key", a.Key)
	req.Header.Set("anthropic-version", APIVersion)
	hc := a.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var out apiResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("anthropic: status %d: unreadable response", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || out.Error != nil {
		msg := ""
		if out.Error != nil {
			msg = out.Error.Type + ": " + out.Error.Message
		}
		return nil, fmt.Errorf("anthropic: status %d: %s", resp.StatusCode, msg)
	}
	return &Response{Content: out.Content, StopReason: out.StopReason, Usage: out.Usage}, nil
}

// ---- a scripted model, for tests and CI ----

// Scripted replies from a fixed list, one per call, and records every request.
// A test builds the replies it wants, so the loop and the graders are exercised
// with no network and no cost.
type Scripted struct {
	Replies  []*Response
	Requests []Request
}

// Complete returns the next scripted reply, or an error when the script runs out.
func (s *Scripted) Complete(_ context.Context, r Request) (*Response, error) {
	s.Requests = append(s.Requests, r)
	if len(s.Requests) > len(s.Replies) {
		return nil, errors.New("scripted model: no reply left")
	}
	return s.Replies[len(s.Requests)-1], nil
}

// ToolUse is a scripted assistant turn that calls one tool.
func ToolUse(id, name, args string, u Usage) *Response {
	return &Response{StopReason: "tool_use", Usage: u,
		Content: []Block{{Type: "tool_use", ID: id, Name: name, Input: json.RawMessage(args)}}}
}

// Say is a scripted final answer.
func Say(text string, u Usage) *Response {
	return &Response{StopReason: "end_turn", Usage: u, Content: []Block{{Type: "text", Text: text}}}
}
