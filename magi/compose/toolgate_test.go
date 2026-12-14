package compose

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/catalystcommunity/magi/lib/authn"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// Each tool that a persona can get has a rule, and no rule is left of a
// tool that is gone.
func TestEachToolHasAGateRule(t *testing.T) {
	defs := toolDefs()
	for name := range defs {
		if _, ok := toolRules[name]; !ok {
			t.Errorf("tool %q has no rule in toolRules", name)
		}
	}
	for name := range toolRules {
		// record_event has no definition: no persona gets it, and only the
		// note taker calls it (noteTakerTools).
		if _, ok := defs[name]; !ok && !(name == "record_event" && slices.Contains(noteTakerTools, name)) {
			t.Errorf("toolRules has %q, which is not a tool", name)
		}
	}
	for id, p := range profiles {
		for _, name := range p.tools {
			if _, ok := defs[name]; !ok {
				t.Errorf("persona %s has the tool %q, which has no definition", id, name)
			}
		}
	}
}

// Only the gate calls the tool handlers (docs/decisions/0003).
func TestOnlyTheGateCallsToolHandlers(t *testing.T) {
	// handler -> the functions that can call it.
	callers := map[string][]string{
		"webTool":     {"runTool"},
		"extraTool":   {"runTool"},
		"personaTool": {"runTool"},
		// The settle of a turn that starts again runs a keyed handler
		// again with the arguments that went through the gate (settle.go).
		"runTool":  {"gated", "settleOne"},
		"planTool": {"extraTool"},
		"workTool": {"extraTool"},
		"makePage": {"extraTool"},
		"gated":    {"toolGate"},
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if allowed, ok := callers[sel.Sel.Name]; ok && !contains(allowed, fn.Name.Name) {
					t.Errorf("%s: %s uses %s; only %v can (tool calls go through toolGate)",
						fset.Position(sel.Pos()), fn.Name.Name, sel.Sel.Name, allowed)
				}
				return true
			})
		}
	}
}

func contains(l []string, s string) bool {
	i := sort.SearchStrings(l, s)
	return i < len(l) && l[i] == s
}

func gateTurn(owner string, tools ...string) *toolTurn {
	return &toolTurn{a: workflowapi.Assignment{Owner: owner}, ts: &turnState{pages: map[string]bool{}}, tools: tools}
}

// A refusal has three parts, and the handler does not run.
func assertRefusal(t *testing.T, res toolResult, rule string) {
	t.Helper()
	lines := strings.Split(res.Out, "\n")
	if !res.Refused || len(lines) != 3 || !strings.HasPrefix(lines[0], refusalMark) ||
		!strings.HasPrefix(lines[1], "Rule: ") || !strings.HasPrefix(lines[2], "Next: ") {
		t.Fatalf("not a refusal with three parts: %+v", res)
	}
	if !strings.Contains(lines[1], rule) {
		t.Fatalf("rule = %q, want it to contain %q", lines[1], rule)
	}
	if res.Call["refused"] != true || !toolFailed(res.Out) {
		t.Fatalf("the refusal is not recorded as one: %+v", res.Call)
	}
}

func TestGateRefusals(t *testing.T) {
	s := &System{} // a refusal comes before any service is used
	ctx := context.Background()
	// A tool that the persona does not have, also when Magi has it.
	assertRefusal(t, s.toolGate(ctx, gateTurn("user:a@example.local", "recall"), "decide_task", map[string]string{}), "only the tools that it has")
	assertRefusal(t, s.toolGate(ctx, gateTurn("user:a@example.local", "recall"), "no_such_tool", map[string]string{}), "only the tools that it has")
	// Arguments that are not a JSON object.
	for _, raw := range []string{"{", "[1]", `"text"`, "null"} {
		args, ok := gateArgs(raw)
		if ok {
			t.Fatalf("gateArgs(%q) passed", raw)
		}
		assertRefusal(t, s.toolGate(ctx, gateTurn("user:a@example.local", "recall"), "recall", args), "one JSON object")
	}
	if args, ok := gateArgs(`{"query":"x","n":3}`); !ok || args["query"] != "x" || args["n"] != "3" {
		t.Fatalf("gateArgs = %v, %v", args, ok)
	}
	if args, ok := gateArgs(""); !ok || args == nil {
		t.Fatal("empty arguments are an empty object")
	}
	// A turn with no person: tools for a person are refused, and the
	// refusal names the tools that need no person.
	for _, owner := range []string{"", "service:magi", "device:kitchen"} {
		res := s.toolGate(ctx, gateTurn(owner, "recall", "web_search"), "recall", map[string]string{"query": "x"})
		assertRefusal(t, res, "no verified person")
		if !strings.Contains(res.Out, "web_search") {
			t.Fatalf("the refusal does not name what is possible: %s", res.Out)
		}
	}
}

// A result above the limit is cut between two characters, with a note.
func TestGateLimitsTheResult(t *testing.T) {
	if got := limitResult("short"); got != "short" {
		t.Fatalf("a short result changed: %q", got)
	}
	// "é" has two bytes; with one byte before, the limit is in the middle
	// of a character.
	out := limitResult("x" + strings.Repeat("é", maxToolResult))
	body, note, ok := strings.Cut(out, "\n[Magi cut this result")
	if !ok || !strings.Contains(note, "Ask for a smaller part") {
		t.Fatalf("no cut note: %q", out[len(out)-80:])
	}
	if len(body) != maxToolResult-1 || !utf8.ValidString(body) {
		t.Fatalf("cut at %d bytes, valid=%v", len(body), utf8.ValidString(body))
	}
	// A tool that needs no person runs in a turn with no person. Its own
	// rule refuses here, in the same form as the gate, and the call is
	// recorded.
	res := (&System{Search: &Searcher{Web: http.DefaultClient}}).toolGate(context.Background(), gateTurn("", "read_page"), "read_page", map[string]string{"url": "https://example.local/"})
	assertRefusal(t, res, "read_page reads only")
	if res.Call["tool"] != "read_page" || res.Call["result"] != res.Out {
		t.Fatalf("read_page: %+v", res)
	}
}

// originKnowledge keeps the origin of each knowledge write. It makes each
// entity that a write names and gives no existing records.
type originKnowledge struct {
	knowledgeapi.KnowledgeService
	mu      sync.Mutex
	origins []string // "operation origin"
}

func (f *originKnowledge) keep(op string, origin *string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.origins = append(f.origins, op+" "+deref(origin))
}

func (f *originKnowledge) Self(_ context.Context, r knowledgeapi.SelfRequest) (knowledgeapi.Entity, error) {
	f.keep("self", r.Origin)
	return knowledgeapi.Entity{Id: "ent_me", Kind: "person", Label: "Alice", Aliases: []string{"me"}, Owners: []string{deref(r.ActFor)}}, nil
}

func (f *originKnowledge) PutEntity(_ context.Context, r knowledgeapi.PutEntityRequest) (knowledgeapi.Entity, error) {
	f.keep("put-entity", r.Origin)
	return knowledgeapi.Entity{Id: "ent_" + strings.ToLower(r.Label), Kind: r.Kind, Label: r.Label, Owners: []string{deref(r.ActFor)}}, nil
}

func (f *originKnowledge) Assert(_ context.Context, r knowledgeapi.AssertRequest) (knowledgeapi.Claim, error) {
	f.keep("assert", r.Origin)
	return knowledgeapi.Claim{Id: "clm_1", Subject: r.Subject, Relation: r.Relation, Object: r.Object, Value: r.Value, Status: "current"}, nil
}

func (f *originKnowledge) Search(context.Context, knowledgeapi.SearchRequest) (knowledgeapi.SearchResponse, error) {
	return knowledgeapi.SearchResponse{}, nil
}

func (f *originKnowledge) About(_ context.Context, r knowledgeapi.AboutRequest) (knowledgeapi.AboutResponse, error) {
	return knowledgeapi.AboutResponse{Entity: knowledgeapi.Entity{Id: r.Id}}, nil
}

// writes gives the origins of the writes since the last call, as maps.
func (f *originKnowledge) writes(t *testing.T) map[string]map[string]string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]map[string]string{}
	for _, w := range f.origins {
		op, origin, _ := strings.Cut(w, " ")
		var o map[string]string
		if err := json.Unmarshal([]byte(origin), &o); err != nil {
			t.Fatalf("%s: origin %q: %v", op, origin, err)
		}
		out[op] = o
	}
	f.origins = nil
	return out
}

// Each knowledge write of a tool call has the origin of the call: the
// persona, the tool, the utterance, the run, and the note taker.
func TestGateGivesKnowledgeOrigin(t *testing.T) {
	f := &originKnowledge{}
	var buf strings.Builder
	sys := lessonRepoSystem(t, f, &buf)
	owner := "user:alice@example.local"
	turn := func(by string) *toolTurn {
		return &toolTurn{a: workflowapi.Assignment{Run: "run_7", Owner: owner}, as: conversationLens{person: owner, persona: "magi"},
			utt: conversationapi.Utterance{Id: "utt_3"}, ts: &turnState{effects: map[string]effect{}}, tools: []string{"remember"}, by: by}
	}
	args := map[string]string{"subject": "me", "relation": "sister", "object": "Dana", "object_kind": "person"}
	if out := sys.toolGate(context.Background(), turn(""), "remember", args).Out; !strings.HasPrefix(out, "Recorded") {
		t.Fatalf("remember: %s", out)
	}
	w := f.writes(t)
	want := map[string]string{"persona": "magi", "tool": "remember", "utterance": "utt_3", "run": "run_7"}
	for _, op := range []string{"self", "put-entity", "assert"} {
		if !maps.Equal(w[op], want) {
			t.Errorf("%s: origin %v, want %v", op, w[op], want)
		}
	}
	// The note taker uses the same gate, and the origin names it.
	sys.toolGate(context.Background(), turn("note-taker"), "remember", args)
	if got := f.writes(t)["assert"]; got["by"] != "note-taker" || got["persona"] != "magi" || got["tool"] != "remember" {
		t.Errorf("note taker: origin %v", got)
	}
	// An API method names the operation and the caller.
	ctx := authn.With(context.Background(), authn.Principal{Subject: owner, Kind: authn.KindUser})
	if _, err := (&Service{S: sys}).Remember(ctx, magiapi.RememberRequest{Subject: "me", Relation: "dentist", Object: ptr("Dr. Rivera")}); err != nil {
		t.Fatal(err)
	}
	if got, want := f.writes(t)["assert"], map[string]string{"tool": "remember", "by": owner}; !maps.Equal(got, want) {
		t.Errorf("API: origin %v, want %v", got, want)
	}
}

// An origin value is cut to maxOriginValue bytes between two characters, so
// that the origin stays below the limit of the knowledge primitive.
func TestKnowledgeOriginLimit(t *testing.T) {
	long := strings.Repeat("é", maxOriginValue)
	o := knowledgeOrigin(withKnowledgeOrigin(context.Background(), map[string]string{"persona": long, "tool": long, "utterance": long, "run": long, "by": long, "empty": " "}))
	if o == nil || len(*o) > 2048 || !utf8.ValidString(*o) || strings.Contains(*o, "empty") {
		t.Fatalf("origin of %d bytes: %v", len(deref(o)), o)
	}
	if knowledgeOrigin(context.Background()) != nil {
		t.Fatal("a context with no origin gave one")
	}
}
