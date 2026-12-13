package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// fakeChoices answers the three calls of the model choice and keeps the
// requests.
type fakeChoices struct {
	magiapi.MagiService
	info   magiapi.PersonaModelInfo
	gets   []magiapi.GetPersonaModelRequest
	sets   []magiapi.SetPersonaModelRequest
	clears []magiapi.ClearPersonaModelRequest
}

func (f *fakeChoices) GetPersonaModel(_ context.Context, r magiapi.GetPersonaModelRequest) (magiapi.PersonaModelInfo, error) {
	f.gets = append(f.gets, r)
	f.info.Persona = r.Persona
	return f.info, nil
}

func (f *fakeChoices) SetPersonaModel(_ context.Context, r magiapi.SetPersonaModelRequest) (magiapi.PersonaModelInfo, error) {
	f.sets = append(f.sets, r)
	if deref(r.All) {
		return magiapi.PersonaModelInfo{}, rpc.Denied("only an admin can choose the model of a persona for all users")
	}
	f.info.Persona = r.Persona
	f.info.Mine = &magiapi.PersonaModelChoice{Model: r.Model, Thinking: r.Thinking, By: "user:a@example.local", UpdatedMs: 1770000000000}
	return f.info, nil
}

func (f *fakeChoices) ClearPersonaModel(_ context.Context, r magiapi.ClearPersonaModelRequest) (magiapi.PersonaModelInfo, error) {
	f.clears = append(f.clears, r)
	f.info.Persona = r.Persona
	f.info.Mine = nil
	return f.info, nil
}

func choiceCLI(t *testing.T, f *fakeChoices) *cli {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	tok, err := iss.Issue(authn.Principal{Subject: "user:a@example.local", Kind: authn.KindUser}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("MagiService", magiapi.MagiServiceOps(f))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	c := &cli{p: profile{Server: h.URL, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(h.URL, rpc.StaticToken(tok)))
	return c
}

// persona-model shows the choice and the models, sets a model with a
// thinking level (flags before or after the arguments), and clears it.
func TestPersonaModelCommand(t *testing.T) {
	f := &fakeChoices{info: magiapi.PersonaModelInfo{
		All: &magiapi.PersonaModelChoice{Model: "qwen-local", By: "user:root@example.local", UpdatedMs: 1770000000000},
		Models: []magiapi.ChoosableModel{
			{Name: "glm-5.3", Provider: "api.example.local", Description: "A hosted model.", Tags: []string{"hosted"}},
			{Name: "qwen-local", Provider: "inference hosts", Description: "A local model.", Tags: []string{"local"}},
		}}}
	c := choiceCLI(t, f)

	out := capture(t, func() error { return c.run("persona-model", []string{"butler"}) })
	for _, want := range []string{"persona:butler", "for you:        none", "for all users:  qwen-local (set by user:root@example.local",
		"glm-5.3", "api.example.local", "A hosted model.", "qwen-local", "inference hosts"} {
		if !strings.Contains(out, want) {
			t.Fatalf("show output %q misses %q", out, want)
		}
	}
	if len(f.gets) != 1 || f.gets[0].Persona != "persona:butler" {
		t.Fatalf("get requests %+v", f.gets)
	}

	out = capture(t, func() error {
		return c.run("persona-model", []string{"persona:butler", "glm-5.3", "-thinking", "high"})
	})
	if !strings.Contains(out, "for you:        glm-5.3, thinking high") {
		t.Fatalf("set output %q", out)
	}
	if len(f.sets) != 1 || f.sets[0] != (magiapi.SetPersonaModelRequest{Persona: "persona:butler", Model: "glm-5.3", Thinking: f.sets[0].Thinking}) ||
		deref(f.sets[0].Thinking) != "high" {
		t.Fatalf("set requests %+v", f.sets)
	}
	// Flags first, with no thinking level: none goes to the server.
	capture(t, func() error { return c.run("persona-model", []string{"-thinking", "", "butler", "qwen-local"}) })
	if len(f.sets) != 2 || f.sets[1].Model != "qwen-local" || f.sets[1].Thinking != nil || f.sets[1].All != nil {
		t.Fatalf("second set %+v", f.sets[1])
	}

	// -all goes to the server, which refuses a person who is not an admin.
	err := c.run("persona-model", []string{"butler", "glm-5.3", "-all"})
	if err == nil || !strings.Contains(err.Error(), "only an admin") || len(f.sets) != 3 || !deref(f.sets[2].All) {
		t.Fatalf("set for all: %v, %+v", err, f.sets)
	}

	out = capture(t, func() error { return c.run("persona-model", []string{"butler", "-clear"}) })
	if !strings.Contains(out, "for you:        none") || len(f.clears) != 1 || f.clears[0].Persona != "persona:butler" || f.clears[0].All != nil {
		t.Fatalf("clear: %q %+v", out, f.clears)
	}
	capture(t, func() error { return c.run("persona-model", []string{"-all", "-clear", "butler"}) })
	if len(f.clears) != 2 || !deref(f.clears[1].All) {
		t.Fatalf("clear for all: %+v", f.clears)
	}

	// Wrong use: an error before a call.
	calls := len(f.gets) + len(f.sets) + len(f.clears)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "persona-model PERSONA"},
		{[]string{"butler", "glm-5.3", "extra"}, "persona-model PERSONA"},
		{[]string{"butler", "glm-5.3", "-clear"}, "-clear takes no MODEL"},
		{[]string{"butler", "-thinking", "high"}, "need MODEL"},
		{[]string{"butler", "-all"}, "need MODEL"},
		{[]string{"butler", "-fast"}, "flag provided but not defined: -fast"},
	} {
		if err := c.run("persona-model", tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("persona-model %v: %v, want %q", tc.args, err, tc.want)
		}
	}
	if n := len(f.gets) + len(f.sets) + len(f.clears); n != calls {
		t.Fatalf("wrong use made %d calls", n-calls)
	}
}
