// Command speech serves SpeechService. It forwards work to HTTP speech engines.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/primitives/speech/server"
	"github.com/catalystcommunity/magi/primitives/speech/store"
)

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func main() {
	listen := flag.String("listen", env("MAGI_LISTEN", ":8080"), "listen address")
	keys := flag.String("auth-keys", env("MAGI_AUTH_KEYS", ""), "comma-separated issuer key files")
	stt := flag.String("stt-url", env("MAGI_SPEECH_STT_URL", ""), "speech-to-text engine URL")
	tts := flag.String("tts-url", env("MAGI_SPEECH_TTS_URL", ""), "text-to-speech engine URL")
	turn := flag.String("turn-url", env("MAGI_SPEECH_TURN_URL", ""), "speech detection and turn classifier engine URL (optional)")
	speaker := flag.String("speaker-url", env("MAGI_SPEECH_SPEAKER_URL", ""), "voice print and extraction engine URL (optional)")
	tokenFile := flag.String("engine-token-file", env("MAGI_SPEECH_ENGINE_TOKEN_FILE", ""), "engine bearer token file")
	dbURL := flag.String("database-url", env("MAGI_DATABASE_URL", ""), "PostgreSQL URL for the lexicon and the speaker profiles (optional)")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(*listen, *keys, *stt, *tts, *turn, *speaker, *tokenFile, *dbURL, log); err != nil {
		log.Error("speech", "err", err)
		os.Exit(1)
	}
}

func run(listen, keys, stt, tts, turn, speaker, tokenFile, dbURL string, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if keys == "" || stt == "" || tts == "" || tokenFile == "" {
		return errors.New("MAGI_AUTH_KEYS, MAGI_SPEECH_STT_URL, MAGI_SPEECH_TTS_URL, and MAGI_SPEECH_ENGINE_TOKEN_FILE are required")
	}
	v, err := authn.LoadVerifier(strings.Split(keys, ",")...)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(string(b))
	engine := func(url string) *server.Engine {
		e := server.NewEngine(url, token)
		e.Log = log
		return e
	}
	svc := &server.Service{STT: engine(stt), TTS: engine(tts), Log: log}
	if turn != "" {
		svc.Turn = engine(turn)
	}
	if speaker != "" {
		svc.Speaker = engine(speaker)
	}
	if dbURL != "" {
		db, err := store.Open(ctx, dbURL)
		if err != nil {
			return err
		}
		defer db.Close()
		svc.Lexicon, svc.Profiles = db, db
	} else {
		log.Warn("no MAGI_DATABASE_URL: the lexicon is empty and cannot change, and there are no speaker profiles")
	}
	s := &rpc.Server{Verifier: v, MaxBody: server.MaxRequest, Log: log}
	server.Register(s, svc)
	log.Info("speech listening", "addr", listen, "stt", stt, "tts", tts, "turn", turn, "speaker", speaker)
	return rpc.ListenAndServe(ctx, listen, rpc.Mux(s, func() error { return svc.Ready(ctx) }))
}
