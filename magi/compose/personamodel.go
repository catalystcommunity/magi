package compose

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"sort"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
)

// Model choice for a persona (docs/models.md, "Model choice for a
// persona"). The decision of the owner (2026-12-13): persona turns prefer
// the local models, and a person can choose a model, a provider (through
// the endpoint of the model), and a thinking level for themselves. The
// choice applies only to that person. An admin can set it for all users
// of a persona. The conversation service keeps the choices, as it keeps
// the attention settings; Magi checks the model against the catalog.

// GetPersonaModel gives the choices of the caller for a persona and the
// models that a choice can name.
func (m *Service) GetPersonaModel(ctx context.Context, req magiapi.GetPersonaModelRequest) (magiapi.PersonaModelInfo, error) {
	res, err := m.S.Conversation.GetPersonaModel(AsCaller(ctx), conversationapi.GetPersonaModelRequest{Persona: req.Persona})
	if err != nil {
		return magiapi.PersonaModelInfo{}, err
	}
	return m.S.personaModelInfo(ctx, req.Persona, res)
}

// SetPersonaModel sets the choice of the caller, or with all the choice
// for all users of the persona (an admin call). The model must be an
// enabled model of the catalog.
func (m *Service) SetPersonaModel(ctx context.Context, req magiapi.SetPersonaModelRequest) (magiapi.PersonaModelInfo, error) {
	if err := m.S.choosable(ctx, req.Model); err != nil {
		return magiapi.PersonaModelInfo{}, err
	}
	in := conversationapi.SetPersonaModelRequest{Persona: req.Persona, Model: req.Model, Thinking: req.Thinking}
	cctx := AsCaller(ctx)
	if deref(req.All) {
		by, err := m.S.choiceAdmin(ctx)
		if err != nil {
			return magiapi.PersonaModelInfo{}, err
		}
		in.All, in.By, cctx = ptr(true), &by, m.S.AsService(ctx)
	}
	if _, err := m.S.Conversation.SetPersonaModel(cctx, in); err != nil {
		return magiapi.PersonaModelInfo{}, err
	}
	return m.GetPersonaModel(ctx, magiapi.GetPersonaModelRequest{Persona: req.Persona})
}

// ClearPersonaModel removes the choice of the caller, or with all the
// choice for all users of the persona (an admin call).
func (m *Service) ClearPersonaModel(ctx context.Context, req magiapi.ClearPersonaModelRequest) (magiapi.PersonaModelInfo, error) {
	in := conversationapi.ClearPersonaModelRequest{Persona: req.Persona}
	cctx := AsCaller(ctx)
	if deref(req.All) {
		if _, err := m.S.choiceAdmin(ctx); err != nil {
			return magiapi.PersonaModelInfo{}, err
		}
		in.All, cctx = ptr(true), m.S.AsService(ctx)
	}
	if _, err := m.S.Conversation.ClearPersonaModel(cctx, in); err != nil {
		return magiapi.PersonaModelInfo{}, err
	}
	return m.GetPersonaModel(ctx, magiapi.GetPersonaModelRequest{Persona: req.Persona})
}

// choiceAdmin returns the subject of the caller when the caller can set
// the choice for all users of a persona.
func (s *System) choiceAdmin(ctx context.Context) (string, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return "", err
	}
	if s.isOperator(ctx) != nil {
		return "", rpc.Denied("only an admin can choose the model of a persona for all users")
	}
	return p.Subject, nil
}

// choosable checks that a choice can name the model: an enabled model of
// the catalog.
func (s *System) choosable(ctx context.Context, name string) error {
	if s.Router == nil || s.Router.Catalog == nil {
		return rpc.Invalid("this installation has no model catalog, so there is no model to choose")
	}
	if name == "" {
		return rpc.Invalid("give the name of a model of the catalog")
	}
	// Not the cache of the turns: a model that an operator just enabled
	// can be chosen at once.
	cctx, cancel := s.Router.ctx(ctx)
	defer cancel()
	mod, err := s.Router.Catalog.GetModel(cctx, modelsapi.GetModelRequest{Name: name})
	switch {
	case rpc.CodeOf(err) == 404:
		return rpc.Invalid("the model catalog has no model %q (magi persona-model PERSONA lists the models)", name)
	case err != nil:
		// The error of the call can name the host of the catalog.
		s.Log.Warn("model catalog", "model", name, "err", err)
		return rpc.Unavailable("the model catalog did not answer")
	case !mod.Enabled:
		return rpc.Invalid("the model %q is disabled in the model catalog", name)
	}
	return nil
}

func (s *System) personaModelInfo(ctx context.Context, persona string, res conversationapi.PersonaModels) (magiapi.PersonaModelInfo, error) {
	out := magiapi.PersonaModelInfo{Persona: persona, Mine: choiceInfo(res.Mine), All: choiceInfo(res.All),
		Models: []magiapi.ChoosableModel{}, Admin: s.isOperator(ctx) == nil}
	if s.Router == nil || s.Router.Catalog == nil {
		return out, nil
	}
	cctx, cancel := s.Router.ctx(ctx)
	defer cancel()
	ml, err := s.Router.Catalog.ListModels(cctx, modelsapi.ListModelsRequest{})
	if err != nil {
		s.Log.Warn("model catalog", "persona", persona, "err", err)
		return out, rpc.Unavailable("the model catalog did not answer")
	}
	for _, mod := range ml.Models {
		if !mod.Enabled {
			continue
		}
		tags := mod.Tags
		if tags == nil {
			tags = []string{}
		}
		out.Models = append(out.Models, magiapi.ChoosableModel{Name: mod.Name, Description: mod.Description, Provider: providerOf(mod), Tags: tags})
	}
	sort.Slice(out.Models, func(i, j int) bool { return out.Models[i].Name < out.Models[j].Name })
	return out, nil
}

func choiceInfo(c *conversationapi.PersonaModel) *magiapi.PersonaModelChoice {
	if c == nil {
		return nil
	}
	return &magiapi.PersonaModelChoice{Model: c.Model, Thinking: c.Thinking, By: c.By, UpdatedMs: c.UpdatedMs}
}

// providerOf names where a model runs: the host of the base URL of its
// endpoint, or the inference hosts.
func providerOf(m modelsapi.Model) string {
	if m.Inference != nil || deref(m.Endpoint.BaseUrl) == "" {
		return "inference hosts"
	}
	if u, err := url.Parse(*m.Endpoint.BaseUrl); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return *m.Endpoint.BaseUrl
}

// personaModelChoices puts the choices of person for persona in ctx: the
// choice of the person, then the choice of an admin for all users. When
// the conversation service does not answer, the turn uses the selection
// of the task: a turn with the default model is better than no turn.
func (s *System) personaModelChoices(ctx context.Context, person, persona string) (context.Context, *choiceUse) {
	res, err := s.Conversation.GetPersonaModel(ctx, conversationapi.GetPersonaModelRequest{Persona: persona, Person: &person})
	if err != nil {
		s.Log.Warn("persona model choice", "person", person, "persona", persona, "err", err)
		return ctx, nil
	}
	var choices []modelChoice
	if c := res.Mine; c != nil {
		choices = append(choices, modelChoice{Model: c.Model, Thinking: deref(c.Thinking)})
	}
	if c := res.All; c != nil && !slices.ContainsFunc(choices, func(x modelChoice) bool { return x.Model == c.Model && x.Thinking == deref(c.Thinking) }) {
		choices = append(choices, modelChoice{Model: c.Model, Thinking: deref(c.Thinking), All: true})
	}
	if len(choices) == 0 {
		return ctx, nil
	}
	return withModelChoices(ctx, choices...)
}

// choiceNote is the note at the end of a reply that the first chosen
// model did not write. The person learns it once: later replies with the
// same chosen model and no answer from it get no note (generated_by names
// the model of each reply). When the chosen model answers again, or the
// choice changes, the next failure gets a note again.
func (s *System) choiceNote(person, persona string, use *choiceUse, served string) string {
	if use == nil || len(use.choices) == 0 {
		return ""
	}
	first := use.choices[0]
	answered, why := use.result()
	key := person + "\x00" + persona
	if answered == first.Model {
		s.choiceNoted.Delete(key)
		return ""
	}
	if served == "" || why == "" {
		// No model answered (the reply tells the failure), or the first
		// choice was not tried.
		return ""
	}
	if was, ok := s.choiceNoted.Load(key); ok && was == first.Model {
		return ""
	}
	s.choiceNoted.Store(key, first.Model)
	whose := "The model that you chose"
	if first.All {
		whose = "The model that an admin chose for this persona"
	}
	return fmt.Sprintf("\n\n(Magi: %s, %s, did not answer: %s. %s answered.)", whose, first.Model, why, served)
}
