package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestChainFallsBack(t *testing.T) {
	var localCalls atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localCalls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(503)
		w.Write([]byte(`{"error":{"type":"host_busy","message":"the host is busy: process rustc is running"}}`))
	}))
	defer local.Close()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer remote-key" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer remote.Close()
	c := Chain{
		{BaseURL: local.URL, Model: "local", Attempts: 1, HTTP: local.Client()},
		{BaseURL: remote.URL, Model: "remote", APIKey: "remote-key", HTTP: remote.Client()},
	}
	m, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hello"}}, nil, 10)
	if err != nil || m.Content != "hi" {
		t.Fatalf("chat = %+v, %v", m, err)
	}
	if m.Served != "remote" || len(m.Skipped) != 1 || !strings.HasPrefix(m.Skipped[0], "local: ") {
		t.Fatalf("served %q, skipped %q", m.Served, m.Skipped)
	}
	if n := localCalls.Load(); n != 1 {
		t.Fatalf("local tried %d times; one try is enough to fall back", n)
	}
}

func TestStripTemplate(t *testing.T) {
	in := "<|channel>thought<channel|><|channel>thought<channel|><channel|>I've removed the record."
	if got := stripTemplate(in); got != "I've removed the record." {
		t.Fatalf("got %q", got)
	}
	if got := stripTemplate("The channel is 5."); got != "The channel is 5." {
		t.Fatalf("got %q", got)
	}
}

// The request has the sampling of the model card, and the temperature 0.3
// when the catalog has none. The reasoning of earlier assistant messages
// goes back only with KeepReasoning, and the caller keeps its messages.
func TestSamplingAndReasoning(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body)
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok","reasoning_content":"I think."}}]}`))
	}))
	defer srv.Close()
	msgs := []Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "a", ReasoningContent: "earlier thought"}, {Role: "user", Content: "and?"}}

	plain := &Client{BaseURL: srv.URL, Model: "m", HTTP: srv.Client()}
	m, err := plain.Chat(context.Background(), msgs, nil, 100)
	if err != nil || m.ReasoningContent != "I think." {
		t.Fatalf("reply %+v %v", m, err)
	}
	s, keep, err := FromAttributes(map[string]string{"sampling.temperature": "1.0", "sampling.top_p": "0.95", "sampling.top_k": "20",
		"sampling.min_p": "0", "sampling.presence_penalty": "1.5", "reasoning.keep": "true", "host": "gpu-1"})
	if err != nil || !keep {
		t.Fatalf("attributes: %v %v", keep, err)
	}
	tuned := &Client{BaseURL: srv.URL, Model: "m", HTTP: srv.Client(), Sampling: s, KeepReasoning: keep}
	if _, err := tuned.Chat(context.Background(), msgs, nil, 100); err != nil {
		t.Fatal(err)
	}
	if got[0]["temperature"] != 0.3 || got[0]["top_p"] != nil || got[0]["presence_penalty"] != nil {
		t.Fatalf("default request %v", got[0])
	}
	if r := got[0]["messages"].([]any)[1].(map[string]any); r["reasoning_content"] != nil {
		t.Fatalf("reasoning sent without KeepReasoning: %v", r)
	}
	if msgs[1].ReasoningContent != "earlier thought" {
		t.Fatal("the caller's message changed")
	}
	if g := got[1]; g["temperature"] != 1.0 || g["top_p"] != 0.95 || g["top_k"] != 20.0 || g["min_p"] != 0.0 || g["presence_penalty"] != 1.5 {
		t.Fatalf("tuned request %v", g)
	}
	if r := got[1]["messages"].([]any)[1].(map[string]any); r["reasoning_content"] != "earlier thought" {
		t.Fatalf("reasoning not kept: %v", r)
	}
	if _, _, err := FromAttributes(map[string]string{"sampling.temperature": "warm"}); err == nil {
		t.Fatal("a bad number passed")
	}
}

// The thinking level of a client goes to the model as reasoning_effort; a
// client with no level sends no field, so the model keeps its default.
func TestReasoningEffort(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body)
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer srv.Close()
	msgs := []Message{{Role: "user", Content: "hi"}}
	for _, c := range []*Client{
		{BaseURL: srv.URL, Model: "m", HTTP: srv.Client(), ReasoningEffort: "high"},
		{BaseURL: srv.URL, Model: "m", HTTP: srv.Client()},
	} {
		if _, err := c.Chat(context.Background(), msgs, nil, 100); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := (&Client{BaseURL: srv.URL, Model: "m", HTTP: srv.Client(), ReasoningEffort: "low"}).ChatSchema(context.Background(), msgs, map[string]any{"type": "object"}, 100); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("%d requests, want 3", len(got))
	}
	if got[0]["reasoning_effort"] != "high" {
		t.Fatalf("request with a level: %v", got[0])
	}
	if _, ok := got[1]["reasoning_effort"]; ok {
		t.Fatalf("request with no level has reasoning_effort: %v", got[1])
	}
	if got[2]["reasoning_effort"] != "low" {
		t.Fatalf("schema request with a level: %v", got[2])
	}
}

// A client with Place asks for the base URL of each attempt and tells the
// end of each attempt with its status. A refused attempt goes again to the
// endpoint of a new Place. An error of Place ends the call with no retry,
// and the chain goes on to its next model.
func TestPlace(t *testing.T) {
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		w.Write([]byte(`{"error":{"type":"not_loaded","message":"not loaded"}}`))
	}))
	defer refuse.Close()
	serve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"model":"gemma","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer serve.Close()
	bases := []string{refuse.URL, serve.URL}
	var places int
	var ends []int
	c := &Client{Model: "gemma", Attempts: 2, HTTP: &http.Client{}, Place: func(context.Context) (string, func(int), error) {
		b := bases[places]
		places++
		return b, func(status int) { ends = append(ends, status) }, nil
	}}
	m, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hello"}}, nil, 10)
	if err != nil || m.Content != "hi" || places != 2 || len(ends) != 2 || ends[0] != 503 || ends[1] != 200 {
		t.Fatalf("chat = %+v %v; %d places, ends %v", m, err, places, ends)
	}
	none := &Client{Model: "nowhere", Attempts: 4, HTTP: &http.Client{}, Place: func(context.Context) (string, func(int), error) {
		places++
		return "", nil, errors.New("no host has nowhere loaded or room to load it")
	}}
	places = 0
	m, err = Chain{none, {BaseURL: serve.URL, Model: "next", HTTP: serve.Client()}}.Chat(context.Background(), []Message{{Role: "user", Content: "hello"}}, nil, 10)
	if err != nil || places != 1 || len(m.Skipped) != 1 || m.Skipped[0] != "nowhere: no host has nowhere loaded or room to load it" {
		t.Fatalf("no place: %+v %v; %d places", m, err, places)
	}
}

// A fake of the Gemini endpoint refuses a tool whose "required" is null
// (400, measured on 2026-12-13). The client sends an empty list in place of
// each null list of a schema keyword, at each depth, and leaves the tool of
// the caller as it is.
func TestToolSchemaNullListsGoAsEmptyLists(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		var body struct {
			Tools []struct {
				Function struct {
					Parameters map[string]json.RawMessage `json:"parameters"`
				} `json:"function"`
			} `json:"tools"`
		}
		json.Unmarshal(raw, &body)
		for _, tl := range body.Tools {
			if string(tl.Function.Parameters["required"]) == "null" {
				w.WriteHeader(400)
				w.Write([]byte(`[{"error":{"code":400,"message":"* GenerateContentRequest.tools[0].function_declarations[0].parameters.required: value at top-level must be a list"}}]`))
				return
			}
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer srv.Close()
	var none []string
	params := map[string]any{"type": "object", "required": none, "properties": map[string]any{
		"kind": map[string]any{"type": "string", "enum": none},
		"size": map[string]any{"type": "integer", "maximum": 12, "anyOf": []map[string]any{{"oneOf": nil, "allOf": nil}}},
	}}
	c := &Client{BaseURL: srv.URL, Model: "gemini-4-hydrogen", HTTP: srv.Client(), Attempts: 1}
	m, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, []Tool{{Name: "list_tasks", Parameters: params}}, 100)
	if err != nil || m.Content != "ok" {
		t.Fatalf("chat = %+v, %v; body %s", m, err, raw)
	}
	var body struct {
		Tools []struct {
			Function struct {
				Parameters any `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.Tools) != 1 {
		t.Fatalf("body %s: %v", raw, err)
	}
	want := map[string]any{"type": "object", "required": []any{}, "properties": map[string]any{
		"kind": map[string]any{"type": "string", "enum": []any{}},
		"size": map[string]any{"type": "integer", "maximum": 12.0, "anyOf": []any{map[string]any{"oneOf": []any{}, "allOf": []any{}}}},
	}}
	if got := body.Tools[0].Function.Parameters; !reflect.DeepEqual(got, want) {
		t.Fatalf("parameters sent as %#v, want %#v", got, want)
	}
	if params["required"].([]string) != nil {
		t.Fatalf("the tool of the caller changed: %v", params)
	}
	// The fake refuses a null "required": the test checks the fake as well
	// as the client.
	r, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"tools":[{"function":{"parameters":{"required":null}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 400 {
		t.Fatalf("the fake took a null required: status %d", r.StatusCode)
	}
}

// A fake of the Gemini endpoint: each tool call of its answer has
// "extra_content" (the thought signature), and the next request must carry
// it back unchanged, or the answer is 400 (measured on 2026-12-13). Unknown
// fields of the assistant message go back too; null fields do not. The
// endpoint gets the reasoning_effort of the client.
func TestToolCallExtraGoesBack(t *testing.T) {
	const sig = `{"google":{"thought_signature":"c2lnLTE="}}`
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Effort   string           `json:"reasoning_effort"`
			Messages []map[string]any `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		var all map[string]any
		json.Unmarshal(raw, &all)
		bodies = append(bodies, all)
		if len(body.Messages) == 1 {
			w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"refusal":null,"extra_content":{"note":"kept"},` +
				`"tool_calls":[{"id":"c1","type":"function","function":{"name":"recall","arguments":"{\"q\":\"x\"}"},"extra_content":` + sig + `}]}}]}`))
			return
		}
		a := body.Messages[1]
		calls, _ := a["tool_calls"].([]any)
		var want any
		json.Unmarshal([]byte(sig), &want)
		if len(calls) != 1 || !reflect.DeepEqual(calls[0].(map[string]any)["extra_content"], want) {
			w.WriteHeader(400)
			w.Write([]byte(`[{"error":{"code":400,"message":"Function call is missing a thought_signature in functionCall parts."}}]`))
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"}}]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Model: "gemini-4-neon", HTTP: srv.Client(), Attempts: 1, ReasoningEffort: "low"}
	msgs := []Message{{Role: "user", Content: "look it up"}}
	m, err := c.Chat(context.Background(), msgs, []Tool{{Name: "recall", Parameters: map[string]any{"type": "object"}}}, 100)
	if err != nil || len(m.ToolCalls) != 1 || string(m.ToolCalls[0].Extra["extra_content"]) != sig {
		t.Fatalf("first answer %+v %v", m, err)
	}
	msgs = append(msgs, m, Message{Role: "tool", ToolCallID: "c1", Name: "recall", Content: "found"})
	m, err = c.Chat(context.Background(), msgs, nil, 100)
	if err != nil || m.Content != "done" {
		t.Fatalf("second answer %+v %v", m, err)
	}
	if bodies[0]["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort not sent: %v", bodies[0])
	}
	a := bodies[1]["messages"].([]any)[1].(map[string]any)
	if fmt.Sprint(a["extra_content"]) != "map[note:kept]" || a["refusal"] != nil {
		t.Fatalf("assistant message sent back as %v", a)
	}
	if _, ok := a["refusal"]; ok {
		t.Fatalf("a null field went back: %v", a)
	}
	// Without the extra content, the fake refuses: the test checks the
	// fake as well as the client.
	msgs[1].ToolCalls[0].Extra = nil
	if _, err := c.Chat(context.Background(), msgs, nil, 100); err == nil || !strings.Contains(err.Error(), "thought_signature") {
		t.Fatalf("the fake took a tool call with no signature: %v", err)
	}
	// A client with no reasoning effort sends none.
	plain := &Client{BaseURL: srv.URL, Model: "m", HTTP: srv.Client(), Attempts: 1}
	if _, err := plain.Chat(context.Background(), msgs[:1], nil, 100); err != nil {
		t.Fatal(err)
	}
	if _, ok := bodies[len(bodies)-1]["reasoning_effort"]; ok {
		t.Fatalf("reasoning_effort sent with no effort: %v", bodies[len(bodies)-1])
	}
}

// Token gives the bearer of each attempt in place of APIKey, so a token
// that renews is used at the next call. An error of Token ends the call
// with no request and no retry.
func TestClientToken(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	tok, fail := "t1", error(nil)
	c := &Client{BaseURL: srv.URL, Model: "m", APIKey: "static", HTTP: srv.Client(),
		Token: func(context.Context) (string, error) { return tok, fail }}
	ctx := context.Background()
	for _, want := range []string{"t1", "t2"} {
		tok = want
		if _, err := c.Chat(ctx, []Message{{Role: "user", Content: "hi"}}, nil, 10); err != nil {
			t.Fatal(err)
		}
	}
	fail = errors.New("linkchain did not answer")
	if _, err := c.Chat(ctx, []Message{{Role: "user", Content: "hi"}}, nil, 10); err == nil || !strings.Contains(err.Error(), "linkchain did not answer") {
		t.Fatalf("a failed token: %v", err)
	}
	if fmt.Sprint(seen) != "[Bearer t1 Bearer t2]" {
		t.Fatalf("the endpoint got %v", seen)
	}
}

// An endpoint with magi_token is an inference host: each request has the
// own token of Magi, through the HTTP transport. magi_token with a key, or
// with no own token, is an error at the start.
func TestChainMagiToken(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	own := func(context.Context) (string, error) { return "magi-own-token", nil }
	t.Setenv("TEST_MODELS", `[{"base_url": "`+srv.URL+`", "model": "local", "magi_token": true}]`)
	chain, err := ChainFromEnv("TEST_MODELS", nil, own)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chain.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, 10); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(seen) != "[Bearer magi-own-token]" {
		t.Fatalf("the host got %v", seen)
	}
	for name, c := range map[string]struct {
		env string
		own func(context.Context) (string, error)
	}{
		"no own token": {`[{"base_url": "http://h.example.local/v1", "model": "local", "magi_token": true}]`, nil},
		"and a key":    {`[{"base_url": "http://h.example.local/v1", "model": "local", "magi_token": true, "key": "magi-secret-x"}]`, own},
		"and a file":   {`[{"base_url": "http://h.example.local/v1", "model": "local", "magi_token": true, "key_file": "/k"}]`, own},
	} {
		t.Setenv("TEST_MODELS", c.env)
		if _, err := ChainFromEnv("TEST_MODELS", nil, c.own); err == nil || !strings.Contains(err.Error(), "magi_token needs") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
