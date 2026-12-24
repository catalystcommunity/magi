package server

import (
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/speech/api"
)

const engineToken = "test-engine-token-0123456789abcdef"

// fakeEngine serves the engine protocol of engine/server.py.
func fakeEngine(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+engineToken {
				w.WriteHeader(401)
				w.Write([]byte(`{"error":"bearer token required"}`))
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"engine":"fake"}`))
	})
	mux.HandleFunc("GET /voices", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"voices":[{"id":"af_heart","name":"Heart","language":"en-US","description":"female"},
			{"id":"bm_george","name":"George","language":"en-GB","description":"male"}]}`))
	}))
	mux.HandleFunc("POST /transcribe", auth(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch string(b) {
		case "bad":
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"audio could not be decoded"}`))
		case "crash":
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"inference failed"}`))
		default:
			json.NewEncoder(w).Encode(map[string]any{"text": "heard " + r.Header.Get("Content-Type"),
				"engine": "fake-stt", "audio_ms": len(b), "elapsed_ms": 7})
		}
	}))
	mux.HandleFunc("POST /synthesize", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Text, Voice string
			Speed       float64
			Timings     bool
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.Voice == "" {
			in.Voice = "af_heart"
		}
		if in.Timings { // each word 100 ms
			var words [][]any
			for i, f := range strings.Fields(in.Text) {
				words = append(words, []any{f, i * 100, i*100 + 90})
			}
			json.NewEncoder(w).Encode(map[string]any{"audio": []byte("RIFF" + in.Text), "media_type": "audio/wav", "words": words,
				"audio_ms": len(words) * 100, "elapsed_ms": 5, "voice": in.Voice, "engine": "fake-tts"})
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("X-Audio-Ms", "1500")
		w.Header().Set("X-Elapsed-Ms", "120")
		w.Header().Set("X-Voice", in.Voice)
		w.Header().Set("X-Engine", "fake-tts")
		w.Write([]byte("RIFF" + in.Text))
	}))
	mux.HandleFunc("POST /vad", auth(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if string(b) == "noise" {
			w.Write([]byte(`{"speech_ms":0,"audio_ms":900,"segments":[],"engine":"fake-turn","elapsed_ms":3}`))
			return
		}
		w.Write([]byte(`{"speech_ms":640,"audio_ms":900,"segments":[[96,736]],"engine":"fake-turn","elapsed_ms":3}`))
	}))
	mux.HandleFunc("POST /turn", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Items []struct{ Context, Text string }
		}
		json.NewDecoder(r.Body).Decode(&in)
		var res []map[string]float64
		for _, it := range in.Items {
			if strings.HasPrefix(it.Text, "wait") {
				res = append(res, map[string]float64{"ack": 0.01, "turn": 0.98, "unclear": 0.01})
			} else {
				res = append(res, map[string]float64{"ack": 0.97, "turn": 0.02, "unclear": 0.01})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"results": res, "engine": "fake-turn", "elapsed_ms": 2})
	}))
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func TestTurn(t *testing.T) {
	eng := fakeEngine(t)
	ctx := context.Background()
	c := harness(t, &Service{STT: NewEngine(eng.URL, engineToken), TTS: NewEngine(eng.URL, engineToken), Turn: NewEngine(eng.URL, engineToken)})
	d, err := c.DetectSpeech(ctx, api.DetectSpeechRequest{Audio: []byte("RIFF")})
	if err != nil || d.SpeechMs != 640 || len(d.Segments) != 1 || d.Segments[0].EndMs != 736 || d.Engine != "fake-turn" {
		t.Fatalf("detect speech = %+v, %v", d, err)
	}
	d, err = c.DetectSpeech(ctx, api.DetectSpeechRequest{Audio: []byte("noise"), MediaType: ptr("audio/webm")})
	if err != nil || d.SpeechMs != 0 || d.Segments == nil || len(d.Segments) != 0 {
		t.Fatalf("detect noise = %+v, %v", d, err)
	}
	r, err := c.ClassifyTurn(ctx, api.ClassifyTurnRequest{Items: []api.TurnText{
		{Context: "the oven should be at three fifty", Text: "mm hmm"}, {Context: "", Text: "wait what"}}})
	if err != nil || len(r.Results) != 2 || r.Results[0].Ack < 0.9 || r.Results[1].Turn < 0.9 {
		t.Fatalf("classify turn = %+v, %v", r, err)
	}
	for name, req := range map[string]api.ClassifyTurnRequest{
		"no items":   {},
		"empty text": {Items: []api.TurnText{{Context: "x", Text: " "}}},
		"long":       {Items: []api.TurnText{{Text: strings.Repeat("a", MaxTurnText+1)}}},
	} {
		if _, err := c.ClassifyTurn(ctx, req); rpc.CodeOf(err) != 400 {
			t.Errorf("%s: err = %v, want 400", name, err)
		}
	}
	if _, err := c.DetectSpeech(ctx, api.DetectSpeechRequest{Audio: []byte("x"), MediaType: ptr("text/plain")}); rpc.CodeOf(err) != 400 {
		t.Errorf("text media type: %v", err)
	}
	// Without the engine, the operations are unavailable.
	c = harness(t, &Service{STT: NewEngine(eng.URL, engineToken), TTS: NewEngine(eng.URL, engineToken)})
	if _, err := c.ClassifyTurn(ctx, api.ClassifyTurnRequest{Items: []api.TurnText{{Text: "okay"}}}); rpc.CodeOf(err) != 503 {
		t.Errorf("no turn engine: %v", err)
	}
}

// harness starts SpeechService behind the real rpc server and returns a
// generated client with a valid user token.
func harness(t *testing.T, svc *Service) *api.SpeechClient {
	t.Helper()
	iss := authntest.New(t)
	ver := iss.Verifier(t)
	tok, err := iss.Issue(authn.Principal{Subject: "user:ada@example.local", Kind: authn.KindUser}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s := &rpc.Server{Verifier: ver, MaxBody: MaxRequest}
	Register(s, svc)
	hs := httptest.NewServer(rpc.Mux(s, func() error { return svc.Ready(context.Background()) }))
	t.Cleanup(hs.Close)
	return api.NewSpeechClient(rpc.NewClient(hs.URL, rpc.StaticToken(tok)))
}

func ptr[T any](v T) *T { return &v }

func TestOperations(t *testing.T) {
	eng := fakeEngine(t)
	svc := &Service{STT: NewEngine(eng.URL, engineToken), TTS: NewEngine(eng.URL, engineToken)}
	c := harness(t, svc)
	ctx := context.Background()

	tr, err := c.Transcribe(ctx, api.TranscribeRequest{Audio: []byte("abc"), MediaType: "audio/webm;codecs=opus"})
	if err != nil || tr.Text != "heard audio/webm;codecs=opus" || tr.Engine != "fake-stt" || tr.AudioMs != 3 || tr.ElapsedMs != 7 {
		t.Fatalf("transcribe = %+v, %v", tr, err)
	}
	a, err := c.Synthesize(ctx, api.SynthesizeRequest{Text: " hi ", Voice: ptr("bm_george"), Speed: ptr(1.2)})
	if err != nil || string(a.Body) != "RIFFhi" || a.MediaType != "audio/wav" || a.Voice != "bm_george" ||
		a.Engine != "fake-tts" || a.AudioMs != 1500 || a.ElapsedMs != 120 {
		t.Fatalf("synthesize = %+v, %v", a, err)
	}
	// With timings, the word places are in the request text, not in the
	// spoken text ("4-6" is "4 to 6").
	a, err = c.Synthesize(ctx, api.SynthesizeRequest{Text: "Wait 4-6 **minutes**.", Timings: ptr(true)})
	if err != nil || a.Spoken != "Wait 4 to 6 minutes." || string(a.Body) != "RIFFWait 4 to 6 minutes." || len(a.Words) != 5 ||
		a.Words[4].Word != "minutes." || a.Words[4].Start != 11 || a.Words[4].End != 18 || a.Words[4].StartMs != 400 || a.Words[3].Start != 7 {
		t.Fatalf("synthesize with timings = %+v, %v", a, err)
	}
	v, err := c.ListVoices(ctx, api.ListVoicesRequest{})
	if err != nil || len(v.Voices) != 2 || v.Voices[0].Id != "af_heart" || *v.Voices[1].Description != "male" {
		t.Fatalf("list voices = %+v, %v", v, err)
	}
	v, err = c.ListVoices(ctx, api.ListVoicesRequest{Language: ptr("en-gb")})
	if err != nil || len(v.Voices) != 1 || v.Voices[0].Id != "bm_george" {
		t.Fatalf("list en-gb = %+v, %v", v, err)
	}
	v, _ = c.ListVoices(ctx, api.ListVoicesRequest{Language: ptr("en")})
	if len(v.Voices) != 2 {
		t.Fatalf("list en = %d voices", len(v.Voices))
	}
	if err := svc.Ready(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestErrors(t *testing.T) {
	eng := fakeEngine(t)
	ctx := context.Background()
	c := harness(t, &Service{STT: NewEngine(eng.URL, engineToken), TTS: NewEngine(eng.URL, engineToken)})
	cases := []struct {
		name string
		call func() error
		code int
	}{
		{"no audio", func() error { _, err := c.Transcribe(ctx, api.TranscribeRequest{MediaType: "audio/wav"}); return err }, 400},
		{"big audio", func() error {
			_, err := c.Transcribe(ctx, api.TranscribeRequest{Audio: make([]byte, MaxAudio+1), MediaType: "audio/wav"})
			return err
		}, 400},
		{"not audio", func() error {
			_, err := c.Transcribe(ctx, api.TranscribeRequest{Audio: []byte("x"), MediaType: "text/plain"})
			return err
		}, 400},
		{"undecodable", func() error {
			_, err := c.Transcribe(ctx, api.TranscribeRequest{Audio: []byte("bad"), MediaType: "audio/wav"})
			return err
		}, 400},
		{"engine crash", func() error {
			_, err := c.Transcribe(ctx, api.TranscribeRequest{Audio: []byte("crash"), MediaType: "audio/wav"})
			return err
		}, 503},
		{"empty text", func() error { _, err := c.Synthesize(ctx, api.SynthesizeRequest{Text: "  "}); return err }, 400},
		{"long text", func() error {
			_, err := c.Synthesize(ctx, api.SynthesizeRequest{Text: strings.Repeat("é", MaxText+1)})
			return err
		}, 400},
		{"format", func() error {
			_, err := c.Synthesize(ctx, api.SynthesizeRequest{Text: "a", Format: ptr("mp3")})
			return err
		}, 400},
		{"speed", func() error {
			_, err := c.Synthesize(ctx, api.SynthesizeRequest{Text: "a", Speed: ptr(5.0)})
			return err
		}, 400},
	}
	for _, tc := range cases {
		if code := rpc.CodeOf(tc.call()); code != tc.code {
			t.Errorf("%s: code %d, want %d", tc.name, code, tc.code)
		}
	}
	if _, err := c.Synthesize(ctx, api.SynthesizeRequest{Text: strings.Repeat("é", MaxText)}); err != nil {
		t.Errorf("text at limit: %v", err)
	}
}

func TestEngineDown(t *testing.T) {
	eng := fakeEngine(t)
	url := eng.URL
	eng.Close()
	svc := &Service{STT: NewEngine(url, engineToken), TTS: NewEngine(url, engineToken)}
	c := harness(t, svc)
	ctx := context.Background()
	_, err := c.Synthesize(ctx, api.SynthesizeRequest{Text: "hello"})
	if rpc.CodeOf(err) != 503 || !strings.Contains(err.Error(), "speech engine /synthesize is not reachable") {
		t.Fatalf("synthesize with engine down: %v", err)
	}
	if _, err := c.ListVoices(ctx, api.ListVoicesRequest{}); rpc.CodeOf(err) != 503 {
		t.Fatalf("list voices with engine down: %v", err)
	}
	if svc.Ready(ctx) == nil {
		t.Fatal("ready with engine down")
	}
	// A wrong engine token is an engine failure, not a caller error.
	eng2 := fakeEngine(t)
	c = harness(t, &Service{STT: NewEngine(eng2.URL, "wrong"), TTS: NewEngine(eng2.URL, "wrong")})
	if _, err := c.ListVoices(ctx, api.ListVoicesRequest{}); rpc.CodeOf(err) != 503 {
		t.Fatalf("wrong engine token: %v", err)
	}
	// Unconfigured engines are unavailable.
	c = harness(t, &Service{})
	if _, err := c.Synthesize(ctx, api.SynthesizeRequest{Text: "x"}); rpc.CodeOf(err) != 503 {
		t.Fatalf("unconfigured: %v", err)
	}
}

func TestNeedsToken(t *testing.T) {
	eng := fakeEngine(t)
	svc := &Service{STT: NewEngine(eng.URL, engineToken), TTS: NewEngine(eng.URL, engineToken)}
	s := &rpc.Server{Verifier: authntest.New(t).Verifier(t)}
	Register(s, svc)
	hs := httptest.NewServer(rpc.Mux(s, nil))
	defer hs.Close()
	_, err := api.NewSpeechClient(rpc.NewClient(hs.URL, nil)).ListVoices(context.Background(), api.ListVoicesRequest{})
	if rpc.CodeOf(err) != 401 {
		t.Fatalf("anonymous call: %v", err)
	}
	// A magi1 token gets 401: the format is removed.
	_, err = api.NewSpeechClient(rpc.NewClient(hs.URL, rpc.StaticToken(authntest.Magi1("user:ada@example.local", "speech:read")))).ListVoices(context.Background(), api.ListVoicesRequest{})
	if rpc.CodeOf(err) != 401 {
		t.Fatalf("magi1 token: %v", err)
	}
}

// linkchainIssuer is a fake linkchain issuer: an ML-DSA-44 key and its
// JWKS on an HTTP server, in the form of linkchain (the kid is the RFC 7638
// thumbprint). sign gives an at+jwt token for the audience magi.
func linkchainIssuer(t *testing.T) (jwksURL string, sign func(key *mldsa.PrivateKey, sub, scope string) string) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	pub := enc(key.PublicKey().Bytes())
	sum := sha256.Sum256([]byte(`{"alg":"ML-DSA-44","kty":"AKP","pub":"` + pub + `"}`))
	kid := enc(sum[:])
	jwks := `{"keys":[{"kty":"AKP","alg":"ML-DSA-44","use":"sig","kid":"` + kid + `","pub":"` + pub + `"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(jwks)) }))
	t.Cleanup(srv.Close)
	return srv.URL + "/jwks/magi.json", func(k *mldsa.PrivateKey, sub, scope string) string {
		if k == nil {
			k = key
		}
		claims, _ := json.Marshal(map[string]any{"iss": "https://linkchain.example.local", "aud": "magi", "sub": sub,
			"scope": scope, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()})
		signed := enc([]byte(`{"alg":"ML-DSA-44","kid":"`+kid+`","typ":"at+jwt"}`)) + "." + enc(claims)
		sig, err := k.Sign(nil, []byte(signed), nil)
		if err != nil {
			t.Fatal(err)
		}
		return signed + "." + enc(sig)
	}
}

// A linkchain token authenticates a call through the real transport, its
// scopes decide, and a linkchain token of another key gives 401.
func TestLinkchainToken(t *testing.T) {
	eng := fakeEngine(t)
	svc := &Service{STT: NewEngine(eng.URL, engineToken), TTS: NewEngine(eng.URL, engineToken)}
	jwksURL, sign := linkchainIssuer(t)
	lc, err := authn.NewLinkchain("https://linkchain.example.local", jwksURL)
	if err != nil {
		t.Fatal(err)
	}
	s := &rpc.Server{Verifier: &authn.Verifier{Linkchain: lc}}
	Register(s, svc)
	hs := httptest.NewServer(rpc.Mux(s, nil))
	defer hs.Close()
	ctx := context.Background()
	client := func(tok string) *api.SpeechClient {
		return api.NewSpeechClient(rpc.NewClient(hs.URL, rpc.StaticToken(tok)))
	}
	v, err := client(sign(nil, "runner:box", "speech:read")).ListVoices(ctx, api.ListVoicesRequest{})
	if err != nil || len(v.Voices) != 2 {
		t.Fatalf("linkchain token: %+v %v", v, err)
	}
	// A lexicon change needs the scope speech:lexicon. With the scope, the
	// call passes the scope check and stops at the missing database.
	del := api.DeleteLexiconEntryRequest{Written: "Magi"}
	if _, err := client(sign(nil, "user:alice@example.local", "speech:read")).DeleteLexiconEntry(ctx, del); rpc.CodeOf(err) != 403 {
		t.Fatalf("lexicon change without the scope: %v", err)
	}
	if _, err := client(sign(nil, "user:alice@example.local", ScopeLexicon)).DeleteLexiconEntry(ctx, del); rpc.CodeOf(err) != 503 {
		t.Fatalf("lexicon change with the scope: %v", err)
	}
	other, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client(sign(other, "runner:box", "speech:read")).ListVoices(ctx, api.ListVoicesRequest{})
	if rpc.CodeOf(err) != 401 {
		t.Fatalf("token of another key: %v", err)
	}
}

// upstreamAddr is a private address in the error of an outside system: an
// answer must not have it, and the log must have it.
const upstreamAddr = "db.example.local:5432"

var errUpstream = errors.New("dial tcp " + upstreamAddr + ": connect: connection refused")

// syncBuffer is the log of a service; the rpc server writes from other
// goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

// hiddenUpstream checks that err is a 503 with the message want and
// without the upstream address, and that logs has the address.
func hiddenUpstream(t *testing.T, what string, err error, want string, logs *syncBuffer) {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) || e.Code != 503 || e.Message != want {
		t.Fatalf("%s: got %v, want 503 %q", what, err, want)
	}
	if !strings.Contains(logs.String(), upstreamAddr) {
		t.Fatalf("%s: the log does not have the upstream error:\n%s", what, logs.String())
	}
	logs.reset()
}

type failTransport struct{}

func (failTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, errUpstream }

// brokenStore is a lexicon and a profile store whose database fails.
type brokenStore struct{}

func (brokenStore) List(context.Context) ([]api.LexiconEntry, error) { return nil, errUpstream }
func (brokenStore) Put(context.Context, api.LexiconEntry) error      { return errUpstream }
func (brokenStore) Delete(context.Context, string) (bool, error)     { return false, errUpstream }
func (brokenStore) Profile(context.Context, string, string) (api.SpeakerProfile, error) {
	return api.SpeakerProfile{}, errUpstream
}
func (brokenStore) PutProfile(context.Context, api.SpeakerProfile, []byte, string) (api.SpeakerProfile, error) {
	return api.SpeakerProfile{}, errUpstream
}
func (brokenStore) Sample(context.Context, string, string) ([]byte, string, error) {
	return nil, "", errUpstream
}
func (brokenStore) DeleteProfiles(context.Context, string, string) (uint64, error) {
	return 0, errUpstream
}

// The error of an engine or of a database goes to the log, not into the
// answer.
func TestUpstreamErrorsStayInTheLog(t *testing.T) {
	ctx := context.Background()
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))

	// The engine cannot be reached.
	down := NewEngine("http://"+upstreamAddr, engineToken)
	down.HTTP.Transport, down.Log = failTransport{}, log
	c := harness(t, &Service{STT: down, TTS: down, Log: log})
	_, err := c.Synthesize(ctx, api.SynthesizeRequest{Text: "hello"})
	hiddenUpstream(t, "engine down", err, "speech engine /synthesize is not reachable", logs)

	// The engine fails with its own text, or gives a reply that is not JSON.
	mux := http.NewServeMux()
	mux.HandleFunc("POST /synthesize", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`{"error":"cannot open /models/kokoro on ` + upstreamAddr + `"}`))
	})
	mux.HandleFunc("GET /voices", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("proxy " + upstreamAddr + " says hello"))
	})
	eng := httptest.NewServer(mux)
	t.Cleanup(eng.Close)
	bad := NewEngine(eng.URL, engineToken)
	bad.Log = log
	c = harness(t, &Service{STT: bad, TTS: bad, Log: log})
	_, err = c.Synthesize(ctx, api.SynthesizeRequest{Text: "hello"})
	hiddenUpstream(t, "engine error", err, "speech engine /synthesize failed (500)", logs)
	_, err = c.ListVoices(ctx, api.ListVoicesRequest{})
	var e *rpc.Error
	if !errors.As(err, &e) || e.Code != 503 || e.Message != "speech engine /voices gave a bad reply" {
		t.Fatalf("bad reply: got %v, want 503 speech engine /voices gave a bad reply", err)
	}

	// The database of the lexicon and of the speaker profiles fails.
	c = harness(t, &Service{Lexicon: brokenStore{}, Profiles: brokenStore{}, Log: log})
	_, err = c.ListLexicon(ctx, api.ListLexiconRequest{})
	hiddenUpstream(t, "list lexicon", err, "the lexicon database did not answer", logs)
	_, err = c.GetSpeakerProfile(ctx, api.GetSpeakerProfileRequest{Model: SpeakerModel})
	hiddenUpstream(t, "get speaker profile", err, "the speaker profile database did not answer", logs)
	_, err = c.DeleteSpeakerProfile(ctx, api.DeleteSpeakerProfileRequest{})
	hiddenUpstream(t, "delete speaker profile", err, "the speaker profile database did not answer", logs)
	_, err = c.VerifySpeaker(ctx, api.VerifySpeakerRequest{Model: SpeakerModel, Audio: testWav(1000)})
	hiddenUpstream(t, "verify speaker", err, "the speaker profile database did not answer", logs)
}
