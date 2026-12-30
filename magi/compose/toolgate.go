package compose

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// toolRule is what toolGate knows of a tool. Each tool of toolDefs has a
// rule (a test checks this), so a new tool cannot leave the gate out.
type toolRule struct {
	// person: the tool acts for a person, so the turn needs one.
	person bool
	// effect: the tool changes something that stays after the turn.
	effect bool
	// untrusted: can the result carry text that other people or systems
	// wrote? Such a result marks the turn (docs/prompt-injection.md). Each
	// rule sets it: a test refuses the zero value, so a new tool must say
	// what it reads.
	untrusted trust
	// held: does the gate hold the call in a marked turn (owner decision
	// O6)? Each rule sets it, as untrusted.
	held hold
}

// trust tells if a tool result can carry text that other people or
// systems wrote.
type trust uint8

const (
	// trustUnset is no value. No rule has it.
	trustUnset trust = iota
	// trustOwn: the records of Magi, the words of the person, or the state
	// of Magi.
	trustOwn
	// trustOther: a page, an event, a Longhouse item, task output, or
	// messages of other people.
	trustOther
	// trustOtherSometimes: the handler marks the turn when its result has
	// such text (magi_system: the logs of a diagnosis; recall: an untrusted
	// record; search_conversation: a message that is not the words of the
	// person or of this persona alone, othersIn).
	trustOtherSometimes
)

// hold tells when the gate holds a call in a turn that read text of
// others: that text can ask for the call.
type hold uint8

const (
	// holdUnset is no value. No rule has it.
	holdUnset hold = iota
	holdNever
	// holdAlways: the tool keeps knowledge, starts work, or sends text to
	// other people or systems.
	holdAlways
	// holdGuests: the tool makes or changes a calendar event, and the
	// event goes to guests other than the person.
	holdGuests
)

var (
	readRule  = toolRule{person: true, untrusted: trustOwn, held: holdNever}
	readOther = toolRule{person: true, untrusted: trustOther, held: holdNever}
	writeRule = toolRule{person: true, effect: true, untrusted: trustOwn, held: holdNever}
	// heldRule is a write that text of others must not cause: knowledge
	// (rl-0011), new work, and text to other people or systems.
	heldRule   = toolRule{person: true, effect: true, untrusted: trustOwn, held: holdAlways}
	publicRule = toolRule{untrusted: trustOther, held: holdNever}
)

// toolRules has the rule of each tool.
var toolRules = map[string]toolRule{
	// recall shows the untrusted records, quoted; its handler marks the
	// turn when it shows one. The handler of search_conversation marks it
	// for a message of others (othersIn).
	"recall": {person: true, untrusted: trustOtherSometimes, held: holdNever}, "query_knowledge": readRule, "search_conversation": {person: true, untrusted: trustOtherSometimes, held: holdNever}, "remember": heldRule, "change_knowledge": heldRule,
	// A dispute changes no record, so heldAlways does not hold it: it runs
	// at once in a turn of the words of the person. writeRule does not fit:
	// it runs also in a turn that read text of others, and such text must
	// not flag the records of the person, which also sends a notice to the
	// owners (text to other people). heldRule holds it only in such a turn.
	"dispute_knowledge": heldRule,
	// A dispute closes for all readers: as change_knowledge.
	"resolve_dispute": heldRule,
	// Only the note taker has record_event (an "event" item).
	"record_event":      heldRule,
	"start_code_change": heldRule, "decide_task": writeRule, "cancel_task": writeRule,
	// The result names the Longhouse project.
	// investigate only reads a repository in a task environment with no
	// secrets, and the egress proxy controls its network traffic: a
	// confirmation of the person adds no protection (owner decision of
	// 2026-12-30, docs/decisions/0026).
	"investigate":      {person: true, effect: true, untrusted: trustOwn, held: holdNever},
	"start_task_queue": {person: true, effect: true, untrusted: trustOther, held: holdAlways},
	"magi_system":      {person: true, untrusted: trustOtherSometimes, held: holdNever},
	"list_tasks":       readRule, "task_status": readOther, "task_diff": readOther, "terminal_link": readRule, "list_runners": readRule, "list_models": readRule,
	"send_notice": heldRule, "list_devices": readRule, "quiet_mode": writeRule,
	"web_search": publicRule, "read_page": publicRule,
	"add_todo": writeRule, "set_reminder": writeRule, "list_todos": readRule, "finish_todo": writeRule, "change_todo": writeRule,
	"make_page": writeRule, "connect_account": writeRule,
	"calendar_events": readOther, "find_events": readOther, "free_busy": readRule,
	"create_event": {person: true, effect: true, untrusted: trustOwn, held: holdGuests},
	// The result shows the event as the calendar has it, with the text of
	// its other people.
	"change_event": {person: true, effect: true, untrusted: trustOther, held: holdGuests}, "cancel_event": writeRule,
	"longhouse_projects": readOther, "longhouse_tasks": readOther,
	"add_longhouse_task": heldRule, "update_longhouse_task": heldRule, "add_longhouse_project": heldRule,
}

// maxToolResult is the most bytes of a tool result that a model gets. The
// largest results that the tools make (a page, a patch with its file list)
// are below it; a result above it is a fault or an attack on the context.
const maxToolResult = 16000

// refusalMark starts each refusal of the gate.
const refusalMark = "Refused: "

// refusal is the text for the model when code does not let an action
// occur (docs/decisions/0005): what did not occur, the rule in one
// sentence, and what the model can do next.
func refusal(what, rule, next string) string {
	return refusalMark + what + "\nRule: " + rule + "\nNext: " + next
}

// toolFailed is true for a result that says that the tool did not do its
// work.
func toolFailed(out string) bool {
	return strings.HasPrefix(out, "error") || strings.HasPrefix(out, "Not recorded") || strings.HasPrefix(out, refusalMark)
}

// toolDone is true for a result that says that the tool did its work. A
// request for a confirmation is not a failure, and it is not the work.
func toolDone(out string) bool {
	return !toolFailed(out) && !strings.HasPrefix(out, "confirmation needed")
}

// annEffect is the annotation kind of an effect of a turn. The body is an
// effect.
const annEffect = "effect"

// effect is one action of a turn that changed something
// (docs/decisions/0004). The turn keeps its effects on its utterance. A
// turn that starts again, or a model that gives the same call two times,
// gets the result of the first time, and the action does not run again.
type effect struct {
	Key    string               `json:"key"`
	Tool   string               `json:"tool"`
	Args   map[string]string    `json:"args"`
	Result string               `json:"result"`
	Ref    *conversationapi.Ref `json:"ref,omitempty"`
	By     string               `json:"by,omitempty"`
}

// effectKey names an effect: the tool and its arguments. The same call
// has the same key in each start of the turn.
func effectKey(tool string, args map[string]string) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	h.Write([]byte(tool))
	for _, k := range keys {
		fmt.Fprintf(h, "\x00%s\x00%s", k, args[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// repeatMark starts the result of an effect that did not run again.
const repeatMark = "This action is complete in this turn. It did not run again. Its result: "

// annReplied marks an utterance whose turn posted its reply. The body is
// the id of the reply.
const annReplied = "replied"

// annIntent is the annotation kind of an action that started. The gate
// writes it before the handler runs, so that a restart between the change
// and the record of the effect finds the action (docs/decisions/0004).
// The body is an intent.
const annIntent = "intent"

// annIntentGone marks an intent that made no change. It is the body of the
// intent, and it closes each intent of the key that started before it.
const annIntentGone = "intent-gone"

// intent is an action of a turn that started and has no effect yet.
type intent struct {
	Key       string            `json:"key"`
	Tool      string            `json:"tool"`
	Args      map[string]string `json:"args"`
	StartedMs uint64            `json:"started_ms"`
	By        string            `json:"by,omitempty"`
}

// loadEffects reads what an earlier start of the turn did: its effects,
// the actions that started and have no effect (open, one for each key),
// and if it posted the reply.
func (s *System) loadEffects(ctx context.Context, utterance string) (effects map[string]effect, open []intent, replied bool) {
	effects, open, replied, err := s.readEffects(ctx, utterance)
	if err != nil {
		s.Log.Warn("read the effects of the turn", "utterance", utterance, "err", err)
	}
	return effects, open, replied
}

// readEffects is loadEffects with the error of the read. A confirmed held
// call does not run when Magi cannot read what the turn did.
func (s *System) readEffects(ctx context.Context, utterance string) (effects map[string]effect, open []intent, replied bool, err error) {
	effects = map[string]effect{}
	if s.Conversation == nil {
		return effects, nil, false, nil
	}
	res, err := s.Conversation.ListAnnotations(ctx, conversationapi.ListAnnotationsRequest{Utterance: utterance})
	if err != nil {
		return effects, nil, false, err
	}
	started := map[string]intent{}
	gone := map[string]uint64{}
	for _, a := range res.Annotations {
		var e effect
		var in intent
		switch {
		case a.Kind == annReplied:
			replied = true
		case a.Kind == annEffect && json.Unmarshal([]byte(a.Body), &e) == nil && e.Key != "":
			effects[e.Key] = e
		case a.Kind == annIntent && json.Unmarshal([]byte(a.Body), &in) == nil && in.Key != "":
			if in.StartedMs >= started[in.Key].StartedMs {
				started[in.Key] = in
			}
		case a.Kind == annIntentGone && json.Unmarshal([]byte(a.Body), &in) == nil && in.Key != "":
			gone[in.Key] = max(gone[in.Key], in.StartedMs)
		}
	}
	for key, in := range started {
		if _, done := effects[key]; done {
			continue
		}
		if g, ok := gone[key]; ok && in.StartedMs <= g {
			continue
		}
		open = append(open, in)
	}
	sort.Slice(open, func(i, j int) bool { return open[i].StartedMs < open[j].StartedMs })
	return effects, open, replied, nil
}

// effectsOf reads only the effects.
func (s *System) effectsOf(ctx context.Context, utterance string) map[string]effect {
	effects, _, _ := s.loadEffects(ctx, utterance)
	return effects
}

// sortedEffects gives the effects in a stable order.
func sortedEffects(m map[string]effect) []effect {
	out := make([]effect, 0, len(m))
	for _, e := range m {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tool+out[i].Key < out[j].Tool+out[j].Key })
	return out
}

// keepEffect stores an effect on the utterance of the turn.
func (s *System) keepEffect(ctx context.Context, t *toolTurn, e effect) {
	if t.ts.effects == nil {
		t.ts.effects = map[string]effect{}
	}
	t.ts.effects[e.Key] = e
	if s.Conversation == nil || t.utt.Id == "" {
		return
	}
	body, err := json.Marshal(e)
	if err != nil {
		return
	}
	if _, err := s.Conversation.Annotate(ctx, conversationapi.AnnotateRequest{Utterance: t.utt.Id, Kind: annEffect, Body: string(body)}); err != nil {
		s.Log.Warn("keep the effect of the turn", "utterance", t.utt.Id, "tool", e.Tool, "err", err)
	}
}

// keepIntent records on the utterance of the turn that an action starts.
// A gate with no utterance has no turn that can start again, and it needs
// no record.
func (s *System) keepIntent(ctx context.Context, t *toolTurn, in intent) error {
	if s.Conversation == nil || t.utt.Id == "" {
		return nil
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	_, err = s.Conversation.Annotate(ctx, conversationapi.AnnotateRequest{Utterance: t.utt.Id, Kind: annIntent, Body: string(body)})
	return err
}

// dropIntent records that an action made no change: a later start does
// not look for its effect.
func (s *System) dropIntent(ctx context.Context, t *toolTurn, in intent) {
	if s.Conversation == nil || t.utt.Id == "" {
		return
	}
	body, err := json.Marshal(in)
	if err != nil {
		return
	}
	if _, err := s.Conversation.Annotate(ctx, conversationapi.AnnotateRequest{Utterance: t.utt.Id, Kind: annIntentGone, Body: string(body)}); err != nil {
		s.Log.Warn("drop the intent of the turn", "utterance", t.utt.Id, "tool", in.Tool, "err", err)
	}
}

// principal is the one identity that a turn acts for
// (docs/decisions/0008). Code selects it from verified facts: the owner of
// the run, which the workflow service set from the token of the request,
// and the author of the message. Text never changes it.
type principal struct{ subject string }

// person is true when the turn acts for a person. A turn of a device with
// no identity, or of a service, has no person: it gets only the tools
// that need none.
func (p principal) person() bool { return strings.HasPrefix(p.subject, "user:") }

// turnPrincipal gives the principal of the turn of a message. The message
// of a person starts a turn only for that person: a run whose owner is
// not the author of the message does not act. There is no fallback
// identity.
func turnPrincipal(a workflowapi.Assignment, utt conversationapi.Utterance) (principal, error) {
	if utt.AuthorKind == "human" && utt.Author != a.Owner {
		return principal{}, fmt.Errorf("the turn is for %s and the message is of %s: one turn acts for one principal", a.Owner, utt.Author)
	}
	return principal{subject: a.Owner}, nil
}

// toolTurn is the part of a persona turn that the gate needs.
type toolTurn struct {
	a   workflowapi.Assignment
	as  conversationLens
	utt conversationapi.Utterance
	ts  *turnState
	// tools are the tools of the persona in this turn.
	tools []string
	// by names the caller when it is not the persona model ("note-taker").
	by string
	// confirmed is the id of the held call that the person confirmed and
	// that this turn runs: the gate does not hold it again.
	confirmed string
}

// toolResult is one tool call that went through the gate.
type toolResult struct {
	Out     string
	Ref     *conversationapi.Ref
	Refused bool
	// Call is the record of the call for the turn log.
	Call map[string]any
}

// gateArgs reads the arguments that a model gave. They must be one JSON
// object.
func gateArgs(raw string) (map[string]string, bool) {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, true
	}
	var in map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &in) != nil || in == nil {
		return nil, false
	}
	return toolArgs(raw), true
}

// toolGate runs one tool call of a persona turn (docs/decisions/0003). It
// is the only caller of the tool handlers. Steps: find the tool, check
// the arguments, check the authority, hold a call that text of others can
// have caused (it waits for the person: heldcall.go), run, limit the
// result, mark the turn after text of others, record. The caller puts Out
// in the fence of the turn. args is nil when the
// arguments were not valid.
func (s *System) toolGate(ctx context.Context, t *toolTurn, name string, args map[string]string) toolResult {
	start := time.Now()
	ctx = withKnowledgeOrigin(ctx, map[string]string{"persona": t.as.persona, "tool": name, "utterance": t.utt.Id, "run": t.a.Run, "by": t.by})
	before, held := len(t.ts.untrusted), len(t.ts.held)
	out, ref, refused := s.gated(ctx, t, name, args)
	// A handler refuses with the same form as the gate.
	refused = refused || strings.HasPrefix(out, refusalMark)
	out = limitResult(out)
	call := map[string]any{"tool": name, "args": args, "result": out, "ms": time.Since(start).Milliseconds()}
	if refused {
		call["refused"] = true
	}
	if len(t.ts.held) > held {
		call["held"] = t.ts.held[len(t.ts.held)-1]
	}
	if t.confirmed != "" {
		call["confirmed"] = t.confirmed
	}
	// The handler ran and its result can carry text of others: the rest
	// of the turn, and the next turn, cannot act on it. An error counts:
	// it can repeat the words of the other system.
	marks := !refused && toolRules[name].untrusted == trustOther
	if marks {
		t.ts.mark(name)
	}
	if marks || len(t.ts.untrusted) > before {
		call["untrusted"] = true
	}
	if t.by != "" {
		call["by"] = t.by
	}
	return toolResult{Out: out, Ref: ref, Refused: refused, Call: call}
}

// limitResult cuts a result that is above maxToolResult, between two
// characters, and says so.
func limitResult(out string) string {
	n := len(out)
	if n <= maxToolResult {
		return out
	}
	cut := maxToolResult
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut] + fmt.Sprintf("\n[Magi cut this result: it had %d bytes and the limit is %d. Ask for a smaller part.]", n, maxToolResult)
}

func (s *System) gated(ctx context.Context, t *toolTurn, name string, args map[string]string) (out string, ref *conversationapi.Ref, refused bool) {
	rule, known := toolRules[name]
	if !known || !slices.Contains(t.tools, name) {
		return refusal(fmt.Sprintf("the tool %q did not run.", name),
			"A persona can call only the tools that it has in this turn.",
			"Use one of your tools: "+strings.Join(t.tools, ", ")+". If none fits, tell the person what you cannot do."), nil, true
	}
	if args == nil {
		return refusal(fmt.Sprintf("the tool %q did not run.", name),
			"The arguments of a tool call are one JSON object.",
			"Call "+name+" again with a JSON object that has the arguments of its description."), nil, true
	}
	if rule.person && !(principal{subject: t.a.Owner}).person() {
		return refusal(fmt.Sprintf("the tool %q did not run.", name),
			"This tool acts for a person, and this turn has no verified person.",
			"Tell the person that they must sign in for this. "+strings.Join(t.publicTools(), ", ")+" need no person."), nil, true
	}
	if rule.effect {
		key := effectKey(name, args)
		if e, ok := t.ts.effects[key]; ok {
			return repeatMark + e.Result, e.Ref, false
		}
		if _, ok := t.ts.doubt[key]; ok {
			return refusal(fmt.Sprintf("the tool %q did not run again.", name),
				"Magi stopped during this action in an earlier start of this turn, and it could not find out if the action made its change.",
				doubtText+" Say what Magi tried to do, ask the person to look, and tell them that they can ask again."), nil, true
		}
		if s.holds(ctx, t, name, rule, args) {
			return s.holdCall(ctx, t, name, args), nil, true
		}
		// The record comes before the change: a restart after the change
		// then finds the action and does not repeat it (settle.go).
		in := intent{Key: key, Tool: name, Args: args, StartedMs: nowMs(), By: t.by}
		if err := s.keepIntent(ctx, t, in); err != nil {
			s.Log.Warn("keep the intent of the turn", "utterance", t.utt.Id, "tool", name, "err", err)
			return refusal(fmt.Sprintf("the tool %q did not run.", name),
				"Magi records an action before it makes a change, so that a restart does not repeat the change. That record failed.",
				"Tell the person that Magi cannot make this change now and that they can ask again later."), nil, true
		}
		defer func() {
			switch {
			case !refused && toolDone(out):
				s.keepEffect(ctx, t, effect{Key: key, Tool: name, Args: args, Result: out, Ref: ref, By: t.by})
			case !strings.HasPrefix(out, "error"):
				// A refusal, a request for a confirmation, or "Not recorded":
				// the handler made no change. An error can come after the
				// change (the answer was lost), so its intent stays open.
				s.dropIntent(ctx, t, in)
			}
		}()
	}
	out, ref = s.runTool(ctx, t, name, args)
	return out, ref, false
}

// mark records that the turn read text that other people or systems
// wrote. source names the tool or the context, never the text.
func (ts *turnState) mark(source string) {
	if !slices.Contains(ts.untrusted, source) {
		ts.untrusted = append(ts.untrusted, source)
	}
}

// marked is true when this turn or the turn before it read text of others.
func (ts *turnState) marked() bool { return len(ts.untrusted)+len(ts.carried) > 0 }

// othersIn is true when one of the messages us can carry text of others:
// a message of another person or persona, an event or task output, or a
// reply of this persona from a turn that read such text. A reply can
// repeat what its turn read (docs/prompt-injection.md), so only a reply
// whose turn log has no mark is the words of the persona alone.
func (s *System) othersIn(ctx context.Context, as conversationLens, us []conversationapi.Utterance) bool {
	for _, u := range us {
		switch {
		case u.AuthorKind == "human" && u.Author == as.person:
		case u.AuthorKind == "persona" && u.Author == as.persona:
			if s.replyMarked(ctx, as, u.Id) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// replyMarked is true when the turn of a persona reply read text of others
// or got a mark from the turn before it. The turn log is on the message
// that the reply answers. When Magi cannot find or read the log, it cannot
// tell what the turn read, and the reply counts as marked.
func (s *System) replyMarked(ctx context.Context, as conversationLens, reply string) bool {
	links, err := s.Conversation.ListLinks(ctx, conversationapi.ListLinksRequest{Utterance: reply, Person: as.p(), Persona: as.v()})
	if err != nil {
		s.Log.Warn("read the links of a reply", "utterance", reply, "err", err)
		return true
	}
	for _, l := range links.Links {
		if l.Kind != "reply-to" || l.Utterance != reply || l.Target.Kind != "utterance" {
			continue
		}
		res, err := s.Conversation.ListAnnotations(ctx, conversationapi.ListAnnotationsRequest{Utterance: l.Target.Ref})
		if err != nil {
			s.Log.Warn("read the turn log of a reply", "utterance", l.Target.Ref, "err", err)
			return true
		}
		found := false
		for _, an := range res.Annotations {
			var log turnLog
			if an.Kind != "interpretation" || json.Unmarshal([]byte(an.Body), &log) != nil {
				continue
			}
			found = true
			if len(log.Untrusted)+len(log.Carried) > 0 {
				return true
			}
		}
		return !found
	}
	return true
}

// holds is true when the gate holds the call: the turn is marked, and the
// rule of the tool holds it (owner decision O6). Text of others can ask
// for the call, and the model cannot tell an instruction of the person
// from one of the text. A call that the person confirmed in the app is not
// held again.
func (s *System) holds(ctx context.Context, t *toolTurn, name string, rule toolRule, args map[string]string) bool {
	if t.confirmed != "" {
		return false
	}
	if heldAlways(name, args) != "" {
		return true
	}
	if !t.ts.marked() {
		return false
	}
	switch rule.held {
	case holdAlways:
		return true
	case holdGuests:
		return s.eventHasGuests(ctx, t.a.Owner, name, args)
	}
	return false
}

// heldAlways gives the rule of a call that the gate holds in each turn,
// also in a turn that read no text of others, or "". An undo takes back
// what the person did or confirmed, and a promote lets text of others into
// the prompts: the persona can propose them, and the person decides them
// (owner decisions O4 and O5, docs/decisions/0026).
func heldAlways(name string, args map[string]string) string {
	if name != "change_knowledge" {
		return ""
	}
	switch args["operation"] {
	case "undo":
		return "An undo of a knowledge change waits for the person: Magi undoes it only after the person confirms it in the Magi app (owner decision O5)."
	case "promote":
		return "A promote of an untrusted record waits for the person: Magi promotes it only after the person confirms it in the Magi app (owner decision O4)."
	}
	return ""
}

// doubtText tells the model that Magi does not know the result of an
// action that an earlier start of the turn began.
const doubtText = "Magi does not know if this action is complete. Tell the person."

// runTool runs the handler of a tool, with no checks of the gate.
func (s *System) runTool(ctx context.Context, t *toolTurn, name string, args map[string]string) (string, *conversationapi.Ref) {
	if out, ok := s.webTool(ctx, t.utt.Text, t.ts, name, args, t.a.Owner); ok {
		return out, nil
	}
	if out, ref, ok := s.extraTool(ctx, t.a, t.as, t.utt, t.ts, name, args); ok {
		return out, ref
	}
	return s.personaTool(ctx, t.a, t.as, t.utt, name, args)
}

// publicTools are the tools of the turn that need no person.
func (t *toolTurn) publicTools() []string {
	var out []string
	for _, n := range t.tools {
		if r, ok := toolRules[n]; ok && !r.person {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return []string{"No tools"}
	}
	return out
}
