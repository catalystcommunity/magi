// Package model calls an OpenAI-compatible Chat Completions endpoint.
// It works with llama.cpp llama-server and hosted providers.
package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	// ReasoningContent is the thinking of a reasoning model (llama-server
	// gives it apart from the content). A client with KeepReasoning sends
	// it back in the assistant messages of the turn; others drop it.
	ReasoningContent string `json:"reasoning_content,omitempty"`
	// Served and Skipped are not sent. Served is the model that wrote the
	// reply. Skipped has one "model: error" entry for each endpoint of a
	// Chain that failed before it.
	Served  string   `json:"-"`
	Skipped []string `json:"-"`
	// Extra holds the fields of an assistant message that Magi does not
	// know, as the provider sent them. Magi sends them back unchanged in
	// the next request: a provider can need them to continue the turn.
	Extra map[string]json.RawMessage `json:"-"`
}

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	// Extra holds the fields of a tool call that Magi does not know, as
	// the provider sent them. Gemini puts the thought signature in
	// "extra_content", and it refuses the next request (400 "Function call
	// is missing a thought_signature") when the tool call comes back
	// without it.
	Extra map[string]json.RawMessage `json:"-"`
}

// messageFields and toolCallFields have the fields of Message and ToolCall
// with no JSON methods, so that the methods below can use the struct tags.
type messageFields Message
type toolCallFields ToolCall

// The fields of a message that Magi reads. "reasoning" is the reasoning
// text of some providers: Magi drops it, as it drops reasoning_content
// without KeepReasoning.
var messageKnown = []string{"role", "content", "tool_calls", "tool_call_id", "name", "reasoning_content", "reasoning"}

func (m Message) MarshalJSON() ([]byte, error) {
	return withExtra(messageFields(m), m.Extra)
}

func (m *Message) UnmarshalJSON(b []byte) error {
	var f messageFields
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	extra, err := unknownFields(b, messageKnown)
	if err != nil {
		return err
	}
	*m = Message(f)
	m.Extra = extra
	return nil
}

func (t ToolCall) MarshalJSON() ([]byte, error) {
	return withExtra(toolCallFields(t), t.Extra)
}

func (t *ToolCall) UnmarshalJSON(b []byte) error {
	var f toolCallFields
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	extra, err := unknownFields(b, []string{"id", "type", "function"})
	if err != nil {
		return err
	}
	*t = ToolCall(f)
	t.Extra = extra
	return nil
}

// unknownFields gives the fields of the JSON object b that are not in
// known. A null field is left out: it holds nothing to send back, and
// OpenAI-style answers have many ("refusal": null).
func unknownFields(b []byte, known []string) (map[string]json.RawMessage, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	for _, k := range known {
		delete(all, k)
	}
	for k, v := range all {
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			delete(all, k)
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	return all, nil
}

// withExtra encodes v (a struct) and adds the fields of extra that v does
// not have, in the order of their names.
func withExtra(v any, extra map[string]json.RawMessage) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil || len(extra) == 0 {
		return b, err
	}
	var have map[string]json.RawMessage
	if err := json.Unmarshal(b, &have); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		if _, ok := have[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := bytes.TrimSuffix(bytes.TrimSpace(b), []byte("}"))
	for _, k := range keys {
		if len(out) > 1 {
			out = append(out, ',')
		}
		kb, _ := json.Marshal(k)
		out = append(append(append(out, kb...), ':'), extra[k]...)
	}
	return append(out, '}'), nil
}

// Tool describes a function the model can call. Parameters is a JSON Schema.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
}

type Client struct {
	BaseURL string
	Model   string
	APIKey  string
	// Token gives the bearer token of each attempt in place of APIKey: a
	// token that renews, such as the own linkchain token of Magi for the
	// inference hosts. An error of Token ends the call with no retry.
	Token func(ctx context.Context) (string, error)
	HTTP  *http.Client
	// Attempts is the number of tries. 0 means 4.
	Attempts int
	// Sampling is the sampling of the model (from its model card). A field
	// that is nil is not sent, except the temperature: its default is 0.3.
	Sampling Sampling
	// KeepReasoning sends the reasoning of earlier assistant messages back
	// to the model (Qwen4 "preserve_thinking"). Without it, Magi drops it.
	KeepReasoning bool
	// ReasoningEffort is sent as "reasoning_effort" ("low", "medium",
	// "high"): the thinking level of a provider such as Gemini, or the one
	// that a person chose for the turns of a persona (docs/models.md,
	// "Model choice for a persona"). Empty sends nothing.
	ReasoningEffort string
	// Place gives the base URL of each attempt of a model with no fixed
	// host (decision record 0016), in place of BaseURL. done tells the end
	// of the attempt with its HTTP status (0 when no answer came), so that
	// the placement counts the requests in flight and reads the host again
	// after a refusal. An error of Place ends the call with no retry: the
	// chain goes on to its next model.
	Place func(ctx context.Context) (baseURL string, done func(status int), err error)
}

// Sampling is the sampling of one model.
type Sampling struct {
	Temperature     *float64
	TopP            *float64
	TopK            *int
	MinP            *float64
	PresencePenalty *float64
}

// defaultTemperature is the temperature of a model with no sampling in
// the catalog.
const defaultTemperature = 0.3

// FromAttributes reads the sampling and the reasoning rule of a model from
// its catalog attributes: "sampling.temperature", "sampling.top_p",
// "sampling.top_k", "sampling.min_p", "sampling.presence_penalty", and
// "reasoning.keep" ("true"). A value that is not a number is an error.
func FromAttributes(attrs map[string]string) (Sampling, bool, error) {
	var s Sampling
	num := func(k string) (*float64, error) {
		v, ok := attrs[k]
		if !ok || strings.TrimSpace(v) == "" {
			return nil, nil
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return nil, fmt.Errorf("attribute %s: %q is not a number", k, v)
		}
		return &f, nil
	}
	var err error
	for _, f := range []struct {
		key string
		to  **float64
	}{{"sampling.temperature", &s.Temperature}, {"sampling.top_p", &s.TopP}, {"sampling.min_p", &s.MinP}, {"sampling.presence_penalty", &s.PresencePenalty}} {
		if *f.to, err = num(f.key); err != nil {
			return Sampling{}, false, err
		}
	}
	if k, err := num("sampling.top_k"); err != nil {
		return Sampling{}, false, err
	} else if k != nil {
		n := int(*k)
		s.TopK = &n
	}
	return s, strings.TrimSpace(attrs["reasoning.keep"]) == "true", nil
}

// Chatter is one model endpoint or a chain of endpoints.
type Chatter interface {
	Chat(ctx context.Context, msgs []Message, tools []Tool, maxTokens int) (Message, error)
}

// SchemaChatter is a Chatter that can limit the answer to a JSON Schema
// (a grammar in llama.cpp; "response_format" in the OpenAI API).
type SchemaChatter interface {
	ChatSchema(ctx context.Context, msgs []Message, schema map[string]any, maxTokens int) (Message, error)
}

// SetTransport makes each client of the chain use t.
func (c Chain) SetTransport(t http.RoundTripper) {
	for _, m := range c {
		m.HTTP.Transport = t
	}
}

// Chain tries each endpoint in order. It moves to the next endpoint when one
// fails, for example when an inference host is busy, starting, or down.
type Chain []*Client

func (c Chain) Chat(ctx context.Context, msgs []Message, tools []Tool, maxTokens int) (Message, error) {
	return c.each(ctx, func(m *Client) (Message, error) { return m.Chat(ctx, msgs, tools, maxTokens) })
}

func (c Chain) ChatSchema(ctx context.Context, msgs []Message, schema map[string]any, maxTokens int) (Message, error) {
	return c.each(ctx, func(m *Client) (Message, error) { return m.ChatSchema(ctx, msgs, schema, maxTokens) })
}

func (c Chain) each(ctx context.Context, chat func(*Client) (Message, error)) (Message, error) {
	var errs []string
	for _, m := range c {
		out, err := chat(m)
		if err == nil || ctx.Err() != nil {
			out.Skipped = errs
			return out, err
		}
		errs = append(errs, m.Model+": "+err.Error())
	}
	return Message{}, fmt.Errorf("no model answered: %s", strings.Join(errs, "; "))
}

// Endpoint is one entry of MAGI_PERSONA_MODELS.
type Endpoint struct {
	BaseURL string `json:"base_url"`
	Model   string `json:"model"`
	KeyFile string `json:"key_file"`
	// Key is a key placeholder for the egress proxy (magi-secret-<name>),
	// never a real key: the proxy puts the secret in its place.
	Key string `json:"key"`
	// MagiToken: the endpoint is an inference host, and each request has
	// the own linkchain token of Magi (inference:use). The host refuses
	// each other token.
	MagiToken bool `json:"magi_token"`
	Attempts  int  `json:"attempts"`
	// TimeoutS limits one request. 0 means 10 minutes.
	TimeoutS int `json:"timeout_s"`
}

// ChainFromEnv reads the JSON list in the variable name. When it is empty,
// the chain is only primary. own gives the own token of Magi for the
// endpoints with magi_token.
func ChainFromEnv(name string, primary *Client, own func(context.Context) (string, error)) (Chain, error) {
	v := os.Getenv(name)
	if v == "" {
		return Chain{primary}, nil
	}
	var eps []Endpoint
	if err := json.Unmarshal([]byte(v), &eps); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var out Chain
	for _, e := range eps {
		if e.BaseURL == "" || e.Model == "" {
			return nil, fmt.Errorf("%s: base_url and model are required", name)
		}
		t := 10 * time.Minute
		if e.TimeoutS > 0 {
			t = time.Duration(e.TimeoutS) * time.Second
		}
		c := &Client{BaseURL: strings.TrimRight(e.BaseURL, "/"), Model: e.Model, Attempts: e.Attempts, HTTP: &http.Client{Timeout: t}}
		c.APIKey = e.Key
		if e.MagiToken {
			if e.Key != "" || e.KeyFile != "" || own == nil {
				return nil, fmt.Errorf("%s: %s: magi_token needs the own token of Magi and no key or key_file", name, e.BaseURL)
			}
			c.Token = own
		}
		if e.KeyFile != "" {
			b, err := os.ReadFile(e.KeyFile)
			if err != nil {
				return nil, err
			}
			c.APIKey = strings.TrimSpace(string(b))
		}
		out = append(out, c)
	}
	return out, nil
}

// FromEnv reads MAGI_MODEL_BASE_URL, MAGI_MODEL_NAME, and
// MAGI_MODEL_API_KEY_FILE, or MAGI_MODEL_API_KEY for a key placeholder of
// the egress proxy (see Endpoint.Key).
func FromEnv() (*Client, error) {
	c := &Client{
		BaseURL: strings.TrimRight(os.Getenv("MAGI_MODEL_BASE_URL"), "/"),
		Model:   os.Getenv("MAGI_MODEL_NAME"),
		HTTP:    &http.Client{Timeout: 10 * time.Minute},
		APIKey:  os.Getenv("MAGI_MODEL_API_KEY"),
	}
	if c.BaseURL == "" || c.Model == "" {
		return nil, fmt.Errorf("MAGI_MODEL_BASE_URL and MAGI_MODEL_NAME are required")
	}
	if f := os.Getenv("MAGI_MODEL_API_KEY_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		c.APIKey = strings.TrimSpace(string(b))
	}
	return c, nil
}

type request struct {
	Model       string           `json:"model"`
	Messages    []Message        `json:"messages"`
	Tools       []map[string]any `json:"tools,omitempty"`
	MaxTokens   int              `json:"max_tokens,omitempty"`
	Temperature float64          `json:"temperature"`
	TopP        *float64         `json:"top_p,omitempty"`
	TopK        *int             `json:"top_k,omitempty"`
	MinP        *float64         `json:"min_p,omitempty"`
	Presence    *float64         `json:"presence_penalty,omitempty"`
	Effort      string           `json:"reasoning_effort,omitempty"`
	// ResponseFormat limits the answer (see ChatSchema).
	ResponseFormat map[string]any `json:"response_format,omitempty"`
}

type response struct {
	Model   string `json:"model"`
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Chat sends one request and returns the assistant message.
// It retries on connection errors, 429, and 5xx responses.
func (c *Client) Chat(ctx context.Context, msgs []Message, tools []Tool, maxTokens int) (Message, error) {
	req := c.request(msgs, maxTokens)
	for _, t := range tools {
		params, err := noNullLists(t.Parameters)
		if err != nil {
			return Message{}, fmt.Errorf("model: parameters of tool %s: %w", t.Name, err)
		}
		req.Tools = append(req.Tools, map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": t.Description, "parameters": params,
		}})
	}
	return c.send(ctx, req)
}

// schemaLists are the JSON Schema keywords whose value is a list. A Go nil
// slice marshals to null, and Gemini refuses a null list with 400 "value at
// top-level must be a list" (seen on 2026-12-13 with "required": null).
var schemaLists = []string{"required", "enum", "anyOf", "oneOf", "allOf"}

// noNullLists gives the schema s as JSON in which each null value of
// schemaLists is an empty list, at each depth: a property or an item is a
// schema too. It works on a copy, because tool definitions are shared.
func noNullLists(s map[string]any) (json.RawMessage, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	// Numbers stay as they are written (maxItems, minimum).
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	fillNullLists(v)
	return json.Marshal(v)
}

func fillNullLists(v any) {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if x == nil && slices.Contains(schemaLists, k) {
				v[k] = []any{}
				continue
			}
			fillNullLists(x)
		}
	case []any:
		for _, x := range v {
			fillNullLists(x)
		}
	}
}

// ChatSchema is Chat with no tools, where the answer is JSON that agrees
// with schema.
func (c *Client) ChatSchema(ctx context.Context, msgs []Message, schema map[string]any, maxTokens int) (Message, error) {
	req := c.request(msgs, maxTokens)
	req.ResponseFormat = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "answer", "strict": true, "schema": schema}}
	return c.send(ctx, req)
}

// request is a request with the sampling of the client. The reasoning of
// earlier assistant messages goes only to a client with KeepReasoning.
func (c *Client) request(msgs []Message, maxTokens int) request {
	if !c.KeepReasoning {
		// A copy: the caller keeps its messages as they are.
		var kept []Message
		for i, m := range msgs {
			if m.ReasoningContent != "" {
				if kept == nil {
					kept = append([]Message(nil), msgs...)
				}
				kept[i].ReasoningContent = ""
			}
		}
		if kept != nil {
			msgs = kept
		}
	}
	s := c.Sampling
	temp := defaultTemperature
	if s.Temperature != nil {
		temp = *s.Temperature
	}
	return request{Model: c.Model, Messages: msgs, MaxTokens: maxTokens, Temperature: temp,
		TopP: s.TopP, TopK: s.TopK, MinP: s.MinP, Presence: s.PresencePenalty, Effort: c.ReasoningEffort}
}

func (c *Client) send(ctx context.Context, req request) (Message, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return Message{}, err
	}
	attempts := c.Attempts
	if attempts <= 0 {
		attempts = 4
	}
	var last error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return Message{}, ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 2 * time.Second):
			}
		}
		base, done := c.BaseURL, func(int) {}
		if c.Place != nil {
			var err error
			if base, done, err = c.Place(ctx); err != nil {
				return Message{}, err
			}
		}
		m, status, retry, err := c.once(ctx, base, body)
		done(status)
		if err == nil {
			if m.Served == "" {
				m.Served = c.Model
			}
			return m, nil
		}
		last = err
		if !retry {
			break
		}
	}
	return Message{}, last
}

// once sends one attempt to base. It gives the HTTP status of the answer
// (0 with no answer), and if a retry can help.
func (c *Client) once(ctx context.Context, base string, body []byte) (Message, int, bool, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Message{}, 0, false, err
	}
	r.Header.Set("Content-Type", "application/json")
	key := c.APIKey
	if c.Token != nil {
		if key, err = c.Token(ctx); err != nil {
			return Message{}, 0, false, fmt.Errorf("model token: %w", err)
		}
	}
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return Message{}, 0, ctx.Err() == nil, err
	}
	defer resp.Body.Close()
	code := resp.StatusCode
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return Message{}, code, true, err
	}
	if code == 429 || code >= 500 {
		return Message{}, code, true, fmt.Errorf("model: status %d: %.200s", code, b)
	}
	var out response
	if err := json.Unmarshal(b, &out); err != nil {
		if code != 200 {
			// Gemini can give an error as a JSON list: the body tells why.
			return Message{}, code, false, fmt.Errorf("model: status %d: %.200s", code, b)
		}
		return Message{}, code, false, fmt.Errorf("model: bad response: %w", err)
	}
	if out.Error != nil {
		return Message{}, code, false, fmt.Errorf("model: %s", out.Error.Message)
	}
	if code != 200 || len(out.Choices) == 0 {
		return Message{}, code, false, fmt.Errorf("model: status %d: %.200s", code, b)
	}
	m := out.Choices[0].Message
	m.Role = "assistant"
	m.Content = stripTemplate(m.Content)
	// The model that answered, as the server names it: an inference host
	// can serve another model than the name in the request.
	m.Served = out.Model
	return m, code, false, nil
}

// templateText is chat template text that some engines leave in the
// content, such as the empty thought channel of Gemma 4.
var templateText = regexp.MustCompile(`<\|channel>thought<channel\|>|<channel\|>`)

func stripTemplate(s string) string {
	if !strings.Contains(s, "channel") {
		return s
	}
	return strings.TrimSpace(templateText.ReplaceAllString(s, ""))
}
