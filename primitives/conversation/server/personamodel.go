package server

import (
	"context"
	"slices"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/conversation/api"
	"github.com/catalystcommunity/magi/primitives/conversation/store"
)

// The model choice for the turns of a persona (docs/models.md, "Model
// choice for a persona"). A person sets it for their own turns; an admin
// sets it for all users of the persona. This service keeps the choice.
// Magi checks the model name against the model catalog, because only Magi
// reads the catalog.

var thinkingLevels = []string{"low", "medium", "high"}

// maxModelName is the longest model name of a choice.
const maxModelName = 200

// choiceOf returns the person of a choice call: the choice for all users
// (all, with the admin scope), the caller, or person for a privileged
// caller. The persona must be there.
func (s *Service) choiceOf(ctx context.Context, persona string, person *string, all bool) (string, error) {
	if deref(person) == store.AllPeople {
		return "", rpc.Invalid("person %q is not a person: use all", store.AllPeople)
	}
	if all {
		p, err := rpc.Caller(ctx)
		if err != nil {
			return "", err
		}
		if !p.Has(ScopeAdmin) {
			return "", rpc.Denied("the model choice for all users of a persona needs %s", ScopeAdmin)
		}
		if deref(person) != "" {
			return "", rpc.Invalid("do not set person with all")
		}
	}
	who := store.AllPeople
	if !all {
		var err error
		if who, err = s.person(ctx, person); err != nil {
			return "", err
		}
	}
	if _, err := s.DB.GetPersona(ctx, persona); err != nil {
		return "", notFound(err, "persona %s", persona)
	}
	return who, nil
}

func (s *Service) personaModels(ctx context.Context, persona, person string) (api.PersonaModels, error) {
	if person == store.AllPeople {
		// The choice for all users has no "mine".
		_, all, err := s.DB.PersonaModels(ctx, persona, store.AllPeople)
		return api.PersonaModels{All: all}, err
	}
	mine, all, err := s.DB.PersonaModels(ctx, persona, person)
	return api.PersonaModels{Mine: mine, All: all}, err
}

func (s *Service) GetPersonaModel(ctx context.Context, req api.GetPersonaModelRequest) (api.PersonaModels, error) {
	who, err := s.choiceOf(ctx, req.Persona, req.Person, false)
	if err != nil {
		return api.PersonaModels{}, err
	}
	return s.personaModels(ctx, req.Persona, who)
}

func (s *Service) SetPersonaModel(ctx context.Context, req api.SetPersonaModelRequest) (api.PersonaModels, error) {
	who, err := s.choiceOf(ctx, req.Persona, req.Person, deref(req.All))
	if err != nil {
		return api.PersonaModels{}, err
	}
	switch {
	case req.Model == "" || len(req.Model) > maxModelName:
		return api.PersonaModels{}, rpc.Invalid("model must be the name of a catalog model (1 to %d bytes)", maxModelName)
	case deref(req.Thinking) != "" && !slices.Contains(thinkingLevels, *req.Thinking):
		return api.PersonaModels{}, rpc.Invalid("thinking must be one of %v, or absent for the default of the model", thinkingLevels)
	}
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.PersonaModels{}, err
	}
	by := p.Subject
	if b := deref(req.By); b != "" && b != p.Subject {
		if !privileged(p) {
			return api.PersonaModels{}, rpc.Denied("by needs %s", ScopeActAs)
		}
		by = b
	}
	thinking := req.Thinking
	if deref(thinking) == "" {
		thinking = nil
	}
	if err := s.DB.PutPersonaModel(ctx, api.PersonaModel{Persona: req.Persona, Person: who, Model: req.Model, Thinking: thinking,
		By: by, UpdatedMs: s.nowMs()}); err != nil {
		return api.PersonaModels{}, err
	}
	return s.personaModels(ctx, req.Persona, who)
}

func (s *Service) ClearPersonaModel(ctx context.Context, req api.ClearPersonaModelRequest) (api.PersonaModels, error) {
	who, err := s.choiceOf(ctx, req.Persona, req.Person, deref(req.All))
	if err != nil {
		return api.PersonaModels{}, err
	}
	if err := s.DB.DeletePersonaModel(ctx, req.Persona, who); err != nil {
		return api.PersonaModels{}, err
	}
	return s.personaModels(ctx, req.Persona, who)
}
