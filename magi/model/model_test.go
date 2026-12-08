package model

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
