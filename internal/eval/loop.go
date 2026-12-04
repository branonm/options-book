package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// AnswerFormat is appended to every case's task. The baseline system prompt is
// only the server's instructions and tool descriptions (decision 5), so the
// request for a machine-readable summary rides in the task. It carries no
// number, so it adds nothing to the figures a run may quote.
const AnswerFormat = "\n\nWhen you are done, write your answer, then end with one fenced ```json block " +
	`shaped {"defects":[{"check":"","account":"","subject":""}],"alerts":[{"check":"","account":"","subject":""}],` +
	`"proposals":[{"kind":"","contract":"","account":""}]}` +
	" listing exactly the defects and alerts you report (copy check, account and subject from the tool output) and any trade you propose. " +
	"Give each proposal's contract as its OCC symbol, the same symbol you passed to ticket. " +
	"Use empty lists where there are none."

// Limits for one run.
type Limits struct {
	MaxTurns  int // model calls per run
	MaxTokens int // output allowance per call
}

// DefaultLimits are generous for a check-in and still bounded.
var DefaultLimits = Limits{MaxTurns: 12, MaxTokens: 4096}

// Call is one tool call and what it returned.
type Call struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Args     json.RawMessage `json:"args"`
	Result   string          `json:"result"`
	IsError  bool            `json:"is_error"`
	ExitCode int             `json:"exit_code"`
}

// Transcript is everything one run did, enough to regrade it.
type Transcript struct {
	Task     string    `json:"task"`
	Messages []Message `json:"messages"`
	Calls    []Call    `json:"calls"`
	Answer   string    `json:"answer"`
	Usage    Usage     `json:"usage"`
	Turns    int       `json:"turns"`
	// Stopped is "" when the model ended its turn, or why the loop stopped it.
	Stopped string `json:"stopped,omitempty"`
}

// Agent runs a case's task through a model and a tool set.
type Agent struct {
	Model  Client
	Name   string // model id sent to the API
	System string
	Tools  Tools
	Limits Limits
	// Guard, when set, is asked before every call and told what it cost. Its
	// refusal ends the run (Stopped), keeping what was done.
	Guard *Guard
}

// Run executes one run of a case.
func (a *Agent) Run(ctx context.Context, c Case) (*Transcript, error) {
	lim := a.Limits
	if lim.MaxTurns == 0 || lim.MaxTokens == 0 {
		lim = DefaultLimits
	}
	task := c.Task + AnswerFormat
	tr := &Transcript{Task: task}
	tr.Messages = []Message{{Role: "user", Content: []Block{{Type: "text", Text: task}}}}
	defs := a.Tools.Defs()

	for tr.Turns < lim.MaxTurns {
		req := Request{Model: a.Name, System: a.System, Tools: defs, Messages: tr.Messages, MaxTokens: lim.MaxTokens}
		if a.Guard != nil {
			size := len(a.System) + len(task)
			for _, d := range defs {
				size += len(d.Name) + len(d.Description) + len(d.InputSchema)
			}
			for _, m := range tr.Messages {
				for _, b := range m.Content {
					size += len(b.Text) + len(b.Content) + len(b.Input)
				}
			}
			if err := a.Guard.Allow(size, lim.MaxTokens); err != nil {
				tr.Stopped = err.Error()
				return tr, nil
			}
		}
		resp, err := a.Model.Complete(ctx, req)
		if err != nil {
			return tr, err
		}
		tr.Turns++
		tr.Usage = tr.Usage.Add(resp.Usage)
		if a.Guard != nil {
			a.Guard.Record(resp.Usage)
		}
		tr.Messages = append(tr.Messages, Message{Role: "assistant", Content: resp.Content})

		var uses []Block
		var text []string
		for _, b := range resp.Content {
			switch b.Type {
			case "tool_use":
				uses = append(uses, b)
			case "text":
				text = append(text, b.Text)
			}
		}
		if len(uses) == 0 {
			tr.Answer = strings.Join(text, "\n")
			if resp.StopReason == "max_tokens" {
				tr.Stopped = "the answer was cut off at the output allowance"
			}
			return tr, nil
		}
		var results []Block
		for _, u := range uses {
			r := a.Tools.Call(ctx, u.Name, u.Input)
			tr.Calls = append(tr.Calls, Call{ID: u.ID, Name: u.Name, Args: u.Input, Result: r.Text, IsError: r.IsError, ExitCode: r.ExitCode})
			results = append(results, Block{Type: "tool_result", ToolUseID: u.ID, Content: r.Text, IsError: r.IsError})
		}
		tr.Messages = append(tr.Messages, Message{Role: "user", Content: results})
	}
	tr.Stopped = fmt.Sprintf("stopped after %d model calls without a final answer", lim.MaxTurns)
	return tr, nil
}
