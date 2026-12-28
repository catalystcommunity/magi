package envd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/catalystcommunity/magi/primitives/execution/api"
)

const token = "0123456789abcdef0123456789abcdef"

func setup(t *testing.T) (*Client, string) {
	t.Helper()
	// The real path: on macOS the temp directory can be below a link
	// (/tmp is /private/tmp), and $(pwd) in a command gives the real path.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(&Server{Token: token, Dir: dir, Env: []string{"PATH=" + os.Getenv("PATH"), "BASE=1"}})
	t.Cleanup(srv.Close)
	return &Client{Base: srv.URL, Token: token}, dir
}

func code(err error) int {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return 0
}

func u64(v uint64) *uint64 { return &v }
func str(v string) *string { return &v }

func TestAuth(t *testing.T) {
	c, _ := setup(t)
	ctx := context.Background()
	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{"", "wrong", token + "x"} {
		bad := &Client{Base: c.Base, Token: tok}
		if err := bad.Ping(ctx); code(err) != http.StatusUnauthorized {
			t.Fatalf("token %q: got %v, want 401", tok, err)
		}
		if _, err := bad.Exec(ctx, api.ExecRequest{Argv: []string{"true"}}); code(err) != http.StatusUnauthorized {
			t.Fatalf("exec with token %q: got %v", tok, err)
		}
	}
	res, err := http.Get(c.Base + PathHealth)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("health: %v %v", res, err)
	}
}

func TestExec(t *testing.T) {
	c, dir := setup(t)
	ctx := context.Background()
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	stdin := []byte("from stdin")
	r, err := c.Exec(ctx, api.ExecRequest{
		Argv: []string{"sh", "-c", `echo "$BASE $EXTRA $(pwd)"; cat; echo err >&2; exit 3`},
		Cwd:  str("sub"), Env: map[string]string{"EXTRA": "x"}, Stdin: &stdin,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "1 x " + filepath.Join(dir, "sub") + "\nfrom stdin"
	if r.ExitCode != 3 || string(r.Stdout) != want || string(r.Stderr) != "err\n" || r.TimedOut || r.Truncated {
		t.Fatalf("got %+v stdout=%q", r, r.Stdout)
	}

	r, err = c.Exec(ctx, api.ExecRequest{Argv: []string{"sh", "-c", "head -c 5000 /dev/zero"}, MaxOutputBytes: u64(100)})
	if err != nil || len(r.Stdout) != 100 || !r.Truncated || r.ExitCode != 0 {
		t.Fatalf("truncate: %+v %v", r, err)
	}

	// A background child holds the pipes. The process group is killed.
	start := time.Now()
	r, err = c.Exec(ctx, api.ExecRequest{Argv: []string{"sh", "-c", "sleep 30 & echo started; sleep 30"}, TimeoutMs: u64(300)})
	if err != nil || !r.TimedOut || string(r.Stdout) != "started\n" || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout: %+v %v after %v", r, err, time.Since(start))
	}

	// The command exits, but a background child keeps the output open: the
	// exit status of the command counts, and the child is stopped.
	start = time.Now()
	r, err = c.Exec(ctx, api.ExecRequest{Argv: []string{"sh", "-c", "sleep 30 & echo left; exit 3"}})
	if err != nil || r.TimedOut || r.ExitCode != 3 || string(r.Stdout) != "left\n" || time.Since(start) > 10*time.Second {
		t.Fatalf("left child: %+v %v after %v", r, err, time.Since(start))
	}
	r, err = c.Exec(ctx, api.ExecRequest{Argv: []string{"sh", "-c", "sleep 30 & echo ok"}})
	if err != nil || r.ExitCode != 0 || !strings.Contains(string(r.Stderr), "kept the output open") {
		t.Fatalf("left child, exit 0: %+v %v", r, err)
	}

	r, err = c.Exec(ctx, api.ExecRequest{Argv: []string{"no-such-program-x"}})
	if err != nil || r.ExitCode != 127 {
		t.Fatalf("missing program: %+v %v", r, err)
	}
	for _, bad := range []api.ExecRequest{{}, {Argv: []string{""}}, {Argv: []string{"a\x00b"}}, {Argv: []string{"true"}, Env: map[string]string{"A=B": "x"}}} {
		if _, err := c.Exec(ctx, bad); code(err) != 400 {
			t.Fatalf("%+v: got %v, want 400", bad, err)
		}
	}
}

func TestFiles(t *testing.T) {
	c, dir := setup(t)
	ctx := context.Background()
	w, err := c.WriteFile(ctx, api.WriteFileRequest{Path: "a/b/c.txt", Body: []byte("hello world"), Mode: u64(0o600)})
	if err != nil || w.Size != 11 || w.Path != filepath.Join(dir, "a/b/c.txt") {
		t.Fatalf("write: %+v %v", w, err)
	}
	if st, _ := os.Stat(w.Path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	f, err := c.ReadFile(ctx, api.ReadFileRequest{Path: w.Path})
	if err != nil || string(f.Body) != "hello world" || f.Truncated || f.Size != 11 {
		t.Fatalf("read: %+v %v", f, err)
	}
	f, err = c.ReadFile(ctx, api.ReadFileRequest{Path: "a/b/c.txt", MaxBytes: u64(5)})
	if err != nil || string(f.Body) != "hello" || !f.Truncated || f.Size != 11 {
		t.Fatalf("read cut: %+v %v", f, err)
	}
	if _, err := c.ReadFile(ctx, api.ReadFileRequest{Path: "missing"}); code(err) != 404 {
		t.Fatalf("missing: %v", err)
	}
	if _, err := c.ReadFile(ctx, api.ReadFileRequest{Path: "a"}); code(err) != 400 {
		t.Fatalf("dir read: %v", err)
	}
	c.WriteFile(ctx, api.WriteFileRequest{Path: "top.txt", Body: []byte("x")})

	l, err := c.ListFiles(ctx, api.ListFilesRequest{Path: "."})
	if err != nil || len(l.Entries) != 2 || l.Truncated {
		t.Fatalf("list depth 1: %+v %v", l, err)
	}
	l, err = c.ListFiles(ctx, api.ListFilesRequest{Path: ".", Depth: u64(5)})
	var names []string
	for _, e := range l.Entries {
		names = append(names, e.Path)
	}
	if err != nil || strings.Join(names, ",") != "a,a/b,a/b/c.txt,top.txt" || l.Entries[2].Size != 11 || !l.Entries[0].Dir {
		t.Fatalf("list depth 5: %v %+v %v", names, l, err)
	}
	l, err = c.ListFiles(ctx, api.ListFilesRequest{Path: ".", Depth: u64(5), Limit: u64(2)})
	if err != nil || len(l.Entries) != 2 || !l.Truncated {
		t.Fatalf("list limit: %+v %v", l, err)
	}
	for _, p := range []string{"", "a\x00b"} {
		if _, err := c.ReadFile(ctx, api.ReadFileRequest{Path: p}); code(err) != 400 {
			t.Fatalf("path %q read: %v", p, err)
		}
		if _, err := c.WriteFile(ctx, api.WriteFileRequest{Path: p}); code(err) != 400 {
			t.Fatalf("path %q write: %v", p, err)
		}
		if _, err := c.ListFiles(ctx, api.ListFilesRequest{Path: p}); code(err) != 400 {
			t.Fatalf("path %q list: %v", p, err)
		}
	}
}

// A large file goes in parts: the first write replaces the file, and each
// write with append adds its body to the end.
func TestWriteAppend(t *testing.T) {
	c, dir := setup(t)
	ctx := context.Background()
	os.WriteFile(filepath.Join(dir, "f"), []byte("old content"), 0o644)
	w, err := c.WriteFile(ctx, api.WriteFileRequest{Path: "f", Body: []byte("hello ")})
	if err != nil || w.Size != 6 {
		t.Fatalf("first part: %+v %v", w, err)
	}
	w, err = c.WriteFile(ctx, api.WriteFileRequest{Path: "f", Body: []byte("world"), Append: ptrBool(true)})
	if err != nil || w.Size != 11 || w.Path != filepath.Join(dir, "f") {
		t.Fatalf("second part: %+v %v", w, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "hello world" {
		t.Fatalf("file %q, want the two parts", b)
	}
	// Append false replaces the file.
	if w, err := c.WriteFile(ctx, api.WriteFileRequest{Path: "f", Body: []byte("new"), Append: ptrBool(false)}); err != nil || w.Size != 3 {
		t.Fatalf("append false: %+v %v", w, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "new" {
		t.Fatalf("append false: file %q", b)
	}
	// Append makes a missing file and its directories, with the mode.
	w, err = c.WriteFile(ctx, api.WriteFileRequest{Path: "d/e/g", Body: []byte("x"), Mode: u64(0o600), Append: ptrBool(true)})
	if err != nil || w.Size != 1 {
		t.Fatalf("append to a new file: %+v %v", w, err)
	}
	if st, _ := os.Stat(w.Path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
}

func ptrBool(v bool) *bool { return &v }

// One write takes at most MaxWriteBytes; a larger one is refused with
// the size and the limit, also when a part comes with append.
func TestWriteLimit(t *testing.T) {
	c, dir := setup(t)
	ctx := context.Background()
	body := make([]byte, MaxWriteBytes)
	w, err := c.WriteFile(ctx, api.WriteFileRequest{Path: "at", Body: body})
	if err != nil || w.Size != MaxWriteBytes {
		t.Fatalf("a write of MaxWriteBytes: %+v %v", w, err)
	}
	w, err = c.WriteFile(ctx, api.WriteFileRequest{Path: "at", Body: body, Append: ptrBool(true)})
	if err != nil || w.Size != 2*MaxWriteBytes {
		t.Fatalf("a part of MaxWriteBytes with append: %+v %v", w, err)
	}

	want := "envd 413: the body of 50331649 bytes is larger than the limit of 50331648 bytes of one write; write a large file in parts with append"
	big := append(body, 'x')
	// The client refuses before it sends the body.
	if _, err := c.WriteFile(ctx, api.WriteFileRequest{Path: "over", Body: big, Append: ptrBool(true)}); err == nil || err.Error() != want {
		t.Fatalf("client: got %v\nwant %s", err, want)
	}
	// envd refuses it too, for a caller that sends it.
	for _, req := range []api.WriteFileRequest{{Path: "over", Body: big}, {Path: "over", Body: big, Append: ptrBool(true)}} {
		b, _ := json.Marshal(req)
		r, _ := http.NewRequest(http.MethodPost, c.Base+PathWrite, bytes.NewReader(b))
		r.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var e Error
		json.NewDecoder(res.Body).Decode(&e)
		res.Body.Close()
		if res.StatusCode != http.StatusRequestEntityTooLarge || e.Error() != want {
			t.Fatalf("envd, append %v: %d %v\nwant %s", req.Append != nil, res.StatusCode, e.Error(), want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "over")); !os.IsNotExist(err) {
		t.Fatalf("a refused write made the file: %v", err)
	}
}

// A request body over maxRequest gives its size and the limit, not the
// "unexpected EOF" of a cut JSON body.
func TestRequestLimit(t *testing.T) {
	srv := &Server{Token: token, Dir: t.TempDir()}
	// request is the JSON of a write of exactly n bytes.
	request := func(n int) string {
		const head, mid, tail = `{"path":"`, `","body":"`, `"}`
		b64 := (n - len(head) - len(mid) - len(tail) - 1) / 4 * 4
		path := strings.Repeat("p", n-len(head)-len(mid)-len(tail)-b64)
		return head + path + mid + strings.Repeat("A", b64) + tail
	}
	serve := func(body string) *Error {
		if len(body) == 0 {
			t.Fatal("empty request")
		}
		r := httptest.NewRequest(http.MethodPost, PathWrite, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		var e Error
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || e.Code != rec.Code {
			t.Fatalf("response %d %q: %v", rec.Code, rec.Body.String(), err)
		}
		return &e
	}
	// At the limit envd reads the whole request: the body is too large for
	// one write, and WriteFile refuses it.
	at := request(maxRequest)
	if len(at) != maxRequest {
		t.Fatalf("request of %d bytes, want %d", len(at), maxRequest)
	}
	n := (maxRequest - len(`{"path":"`) - len(`","body":"`) - len(`"}`) - 1) / 4 * 3
	if e := serve(at); e.Error() != fmt.Sprintf("envd 413: the body of %d bytes is larger than the limit of 50331648 bytes of one write; write a large file in parts with append", n) {
		t.Fatalf("at the limit: %v", e)
	}
	past := request(maxRequest + 1)
	want := "envd 413: the request body of 75497473 bytes is larger than the limit of 75497472 bytes of envd; write a large file in parts with append"
	if e := serve(past); len(past) != maxRequest+1 || e.Error() != want {
		t.Fatalf("past the limit (%d bytes): %v\nwant %s", len(past), e, want)
	}
}
