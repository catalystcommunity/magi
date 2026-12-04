package host

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeAgent writes a shell script that acts as an agent command: it keeps
// its standard input, its arguments, and its environment in dir, and then
// runs body.
func fakeAgent(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "agent.sh")
	script := "#!/bin/sh\ncat > " + filepath.Join(dir, "stdin.txt") + "\n" +
		"printf '%s\\n' \"$@\" > " + filepath.Join(dir, "args.txt") + "\n" +
		"env > " + filepath.Join(dir, "env.txt") + "\n" + body + "\n"
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func agentPost(t *testing.T, e *env, body string) (int, map[string]any, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.tok(Scope))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	json.Unmarshal(b, &out)
	return resp.StatusCode, out, string(b)
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const toolRequest = `{"model":"claude-cli","temperature":0.3,"messages":[
 {"role":"system","content":"You are Archimedes."},
 {"role":"user","content":"What is in a.txt?"},
 {"role":"assistant","content":"","tool_calls":[{"id":"c7","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]},
 {"role":"tool","tool_call_id":"c7","name":"read_file","content":"hello"},
 {"role":"user","content":"And b.txt?"}],
 "tools":[{"type":"function","function":{"name":"read_file","description":"Read a file.","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`

func TestAgentAnswersWithToolCalls(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "token")
	os.WriteFile(tokFile, []byte("tok-123\n"), 0o600)
	t.Setenv("MAGI_HOST_SECRET", "must-not-pass")
	cmd := fakeAgent(t, dir, `echo '{"type":"result","is_error":false,"result":"","usage":{"input_tokens":40,"output_tokens":5},"structured_output":{"content":"I will read it.","tool_calls":[{"name":"read_file","arguments_json":"{\"path\": \"b.txt\"}"}]}}'`)
	e := setup(t, 0, func(c *Config) {
		c.Agents = []Agent{{Model: "claude-cli", Kind: "claude", Command: []string{cmd, "--json-schema", "{schema_json}", "--system-prompt-file", "{system_file}"},
			EnvFiles: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": tokFile}}}
	})
	code, out, body := agentPost(t, e, toolRequest)
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	if out["model"] != "claude-cli" {
		t.Fatalf("model: %v", out["model"])
	}
	ch := out["choices"].([]any)[0].(map[string]any)
	if ch["finish_reason"] != "tool_calls" {
		t.Fatalf("finish: %v", ch["finish_reason"])
	}
	msg := ch["message"].(map[string]any)
	call := msg["tool_calls"].([]any)[0].(map[string]any)
	fn := call["function"].(map[string]any)
	if msg["content"] != "I will read it." || fn["name"] != "read_file" || fn["arguments"] != `{"path":"b.txt"}` || call["id"] == "" {
		t.Fatalf("message: %v", msg)
	}
	if u := out["usage"].(map[string]any); u["prompt_tokens"] != 40.0 || u["completion_tokens"] != 5.0 {
		t.Fatalf("usage: %v", u)
	}
	// The conversation and the tools reach the agent; the system message
	// goes to the system file, not into the text.
	stdin := read(t, filepath.Join(dir, "stdin.txt"))
	for _, want := range []string{`"name":"read_file"`, `<tool_call id="c7" name="read_file">{"path":"a.txt"}</tool_call>`,
		`<message role="tool" tool_call_id="c7" name="read_file">`, "hello", "And b.txt?"} {
		if !strings.Contains(stdin, want) {
			t.Fatalf("the prompt has no %q:\n%s", want, stdin)
		}
	}
	if strings.Contains(stdin, "You are Archimedes.") {
		t.Fatalf("the system message is in the prompt, not in its file")
	}
	args := read(t, filepath.Join(dir, "args.txt"))
	if !strings.Contains(args, `"enum":["read_file"]`) || strings.Contains(args, "{system_file}") {
		t.Fatalf("args: %s", args)
	}
	// Only the variables of the agent: the token from its file, an empty
	// home, and no variable of the host.
	envText := read(t, filepath.Join(dir, "env.txt"))
	if !strings.Contains(envText, "CLAUDE_CODE_OAUTH_TOKEN=tok-123\n") || strings.Contains(envText, "MAGI_HOST_SECRET") {
		t.Fatalf("env:\n%s", envText)
	}
	if home := os.Getenv("HOME"); home != "" && strings.Contains(envText, "HOME="+home+"\n") {
		t.Fatalf("the agent got the home directory of the host")
	}
}

func TestAgentAnswersWhileTheMachineIsBusy(t *testing.T) {
	dir := t.TempDir()
	cmd := fakeAgent(t, dir, `echo '{"is_error":false,"structured_output":{"content":"Hi."}}'`)
	e := setup(t, 0, func(c *Config) {
		c.Agents = []Agent{{Model: "claude-cli", Kind: "claude", Command: []string{cmd}}}
	})
	// The owner uses the GPU: the engine does not start.
	e.s.set(Sample{GPUUtil: 95, GPUUsedMiB: 15000, GPUTotalMiB: 16000})
	e.h.check(t.Context())
	if code, kind, _ := e.chat(t, e.tok(Scope)); code != 503 || kind != "host_busy" {
		t.Fatalf("engine while busy: %d %s", code, kind)
	}
	code, out, body := agentPost(t, e, `{"model":"claude-cli","messages":[{"role":"user","content":"Hello"}]}`)
	if code != 200 {
		t.Fatalf("agent while busy: %d %s", code, body)
	}
	ch := out["choices"].([]any)[0].(map[string]any)
	msg := ch["message"].(map[string]any)
	if msg["content"] != "Hi." || ch["finish_reason"] != "stop" || msg["tool_calls"] != nil {
		t.Fatalf("answer: %v", ch)
	}
	if e.state() != "busy" {
		t.Fatalf("the agent changed the engine: %s", e.state())
	}
	// No tools: the schema has only content.
	if args := read(t, filepath.Join(dir, "stdin.txt")); strings.Contains(args, "<tools>") {
		t.Fatalf("a request with no tools got a tool text")
	}
}

func TestAgentCodexWithTheSchemaOfTheRequest(t *testing.T) {
	dir := t.TempDir()
	// Codex writes its last message to the file after -o.
	cmd := fakeAgent(t, dir, `while [ $# -gt 0 ]; do if [ "$1" = "-o" ]; then echo '{"facts":["a"]}' > "$2"; fi; shift; done`)
	e := setup(t, 0, func(c *Config) {
		c.Agents = []Agent{{Model: "codex-cli", Kind: "codex", Command: []string{cmd, "--output-schema", "{schema}", "-o", "{out}"},
			Env: map[string]string{"CODEX_HOME": "/srv/codex"}}}
	})
	code, out, body := agentPost(t, e, `{"model":"codex-cli","messages":[{"role":"system","content":"Take notes."},{"role":"user","content":"I like tea."}],
 "response_format":{"type":"json_schema","json_schema":{"name":"answer","strict":true,"schema":{"type":"object","properties":{"facts":{"type":"array","items":{"type":"string"}}},"required":["facts"],"additionalProperties":false}}}}`)
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	msg := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != `{"facts":["a"]}` {
		t.Fatalf("content: %v", msg["content"])
	}
	// The system message is in the text when the command has no system file.
	if stdin := read(t, filepath.Join(dir, "stdin.txt")); !strings.Contains(stdin, "Take notes.") {
		t.Fatalf("prompt:\n%s", stdin)
	}
	if !strings.Contains(read(t, filepath.Join(dir, "env.txt")), "CODEX_HOME=/srv/codex\n") {
		t.Fatalf("env of codex")
	}
}

func TestAgentStream(t *testing.T) {
	dir := t.TempDir()
	cmd := fakeAgent(t, dir, `echo '{"is_error":false,"structured_output":{"content":"","tool_calls":[{"name":"read_file","arguments_json":"{}"}]}}'`)
	e := setup(t, 0, func(c *Config) {
		c.Agents = []Agent{{Model: "claude-cli", Kind: "claude", Command: []string{cmd}}}
	})
	code, _, body := agentPost(t, e, strings.Replace(toolRequest, `"temperature":0.3`, `"stream":true`, 1))
	if code != 200 || !strings.Contains(body, `"tool_calls":[{"function":{"arguments":"{}","name":"read_file"},"id":"call_0","index":0,"type":"function"}]`) ||
		!strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("stream %d:\n%s", code, body)
	}
}

func TestAgentErrors(t *testing.T) {
	dir := t.TempDir()
	unknown := fakeAgent(t, dir, `echo '{"is_error":false,"structured_output":{"content":"","tool_calls":[{"name":"rm_rf","arguments_json":"{}"}]}}'`)
	slowDir := t.TempDir()
	slow := fakeAgent(t, slowDir, `sleep 1; echo '{"is_error":false,"structured_output":{"content":"late"}}'`)
	failDir := t.TempDir()
	fail := fakeAgent(t, failDir, `echo '{"is_error":true,"result":"not signed in"}'`)
	e := setup(t, 0, func(c *Config) {
		c.Agents = []Agent{
			{Model: "unknown-tool", Kind: "claude", Command: []string{unknown}},
			{Model: "slow", Kind: "claude", Command: []string{slow}, MaxConcurrent: 1},
			{Model: "timeout", Kind: "claude", Command: []string{slow}, Timeout: Duration(200 * time.Millisecond)},
			{Model: "fail", Kind: "claude", Command: []string{fail}},
		}
	})
	if code, _, body := agentPost(t, e, strings.Replace(toolRequest, "claude-cli", "unknown-tool", 1)); code != 502 || !strings.Contains(body, "not a tool of the request") {
		t.Fatalf("unknown tool: %d %s", code, body)
	}
	if code, _, body := agentPost(t, e, `{"model":"fail","messages":[]}`); code != 502 || !strings.Contains(body, "not signed in") {
		t.Fatalf("failed agent: %d %s", code, body)
	}
	if code, _, body := agentPost(t, e, `{"model":"timeout","messages":[]}`); code != 502 || !strings.Contains(body, "no answer in") {
		t.Fatalf("timeout: %d %s", code, body)
	}
	// A second request while the one slot is in use gets host_busy, so
	// that Magi uses the next model.
	first := make(chan int)
	go func() { c, _, _ := agentPost(t, e, `{"model":"slow","messages":[]}`); first <- c }()
	time.Sleep(300 * time.Millisecond)
	code, out, _ := agentPost(t, e, `{"model":"slow","messages":[]}`)
	if errObj, _ := out["error"].(map[string]any); code != 503 || errObj["type"] != "host_busy" {
		t.Fatalf("second request: %d %v", code, out)
	}
	if c := <-first; c != 200 {
		t.Fatalf("first request: %d", c)
	}
}

func TestAgentIsInTheStatusAndNeedsNoLoad(t *testing.T) {
	e := setup(t, 0, func(c *Config) {
		c.Agents = []Agent{{Model: "claude-cli", Kind: "claude", Command: []string{"true"}}}
	})
	e.h.mu.Lock()
	st := e.h.statusLocked()
	e.h.detailLocked(&st)
	e.h.mu.Unlock()
	if fmt.Sprint(st.Models) != "[local claude-cli]" {
		t.Fatalf("models: %v", st.Models)
	}
}

func TestCheckAgents(t *testing.T) {
	engines := []Engine{{Model: "local", Models: map[string]Variant{"local-notes": {}}}}
	for _, c := range []struct {
		a    Agent
		want string
	}{
		{Agent{Model: "claude-cli", Kind: "claude", Command: []string{"claude"}}, ""},
		{Agent{Model: "local-notes", Kind: "claude", Command: []string{"claude"}}, "used two times"},
		{Agent{Model: "x", Kind: "gpt", Command: []string{"x"}}, "kind must be"},
		{Agent{Model: "x", Kind: "codex"}, "no command"},
		{Agent{Kind: "codex", Command: []string{"x"}}, "no model name"},
	} {
		err := CheckAgents(engines, []Agent{c.a})
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: %v, want %q", c.a, err, c.want)
		}
	}
}
