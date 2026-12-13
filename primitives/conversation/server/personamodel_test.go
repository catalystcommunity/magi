package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	api "github.com/catalystcommunity/magi/primitives/conversation/api"
	"github.com/catalystcommunity/magi/primitives/conversation/server"
)

// wantError checks the code and a part of the text of an error, so that a
// case fails for the reason that it names.
func wantError(t *testing.T, err error, code int, text string) {
	t.Helper()
	wantCode(t, err, code)
	if !strings.Contains(err.Error(), text) {
		t.Fatalf("error = %v, want %q in it", err, text)
	}
}

// The model choice of a person applies to that person only; the choice of
// an admin applies to all users of the persona. Each operation goes
// through the HTTP transport with the generated client.
func TestPersonaModel(t *testing.T) {
	e := setup(t, 1, time.Second)
	ctx := context.Background()
	admin := e.client(0, "user:root@example.local", server.ScopeAdmin)
	must[api.Persona](t)(admin.PutPersona(ctx, api.PutPersonaRequest{Id: butler, Name: "Butler", Sharing: "public", Members: []string{alice, bob}}))
	a, b, svc := e.client(0, alice), e.client(0, bob), e.client(0, "service:magi", server.ScopeActAs)

	// No choice at the start.
	got := must[api.PersonaModels](t)(a.GetPersonaModel(ctx, api.GetPersonaModelRequest{Persona: butler}))
	if got.Mine != nil || got.All != nil {
		t.Fatalf("choice at the start = %+v", got)
	}

	// Alice chooses a model with a thinking level.
	got = must[api.PersonaModels](t)(a.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, Model: "glm-5.3", Thinking: ptr("high")}))
	if got.Mine == nil || got.Mine.Model != "glm-5.3" || deref(got.Mine.Thinking) != "high" || got.Mine.Person != alice ||
		got.Mine.Persona != butler || got.Mine.By != alice || got.Mine.UpdatedMs == 0 || got.All != nil {
		t.Fatalf("alice after set = %+v", got)
	}
	// Bob shares the persona and keeps no choice.
	if got := must[api.PersonaModels](t)(b.GetPersonaModel(ctx, api.GetPersonaModelRequest{Persona: butler})); got.Mine != nil || got.All != nil {
		t.Fatalf("bob after the choice of alice = %+v", got)
	}

	// The admin chooses for all users: both see it as all; alice keeps hers.
	got = must[api.PersonaModels](t)(admin.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, All: ptr(true), Model: "qwen3.6-35b"}))
	if got.All == nil || got.All.Model != "qwen3.6-35b" || got.All.Thinking != nil || got.All.Person != "*" || got.Mine != nil {
		t.Fatalf("admin after set for all = %+v", got)
	}
	got = must[api.PersonaModels](t)(b.GetPersonaModel(ctx, api.GetPersonaModelRequest{Persona: butler}))
	if got.Mine != nil || got.All == nil || got.All.Model != "qwen3.6-35b" {
		t.Fatalf("bob after the choice for all = %+v", got)
	}
	got = must[api.PersonaModels](t)(a.GetPersonaModel(ctx, api.GetPersonaModelRequest{Persona: butler}))
	if got.Mine == nil || got.Mine.Model != "glm-5.3" || got.All == nil || got.All.Model != "qwen3.6-35b" {
		t.Fatalf("alice after the choice for all = %+v", got)
	}

	// Magi reads the choices of a person with act-as, and names the admin
	// who set a choice for all users.
	got = must[api.PersonaModels](t)(svc.GetPersonaModel(ctx, api.GetPersonaModelRequest{Persona: butler, Person: ptr(alice)}))
	if got.Mine == nil || got.Mine.Model != "glm-5.3" {
		t.Fatalf("alice through act-as = %+v", got)
	}
	magiAdmin := e.client(0, "service:magi", server.ScopeActAs, server.ScopeAdmin)
	got = must[api.PersonaModels](t)(magiAdmin.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, All: ptr(true), Model: "gemma-4-12b", By: ptr(carol)}))
	if got.All == nil || got.All.Model != "gemma-4-12b" || got.All.By != carol {
		t.Fatalf("set for all by a named admin = %+v", got)
	}

	// Errors, each with its reason.
	_, err := b.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, All: ptr(true), Model: "glm-5.3"})
	wantError(t, err, http.StatusForbidden, "all users of a persona needs "+server.ScopeAdmin)
	_, err = b.ClearPersonaModel(ctx, api.ClearPersonaModelRequest{Persona: butler, All: ptr(true)})
	wantError(t, err, http.StatusForbidden, "all users of a persona needs "+server.ScopeAdmin)
	_, err = b.GetPersonaModel(ctx, api.GetPersonaModelRequest{Persona: butler, Person: ptr(alice)})
	wantError(t, err, http.StatusForbidden, "acting for "+alice)
	_, err = b.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, Person: ptr(alice), Model: "glm-5.3"})
	wantError(t, err, http.StatusForbidden, "acting for "+alice)
	_, err = b.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, Model: "glm-5.3", By: ptr(alice)})
	wantError(t, err, http.StatusForbidden, "by needs")
	_, err = a.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, Model: "glm-5.3", Thinking: ptr("max")})
	wantError(t, err, http.StatusBadRequest, "thinking must be one of")
	_, err = a.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, Model: ""})
	wantError(t, err, http.StatusBadRequest, "model must be the name")
	_, err = a.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: "persona:nobody", Model: "glm-5.3"})
	wantError(t, err, http.StatusNotFound, "persona persona:nobody")
	_, err = admin.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, All: ptr(true), Person: ptr(alice), Model: "glm-5.3"})
	wantError(t, err, http.StatusBadRequest, "do not set person with all")
	_, err = svc.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, Person: ptr("*"), Model: "glm-5.3"})
	wantError(t, err, http.StatusBadRequest, "use all")
	// A failed call changed nothing.
	got = must[api.PersonaModels](t)(a.GetPersonaModel(ctx, api.GetPersonaModelRequest{Persona: butler}))
	if got.Mine == nil || got.Mine.Model != "glm-5.3" || deref(got.Mine.Thinking) != "high" || got.All == nil || got.All.Model != "gemma-4-12b" {
		t.Fatalf("alice after the errors = %+v", got)
	}

	// A new choice replaces the old one; an empty thinking level is the
	// default of the model.
	got = must[api.PersonaModels](t)(a.SetPersonaModel(ctx, api.SetPersonaModelRequest{Persona: butler, Model: "claude-opus-5-5-cli", Thinking: ptr("")}))
	if got.Mine == nil || got.Mine.Model != "claude-opus-5-5-cli" || got.Mine.Thinking != nil {
		t.Fatalf("alice after a new choice = %+v", got)
	}

	// Clear: alice goes back to the choice for all users; a clear of no
	// choice is no error.
	got = must[api.PersonaModels](t)(a.ClearPersonaModel(ctx, api.ClearPersonaModelRequest{Persona: butler}))
	if got.Mine != nil || got.All == nil || got.All.Model != "gemma-4-12b" {
		t.Fatalf("alice after clear = %+v", got)
	}
	must[api.PersonaModels](t)(b.ClearPersonaModel(ctx, api.ClearPersonaModelRequest{Persona: butler}))
	got = must[api.PersonaModels](t)(admin.ClearPersonaModel(ctx, api.ClearPersonaModelRequest{Persona: butler, All: ptr(true)}))
	if got.All != nil || got.Mine != nil {
		t.Fatalf("after the admin clear = %+v", got)
	}
	if got := must[api.PersonaModels](t)(b.GetPersonaModel(ctx, api.GetPersonaModelRequest{Persona: butler})); got.Mine != nil || got.All != nil {
		t.Fatalf("bob after all clears = %+v", got)
	}
}
