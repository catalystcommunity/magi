package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// The model choice for the turns of a persona (docs/models.md, "Model
// choice for a persona").

const personaModelUsage = "persona-model PERSONA [MODEL] [-thinking low|medium|high] [-all] [-clear]"

// personaModel shows, sets, or clears the model choice of the caller for
// a persona; with -all, the choice for all users (an admin). The flags can
// come before or after the arguments.
func (c *cli) personaModel(args []string) error {
	fs := flag.NewFlagSet("persona-model", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	thinking := fs.String("thinking", "", "low, medium, or high; absent: the default of the model")
	all := fs.Bool("all", false, "the choice for all users of the persona (an admin)")
	remove := fs.Bool("clear", false, "remove the choice")
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return fmt.Errorf("%v\nusage: %s", err, personaModelUsage)
		}
		rest = fs.Args()
		if len(rest) == 0 {
			break
		}
		pos, rest = append(pos, rest[0]), rest[1:]
	}
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New(personaModelUsage)
	}
	persona := pos[0]
	if !strings.Contains(persona, ":") {
		persona = "persona:" + persona
	}
	var info magiapi.PersonaModelInfo
	var err error
	switch {
	case *remove && len(pos) == 2:
		return errors.New("-clear takes no MODEL")
	case *remove:
		info, err = c.magi.ClearPersonaModel(c.ctx, magiapi.ClearPersonaModelRequest{Persona: persona, All: optBool(*all)})
	case len(pos) == 2:
		req := magiapi.SetPersonaModelRequest{Persona: persona, Model: pos[1], All: optBool(*all)}
		if *thinking != "" {
			req.Thinking = thinking
		}
		info, err = c.magi.SetPersonaModel(c.ctx, req)
	case *thinking != "" || *all:
		return errors.New("-thinking and -all need MODEL (or -clear)")
	default:
		info, err = c.magi.GetPersonaModel(c.ctx, magiapi.GetPersonaModelRequest{Persona: persona})
	}
	if err != nil {
		return err
	}
	printPersonaModel(info)
	return nil
}

func optBool(v bool) *bool {
	if !v {
		return nil
	}
	return &v
}

func choiceText(ch *magiapi.PersonaModelChoice) string {
	if ch == nil {
		return "none"
	}
	s := ch.Model
	if t := deref(ch.Thinking); t != "" {
		s += ", thinking " + t
	}
	return fmt.Sprintf("%s (set by %s, %s)", s, ch.By, time.UnixMilli(int64(ch.UpdatedMs)).Format("2006-01-02 15:04"))
}

func printPersonaModel(info magiapi.PersonaModelInfo) {
	fmt.Printf("%s\n", info.Persona)
	fmt.Printf("  for you:        %s\n", choiceText(info.Mine))
	fmt.Printf("  for all users:  %s\n", choiceText(info.All))
	fmt.Printf("  then:           the default selection of persona-turn (local models first)\n")
	if len(info.Models) == 0 {
		fmt.Println("No model can be chosen: the model catalog has no enabled model.")
		return
	}
	fmt.Println("Models that you can choose:")
	for _, m := range info.Models {
		fmt.Printf("  %-28s %-20s %s\n", m.Name, m.Provider, m.Description)
	}
}
