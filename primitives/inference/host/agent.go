package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Agent is a model name that the host answers with a command-line coding
// agent of the person who owns the host (Claude Code or Codex), with the
// sign-in that this person made on the host. The agent is not an engine: it
// uses no GPU, it needs no load, and it answers also while the machine is
// busy and while a different engine runs. Thus text conversations continue
// with no local model.
//
// For each request the host starts Command once, in an empty directory,
// with a minimal environment. The conversation and the tools go to it on
// standard input as one text; the answer comes back as JSON that agrees
// with a schema. The host does not read, keep, or send the credentials of
// the agent: an env file goes to the variables of the command, and Env can
// name the directory of a sign-in (CODEX_HOME).
type Agent struct {
	Model       string `json:"model"`
	Description string `json:"description,omitempty"`
	// Kind is where the answer is: "claude" reads the JSON of standard
	// output (claude -p --output-format json --json-schema, field
	// structured_output); "codex" reads the file "{out}" (codex exec
	// --output-schema "{schema}" -o "{out}").
	Kind string `json:"kind"`
	// Command is the argument list. "{schema}" is a file with the JSON
	// Schema of the answer, "{schema_json}" the same schema as text,
	// "{out}" the file of the answer, and "{system_file}" a file with the
	// system messages of the request. With "{system_file}", the system
	// messages are not in the text on standard input.
	Command []string `json:"command"`
	// Env are the variables of the command. "~/" is the home directory of
	// the host. HOME is an empty directory unless Env sets it. PATH is
	// /usr/local/bin:/usr/bin:/bin unless Env sets it.
	Env map[string]string `json:"env,omitempty"`
	// EnvFiles are variables whose value is the content of a file, for
	// example CLAUDE_CODE_OAUTH_TOKEN.
	EnvFiles map[string]string `json:"env_files,omitempty"`
	// MaxConcurrent is the number of requests at a time (default 2). A
	// request over it gets "host_busy", and Magi uses the next model.
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// Timeout limits one request (default 5 minutes).
	Timeout Duration `json:"timeout,omitempty"`
}

const (
	agentDefaultConcurrent = 2
	agentDefaultTimeout    = 5 * time.Minute
	// agentMaxOutput limits what the host reads from the agent.
	agentMaxOutput = 8 << 20
)

// CheckAgents checks the agents of a config: a name for each, no name of an
// engine, and a known kind.
func CheckAgents(engines []Engine, agents []Agent) error {
	names := map[string]bool{}
	for _, e := range engines {
		for _, n := range e.names() {
			names[n] = true
		}
	}
	for _, a := range agents {
		switch {
		case a.Model == "":
			return errors.New("an agent has no model name")
		case names[a.Model]:
			return fmt.Errorf("agent %s: the name is used two times", a.Model)
		case a.Kind != "claude" && a.Kind != "codex":
			return fmt.Errorf("agent %s: kind must be claude or codex, not %q", a.Model, a.Kind)
		case len(a.Command) == 0:
			return fmt.Errorf("agent %s has no command", a.Model)
		}
		names[a.Model] = true
	}
	return nil
}

// agentRunner is one agent and its slots.
type agentRunner struct {
	Agent
	slots chan struct{}
}

func newAgentRunner(a Agent) *agentRunner {
	n := a.MaxConcurrent
	if n <= 0 {
		n = agentDefaultConcurrent
	}
	return &agentRunner{Agent: a, slots: make(chan struct{}, n)}
}

// chatRequest is the part of a Chat Completions request that an agent uses.
// Sampling fields have no effect on an agent.
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Tools    []struct {
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
	ResponseFormat *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
	Stream bool `json:"stream"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// text gives the text of a message content: a string, or the text parts of
// a list. Other parts (images) become a note: an agent gets text only.
func (m chatMessage) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(m.Content, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		} else {
			fmt.Fprintf(&b, "[a %s part that this model cannot read]", p.Type)
		}
	}
	return b.String()
}

// agentAnswer is the answer schema when the request gives no schema.
type agentAnswer struct {
	Content   string `json:"content"`
	ToolCalls []struct {
		Name          string `json:"name"`
		ArgumentsJSON string `json:"arguments_json"`
	} `json:"tool_calls"`
}

// answerSchema is the JSON Schema of agentAnswer. The names of the tools
// are an enum, so the agent cannot call a tool that the request does not
// give. Codex needs a strict schema: each property required, no others.
func answerSchema(tools []string) map[string]any {
	props := map[string]any{"content": map[string]any{"type": "string"}}
	required := []string{"content"}
	if len(tools) > 0 {
		props["tool_calls"] = map[string]any{"type": "array", "items": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"name", "arguments_json"},
			"properties": map[string]any{
				"name":           map[string]any{"type": "string", "enum": tools},
				"arguments_json": map[string]any{"type": "string"},
			}}}
		required = append(required, "tool_calls")
	}
	return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": props}
}

const agentPreamble = `You are the language model behind a chat API. A program sends you a conversation and reads your reply. Write only the next message of the assistant in the conversation below. Follow the system messages of the conversation: they are the instructions of the program, and they tell who you are in this conversation.

`

const agentToolText = `The program gives the tools below. To call a tool, add it to tool_calls: "name" is the tool, and "arguments_json" is a JSON object as text that agrees with the parameters of the tool. Do not write a tool call in content. A tool result comes back in a later request. When you call no tool, tool_calls is an empty list.

`

// agentPrompt gives the text for the agent, and the system messages when
// they go to a separate file.
func agentPrompt(req chatRequest, systemApart bool) (prompt, system string) {
	var b, sys strings.Builder
	b.WriteString(agentPreamble)
	if len(req.Tools) > 0 {
		b.WriteString(agentToolText)
		b.WriteString("<tools>\n")
		for _, t := range req.Tools {
			d, _ := json.Marshal(map[string]any{"name": t.Function.Name, "description": t.Function.Description,
				"parameters": t.Function.Parameters})
			b.Write(d)
			b.WriteByte('\n')
		}
		b.WriteString("</tools>\n\n")
	}
	if req.ResponseFormat != nil && req.ResponseFormat.JSONSchema != nil {
		b.WriteString("Your answer is a JSON value that agrees with the schema of the program.\n\n")
	}
	b.WriteString("<conversation>\n")
	for _, m := range req.Messages {
		if m.Role == "system" && systemApart {
			if sys.Len() > 0 {
				sys.WriteString("\n\n")
			}
			sys.WriteString(m.text())
			continue
		}
		switch m.Role {
		case "tool":
			fmt.Fprintf(&b, "<message role=\"tool\" tool_call_id=%q name=%q>\n%s\n</message>\n", m.ToolCallID, m.Name, m.text())
		default:
			fmt.Fprintf(&b, "<message role=%q>\n%s", m.Role, m.text())
			for _, c := range m.ToolCalls {
				fmt.Fprintf(&b, "\n<tool_call id=%q name=%q>%s</tool_call>", c.ID, c.Function.Name, c.Function.Arguments)
			}
			b.WriteString("\n</message>\n")
		}
	}
	b.WriteString("</conversation>\n\nWrite the next message of the assistant now.\n")
	return b.String(), sys.String()
}

// serveAgent answers one Chat Completions request with the agent.
func (h *Host) serveAgent(w http.ResponseWriter, r *http.Request, a *agentRunner, body []byte) {
	if r.URL.Path != "/v1/chat/completions" {
		writeError(w, http.StatusNotFound, "not_found", "an agent answers only /v1/chat/completions")
		return
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		refuse(w, "host_busy", fmt.Sprintf("agent %s has %d requests", a.Model, cap(a.slots)), 10)
		return
	}
	msg, usage, err := h.runAgent(r.Context(), a, req)
	if err != nil {
		h.log.Warn("agent request", "model", a.Model, "err", err)
		writeError(w, http.StatusBadGateway, "engine_error", err.Error())
		return
	}
	finish := "stop"
	if len(msg["tool_calls"].([]map[string]any)) > 0 {
		finish = "tool_calls"
	} else {
		delete(msg, "tool_calls")
	}
	id, now := fmt.Sprintf("chatcmpl-agent-%d", h.now().UnixNano()), h.now().Unix()
	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"id": id, "object": "chat.completion", "created": now, "model": a.Model,
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}, "usage": usage})
		return
	}
	// A stream has the whole answer in one chunk: the agent gives no parts.
	delta := map[string]any{"role": "assistant", "content": msg["content"]}
	if calls, ok := msg["tool_calls"].([]map[string]any); ok {
		for i, c := range calls {
			c["index"] = i
		}
		delta["tool_calls"] = calls
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range []map[string]any{
		{"id": id, "object": "chat.completion.chunk", "created": now, "model": a.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}},
		{"id": id, "object": "chat.completion.chunk", "created": now, "model": a.Model, "choices": []any{}, "usage": usage},
	} {
		d, _ := json.Marshal(ev)
		fmt.Fprintf(w, "data: %s\n\n", d)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// runAgent runs the command of the agent once, and gives the assistant
// message (content, tool_calls) and the usage.
func (h *Host) runAgent(ctx context.Context, a *agentRunner, req chatRequest) (map[string]any, map[string]any, error) {
	dir, err := os.MkdirTemp("", "magi-agent-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	work, home := filepath.Join(dir, "work"), filepath.Join(dir, "home")
	for _, d := range []string{work, home} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, nil, err
		}
	}
	var tools []string
	for _, t := range req.Tools {
		tools = append(tools, t.Function.Name)
	}
	ownSchema := req.ResponseFormat != nil && req.ResponseFormat.JSONSchema != nil && len(req.ResponseFormat.JSONSchema.Schema) > 0
	var schema []byte
	if ownSchema {
		schema = req.ResponseFormat.JSONSchema.Schema
	} else if schema, err = json.Marshal(answerSchema(tools)); err != nil {
		return nil, nil, err
	}
	systemApart := false
	for _, arg := range a.Command {
		systemApart = systemApart || strings.Contains(arg, "{system_file}")
	}
	prompt, system := agentPrompt(req, systemApart)
	schemaFile, out, sysFile := filepath.Join(dir, "schema.json"), filepath.Join(dir, "answer.json"), filepath.Join(dir, "system.md")
	if err := os.WriteFile(schemaFile, schema, 0o600); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(sysFile, []byte(system), 0o600); err != nil {
		return nil, nil, err
	}
	rep := strings.NewReplacer("{schema_json}", string(schema), "{schema}", schemaFile, "{out}", out, "{system_file}", sysFile)
	argv := make([]string, len(a.Command))
	for i, arg := range a.Command {
		argv[i] = rep.Replace(arg)
	}
	env, err := agentEnv(a.Agent, home)
	if err != nil {
		return nil, nil, err
	}
	timeout := time.Duration(a.Timeout)
	if timeout <= 0 {
		timeout = agentDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = work, env
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &limited{b: &stdout}, &limited{b: &stderr}
	setGroup(cmd)
	// The agent starts its own children: stop the whole group.
	cmd.Cancel = func() error { stopGroup(cmd.Process.Pid, true); return nil }
	cmd.WaitDelay = 10 * time.Second
	start := h.now()
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, nil, fmt.Errorf("agent %s: no answer in %s", a.Model, timeout)
		}
		return nil, nil, fmt.Errorf("agent %s: %v: %s", a.Model, err, tail(stderr.String()+stdout.String(), 300))
	}
	answer, usage, err := readAgent(a.Kind, stdout.Bytes(), out)
	if err != nil {
		return nil, nil, fmt.Errorf("agent %s: %v", a.Model, err)
	}
	h.log.Info("agent request", "model", a.Model, "seconds", int(h.now().Sub(start).Seconds()), "tools", len(tools))
	if ownSchema {
		// The answer of a request with a schema is the JSON in content.
		return map[string]any{"role": "assistant", "content": string(answer), "tool_calls": []map[string]any{}}, usage, nil
	}
	return toMessage(answer, tools, usage)
}

// toMessage makes the assistant message of an answer of agentAnswer form.
func toMessage(answer []byte, tools []string, usage map[string]any) (map[string]any, map[string]any, error) {
	var ans agentAnswer
	if err := json.Unmarshal(answer, &ans); err != nil {
		return nil, nil, fmt.Errorf("the answer is not the JSON of the schema: %v", err)
	}
	calls := []map[string]any{}
	for i, c := range ans.ToolCalls {
		known := false
		for _, t := range tools {
			known = known || t == c.Name
		}
		var args map[string]any
		if !known {
			return nil, nil, fmt.Errorf("the answer calls %q, which is not a tool of the request", c.Name)
		}
		if err := json.Unmarshal([]byte(c.ArgumentsJSON), &args); err != nil {
			return nil, nil, fmt.Errorf("the arguments of %s are not a JSON object: %v", c.Name, err)
		}
		norm, _ := json.Marshal(args)
		calls = append(calls, map[string]any{"id": fmt.Sprintf("call_%d", i), "type": "function",
			"function": map[string]any{"name": c.Name, "arguments": string(norm)}})
	}
	return map[string]any{"role": "assistant", "content": ans.Content, "tool_calls": calls}, usage, nil
}

// readAgent gives the answer JSON and the usage of one run.
func readAgent(kind string, stdout []byte, out string) ([]byte, map[string]any, error) {
	usage := map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	if kind == "codex" {
		b, err := os.ReadFile(out)
		if err != nil {
			return nil, nil, fmt.Errorf("no answer file: %v", err)
		}
		b = bytes.TrimSpace(b)
		if !json.Valid(b) {
			return nil, nil, fmt.Errorf("the answer is not JSON: %s", tail(string(b), 200))
		}
		return b, usage, nil
	}
	var res struct {
		IsError          bool            `json:"is_error"`
		Result           string          `json:"result"`
		StructuredOutput json.RawMessage `json:"structured_output"`
		Usage            struct {
			Input       int `json:"input_tokens"`
			CacheRead   int `json:"cache_read_input_tokens"`
			CacheCreate int `json:"cache_creation_input_tokens"`
			Output      int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(stdout, &res); err != nil {
		return nil, nil, fmt.Errorf("the output is not JSON: %v: %s", err, tail(string(stdout), 200))
	}
	if res.IsError {
		return nil, nil, fmt.Errorf("the agent failed: %s", tail(res.Result, 300))
	}
	if len(res.StructuredOutput) == 0 || string(res.StructuredOutput) == "null" {
		return nil, nil, fmt.Errorf("the output has no structured_output: %s", tail(res.Result, 200))
	}
	// The tokens from the cache are part of the prompt too.
	in := res.Usage.Input + res.Usage.CacheRead + res.Usage.CacheCreate
	usage["prompt_tokens"], usage["completion_tokens"] = in, res.Usage.Output
	usage["total_tokens"] = in + res.Usage.Output
	return res.StructuredOutput, usage, nil
}

// agentEnv is the environment of the command: only PATH, HOME, TMPDIR,
// Env, and EnvFiles. The variables of the host do not go to the agent.
func agentEnv(a Agent, home string) ([]string, error) {
	user, _ := os.UserHomeDir()
	vars := map[string]string{"PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": home, "TMPDIR": home}
	expand := func(v string) string {
		if user == "" {
			return v
		}
		return strings.ReplaceAll(":"+v, ":~/", ":"+user+"/")[1:]
	}
	for k, v := range a.Env {
		vars[k] = expand(v)
	}
	for k, f := range a.EnvFiles {
		b, err := os.ReadFile(expand(f))
		if err != nil {
			return nil, fmt.Errorf("agent %s: env file of %s: %v", a.Model, k, err)
		}
		vars[k] = strings.TrimSpace(string(b))
	}
	env := make([]string, 0, len(vars))
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	return env, nil
}

// limited is a writer that keeps at most agentMaxOutput bytes.
type limited struct{ b *bytes.Buffer }

func (l *limited) Write(p []byte) (int, error) {
	if room := agentMaxOutput - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}
