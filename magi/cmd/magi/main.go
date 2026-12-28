// Command magi is a command-line client of the Magi API.
package main

import (
	"bufio"
	"context"
	"crypto/mlkem"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	linkchainapi "github.com/catalystcommunity/linkchain/api"
	"github.com/catalystcommunity/linkchain/tokensource"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	identityapi "github.com/catalystcommunity/magi/primitives/identity/api"
	"golang.org/x/term"
)

var usage = `usage: magi [--server URL] <command> [args]

  login [--remote] [USER@DOMAIN]
                             sign in through linkchain with LinkKeys in a
                             browser on any device, then paste the code it
                             shows (USER@DOMAIN is optional: linkchain asks
                             for it)
                             --remote: do not open a browser on this machine
  whoami                     show the signed-in identity
  chat [-persona P]          talk interactively (text). There are no chats:
                             each person has one stream with each persona
                             (default persona:magi)
  say [-persona P] [-audio F] [-speak] [-wake] [TEXT]
                             send one message and wait for the reply; -wake:
                             only when it starts with a persona name
                             ("Computer, ...")
  read [-persona P] [-n N] [-follow]   print the newest N messages (default 20)
  search TEXT                find messages that you can read
  pages                      list the pages that personas made for you (title,
                             persona, date, and the link that opens one)
  pages show ID              print the text of one page
  trace ID [-forward] [-depth N]   follow the links of a message
  links ID [-all]            show the links of a message (audit)
  link ID KIND TARGET [-replaces L] [-m NOTE]
                             add a link from message ID to message TARGET
                             (or KIND:REF, for example workflow-run:run_x)
  unlink LINK [-m NOTE]      retract a link
  visibility ID private|shared [-m NOTE]   correct who can read a message
  reviews                    list the questions of the librarian
  answer REVIEW ANSWER [-m NOTE]   answer one (a choice, a link kind, or dismiss)
  personas                   list personas
  persona ID NAME never|private|public [MEMBER...]   operator: make or change a persona
  persona-model PERSONA [MODEL] [-thinking LEVEL] [-all] [-clear]
                             the model of the turns of a persona for you: a
                             model of the catalog, and a thinking level (low,
                             medium, high). No MODEL: show the choice and the
                             models that you can choose. -all: for all users
                             (an admin). -clear: remove the choice
  tasks                      list tasks
  connect calendar|longhouse      get a link that lets Magi act for you there
  import-history [-persona P] [-from N] FILE   import your earlier messages with their times
  activity [-persona P]           what Magi does now for you (a reply in progress)
  connections                     list your connections; disconnect SYSTEM forgets one
  todos [-all] [-plan P] [-json]  list your to-dos and reminders (-all: also the
                             ones that ended in the last 7 days)
  todo ID done|skip|cancel   finish a to-do or cancel a reminder
  task ID                    show one task
  diff ID                    show the change of a task
  output ID check|transcript   show the last check output or apprentice record
  terminal ID                open a shell in the sandbox of a running task
                             (exit the shell to end it)
  decide ID OUTCOME [-m TEXT]   approve, revise, or reject a waiting task
  cancel ID [-m TEXT] [-yes]  stop a task; asks first when the step is risky
  retry-release ID           operator: start the release of a task again after a
                             failed release, from its kept commit (branch
                             magi/ID); a moved default branch goes to the merge
  start [-repo R] [-title T] [-runner N] [-model M] [-base C] [-gate G] INSTRUCTIONS
                             start a code change directly; -model is a JSON
                             object for the apprentice, for example
                             {"name": "glm-5.3-coder"} (an operator);
                             -base C starts the change at commit C of the
                             default branch: an eval run, which ends at
                             review and never merges (an operator)
  study REPO [-readers a,b,...]   operator: an apprentice reads the repository,
                             and Magi keeps what it learned in the knowledge
                             graph; prints the task id. -readers: the subjects
                             and groups that can read the records (default: you)
  learn -file F [-title T] [-readers a,b,...] [-source S] [-no-wait]
                             operator: Magi keeps what it learned from the
                             Markdown document F in the knowledge graph. The
                             title is the first heading or the file name; the
                             source (default: the file name) tells a later
                             import of the same document. The command waits
                             for the end of the import; -no-wait prints its id
  learn -dir D [-readers a,b,...] [-no-wait]   operator: learn each .md file
                             of D, one line for each file (the records or the
                             error)
  know [-past] [TEXT]        search your knowledge (-past: also facts that ended)
  remember SUBJECT RELATION [OBJECT] [-value V] [-subject-kind K] [-object-kind K] [-also]
                             record a fact; SUBJECT "me" is you, for example
                             remember me dentist "Dr. Rivera" -object-kind person
  fix ID VALUE [-field F] [-m REASON]      the record was wrong: change it in place
  update ID VALUE [-field F] [-m REASON]   the fact was true and changed: end it
                             and record the new value
  retract ID [-m REASON] [-erase]   the record was never true, or forget it
                             (-erase: keep no copy in the history)
  merge KEEP MERGE [-m REASON]   two entities are the same thing: move the
                             facts of MERGE to KEEP (unmerge CHANGE reverts it)
  undo CHANGE [-m REASON]    take back a change of your knowledge: the record
                             gets its state from before it (history gives
                             the CHANGE ids)
  history [ID] [-days N] [-n N]   the changes of a record; no ID: the changes
                             of all your records, newest first (-days: of
                             the last N days; -n: at most N, default 100)
  audio DIGEST -o FILE       save the audio of a message
  voices                     list voices
  words                      list the household lexicon (how Magi says and
                             hears words)
  word WRITTEN [-say S] [-ipa P] [-heard A,B] [-m NOTE]
                             lexicon editor: add or change a word. -say is
                             the text to say, -ipa misaki phonemes, -heard
                             forms that speech to text writes for the word
  unword WRITTEN             lexicon editor: remove a word
  speak TEXT [-voice V] [-o FILE]   show the spoken text; -o saves the audio
  egress-reviews [-state open|decided]
                             admin: requests that the egress proxy blocked for review
  egress-review ID allow-host|allow-path|allow-layer4|block|dismiss [-m NOTE]
                             admin: decide a review; the decision is a rule for
                             the next requests (dismiss: no rule); a new decision
                             of a decided review replaces its rule
  admin hosts [-json]        admin: the inference hosts with their GPUs,
                             engines, and model files, then the models
  admin models [-json]       admin: each model of the inference hosts with the
                             hosts that have it loaded or can load it
  admin model-file FILE [-name NAME]
                             operator: put a model file in the artifacts in
                             parts; prints the file of an inference host load
  admin reset-need MODEL     operator: remove the GPU memory need that the model
                             catalog learned for MODEL (a wrong measure); a
                             gpu_used measure sets it again only from an
                             engine that starts after the reset
  usage [-days N]            count Magi replies by model (default 7 days)
  runners                    list connected runners and the runner release
  lessons [-status S]        operator: list the review lessons (proposed, approved,
                             rejected); a code change gets only approved lessons
  lesson propose -title T -area A -source S -text TEXT
                             operator: propose a lesson for the knowledge graph
  lesson approve|reject ID... [-title T] [-area A] [-text TEXT]
                             admin: decide proposed lessons; the flags change
                             a lesson before the decision (-title and -text
                             with one id)
  runner-release VERSION DIR   operator: upload DIR/magi-runner-<os>-<arch>.tar.gz
                             (from go run ./cmd/runner-package) and make VERSION
                             the release; runners update when idle
  app-release CODE NAME APK [TASK]  operator: publish an Android app build (TASK: the task that made it)
` + attentionUsage[1:] + `

The server comes from --server, MAGI_SERVER, or the login profile.
MAGI_TOKEN_FILE selects a file with a linkchain access token of the
audience magi instead of the login profile. The token expires soon: use
it for a short run. A magi1 token does not work: sign in again.
With the linkchain sign-in, the profile keeps the credential of linkchain,
and each run exchanges it for a token when the token is at 2/3 of its life.
A run also renews the credential when its last renewal is more than 10
minutes ago, so the sign-in lasts while you use it (30 days at most).
A profile can also hold a service credential that an admin minted; the CLI
does not renew it.`

type profile struct {
	Server  string `json:"server"`
	Token   string `json:"token"`
	Subject string `json:"subject"`
	// With the linkchain sign-in: the credential (a token of the audience
	// linkchain that lives as long as the session), the linkchain that
	// gave it, and the time to get a new Token by exchange (2/3 of its
	// life). CredentialRenewedMs is the time of the last renewal of the
	// credential: a renewal moves the end of the session. A service
	// credential (a subject "service:...") that an admin minted does not
	// renew.
	Credential          string `json:"credential,omitempty"`
	LinkchainURL        string `json:"linkchain_url,omitempty"`
	TokenDueMs          int64  `json:"token_due_ms,omitempty"`
	CredentialRenewedMs int64  `json:"credential_renewed_ms,omitempty"`
}

func profilePath() string {
	dir, _ := os.UserConfigDir()
	return filepath.Join(dir, "magi", "cli.json")
}

func loadProfile() profile {
	var p profile
	if b, err := os.ReadFile(profilePath()); err == nil {
		json.Unmarshal(b, &p)
	}
	if f := os.Getenv("MAGI_TOKEN_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			p.Token = strings.TrimSpace(string(b))
		}
	}
	return p
}

func main() {
	server := flag.String("server", os.Getenv("MAGI_SERVER"), "Magi base URL")
	flag.Usage = func() { fmt.Fprintln(os.Stderr, usage) }
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	p := loadProfile()
	if *server != "" {
		p.Server = *server
	}
	if p.Server == "" {
		fmt.Fprintln(os.Stderr, "magi: no server; use --server or MAGI_SERVER")
		os.Exit(2)
	}
	c, err := newCLI(p, flag.Arg(0))
	if err == nil {
		err = c.run(flag.Arg(0), flag.Args()[1:])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "magi:", err)
		os.Exit(1)
	}
}

// newCLI gives the CLI of the profile p for the command cmd. With a
// linkchain credential in the profile, it first gets a token of the
// audience magi by exchange, when the token of the profile is at 2/3 of
// its life. MAGI_TOKEN_FILE gives the token itself: a linkchain access
// token. A magi1 token is an error before the first call, because each
// service refuses it with 401.
func newCLI(p profile, cmd string) (*cli, error) {
	if strings.HasPrefix(p.Token, "magi1.") && cmd != "login" {
		return nil, errors.New("the token is a magi1 token, and magi1 tokens are removed: run magi login, or put a linkchain access token in MAGI_TOKEN_FILE")
	}
	c := &cli{p: p, ctx: context.Background()}
	t := rpc.NewClient(p.Server, func() string { return c.p.Token })
	c.magi, c.id = magiapi.NewMagiClient(t), identityapi.NewIdentityClient(t)
	if p.Credential != "" && os.Getenv("MAGI_TOKEN_FILE") == "" && cmd != "login" {
		if err := c.freshToken(time.Now()); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// credentialType is subject_token_type of an exchange of a credential.
const credentialType = "urn:linkchain:token-type:credential"

// freshToken gets a new token of the audience magi for the credential of
// the profile when the token is at 2/3 of its life, and keeps it in the
// profile. When the last renewal of the credential is more than 10 minutes
// ago, it first renews the credential (an exchange for the audience
// linkchain). It never renews a service credential, and warns when the
// service credential expires in less than 14 days. When linkchain cannot be
// reached, the old credential and the old token stay in use.
func (c *cli) freshToken(now time.Time) error {
	// linkchain refuses the renewal of a service credential: an admin mints
	// a new one. The credential has no claim of its class. Mint gives the
	// class service to each subject "service:...", so the subject tells it.
	sub, exp := credentialClaims(c.p.Credential)
	service := strings.HasPrefix(sub, "service:")
	if service && exp.Sub(now) < 14*24*time.Hour {
		fmt.Fprintf(os.Stderr, "magi: the service credential of %s expires on %s; an admin must mint a new one\n", sub, exp.Format(time.DateOnly))
	}
	// The session of linkchain ends after 24 hours with no renewal. The web
	// client renews at the same interval.
	renew := !service && now.Sub(time.UnixMilli(c.p.CredentialRenewedMs)) > 10*time.Minute
	if !renew && c.p.Token != "" && now.UnixMilli() < c.p.TokenDueMs {
		return nil
	}
	lc := linkchainapi.NewTokenClient(rpc.NewClient(c.p.LinkchainURL, nil))
	changed := false
	if renew {
		r, err := lc.Exchange(c.ctx, linkchainapi.ExchangeRequest{SubjectToken: c.p.Credential, SubjectTokenType: credentialType, Audience: "linkchain"})
		if code := rpc.CodeOf(err); code >= 400 && code < 500 {
			return fmt.Errorf("linkchain refused the sign-in (%s); sign in again with magi login", rpcMessage(err))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "magi: no renewal of the sign-in at linkchain, the old credential stays in use:", err)
		} else {
			c.p.Credential, c.p.CredentialRenewedMs, changed = r.Token, now.UnixMilli(), true
		}
	}
	if c.p.Token == "" || now.UnixMilli() >= c.p.TokenDueMs {
		r, err := lc.Exchange(c.ctx, linkchainapi.ExchangeRequest{SubjectToken: c.p.Credential, SubjectTokenType: credentialType, Audience: "magi"})
		if code := rpc.CodeOf(err); code >= 400 && code < 500 {
			return fmt.Errorf("linkchain refused the sign-in (%s); sign in again with magi login", rpcMessage(err))
		}
		switch {
		case err != nil && c.p.Token == "":
			return fmt.Errorf("no token from linkchain: %w", err)
		case err != nil:
			fmt.Fprintln(os.Stderr, "magi: no new token from linkchain, the old token stays in use:", err)
		default:
			c.p.Token, c.p.TokenDueMs, changed = r.Token, now.UnixMilli()+(int64(r.ExpiresMs)-now.UnixMilli())*2/3, true
		}
	}
	if !changed {
		return nil
	}
	// Write only the token and the credential, in one write: a --server of
	// this run does not go into the profile.
	var saved profile
	if b, err := os.ReadFile(profilePath()); err == nil {
		json.Unmarshal(b, &saved)
	}
	saved.Token, saved.TokenDueMs = c.p.Token, c.p.TokenDueMs
	saved.Credential, saved.CredentialRenewedMs = c.p.Credential, c.p.CredentialRenewedMs
	return saveProfile(saved)
}

// credentialClaims gives the subject and the expiry of a credential. It
// does not check the signature: linkchain checks it at each exchange. A
// credential that is not a JWS gives no subject.
func credentialClaims(credential string) (sub string, exp time.Time) {
	parts := strings.Split(credential, ".")
	if len(parts) != 3 {
		return "", time.Time{}
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", time.Time{}
	}
	var c struct {
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(b, &c) != nil {
		return "", time.Time{}
	}
	return c.Sub, time.Unix(c.Exp, 0)
}

// saveProfile writes p to the profile file. It holds the token and the
// credential, so only the user can read it.
func saveProfile(p profile) error {
	if err := os.MkdirAll(filepath.Dir(profilePath()), 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(p)
	if err := os.WriteFile(profilePath(), data, 0o600); err != nil {
		return err
	}
	// WriteFile keeps the mode of a file that is there.
	return os.Chmod(profilePath(), 0o600)
}

// signInElement finds the sign-in of the server in its page (web.SignIn in
// magi/web).
var signInElement = regexp.MustCompile(`<script id="magi-signin" type="application/json">(.*?)</script>`)

// serverSignIn gives the URL of the linkchain of the server, where people
// sign in. The page needs no token.
func (c *cli) serverSignIn() (linkchainURL string, err error) {
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, strings.TrimRight(c.p.Server, "/")+"/", nil)
	if err != nil {
		return "", err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	page, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var s struct {
		LinkchainURL string `json:"linkchain_url"`
	}
	if m := signInElement.FindSubmatch(page); m != nil && json.Unmarshal(m[1], &s) == nil && s.LinkchainURL != "" {
		return s.LinkchainURL, nil
	}
	return "", fmt.Errorf("the page of %s does not give the URL of linkchain, where people sign in", c.p.Server)
}

type cli struct {
	p    profile
	ctx  context.Context
	magi *magiapi.MagiClient
	id   *identityapi.IdentityClient
	spin *spinner // while a reply is built (waitReply)
	json bool     // messages as lines of JSON (say -json, read -json)
}

func ptr[T any](v T) *T { return &v }

// parseAnywhere parses the flags of fs in args, before, between, and after
// the arguments, and gives the arguments.
func parseAnywhere(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		rest = fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		pos, rest = append(pos, rest[0]), rest[1:]
	}
}

// runnerHello is the interval that runners say hello. The CLI does not
// import compose, so it repeats the value.
const runnerHello = 15 * time.Second

// runnerWait is how long Magi waits for runners to say hello after start.
const runnerWait = 30 * time.Second

// noRunners returns the message when no runners are connected.
func noRunners(started *uint64, now time.Time) string {
	if started == nil {
		return "No runners are connected."
	}
	age := now.Sub(time.UnixMilli(int64(*started)))
	if age < 0 {
		age = 0
	}
	N := int(age / time.Second)
	if age < runnerWait {
		return fmt.Sprintf("No runners are connected yet. Magi started %d seconds ago. Runners say hello every %d seconds. Look again in a moment.",
			N, int(runnerHello/time.Second))
	}
	return fmt.Sprintf("No runners are connected. Magi started %d seconds ago. Runners say hello every %d seconds.",
		N, int(runnerHello/time.Second))
}

func (c *cli) run(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	switch cmd {
	case "login":
		// --remote is for a machine whose display the person does not see
		// (tmux, a remote desktop), where headless finds a display.
		remote := fs.Bool("remote", false, "do not open a browser on this machine")
		pos, err := parseAnywhere(fs, args)
		if err != nil {
			return err
		}
		if len(pos) > 1 {
			return errors.New("login [--remote] [USER@DOMAIN]")
		}
		linkchainURL, err := c.serverSignIn()
		if err != nil {
			return err
		}
		return c.linkchainLogin(linkchainURL, strings.Join(pos, ""), *remote)
	case "whoami":
		w, err := c.id.WhoAmI(c.ctx, identityapi.WhoAmIRequest{})
		if err != nil {
			return err
		}
		fmt.Printf("%s (%s), expires %s\n", w.Subject, w.Kind, time.UnixMilli(int64(w.ExpiresMs)).Format(time.RFC1123))
	case "chat":
		persona := fs.String("persona", "", "persona")
		fs.Parse(args)
		return c.chat(personaID(*persona))
	case "say":
		persona, audio, speak := fs.String("persona", "", "persona"), fs.String("audio", "", "audio file to send"), fs.Bool("speak", false, "ask for a spoken reply")
		wake := fs.Bool("wake", false, "only when the message starts with a persona name")
		asJSON := fs.Bool("json", false, "print each message as one line of JSON: the message sent, then the messages until the reply")
		fs.Parse(args)
		c.json = *asJSON
		req := magiapi.SayRequest{Persona: optional(personaID(*persona)), SpeakReply: speak, WakeWord: wake}
		if t := strings.Join(fs.Args(), " "); t != "" {
			req.Text = &t
		}
		if *audio != "" {
			b, err := os.ReadFile(*audio)
			if err != nil {
				return err
			}
			req.Audio, req.AudioType = &b, ptr(audioType(*audio))
		}
		res, err := c.magi.Say(c.ctx, req)
		if err != nil {
			return err
		}
		if deref(res.Ignored) {
			if c.json {
				return json.NewEncoder(os.Stdout).Encode(res)
			}
			fmt.Println("(not for Magi: nothing was kept)")
			return nil
		}
		c.printMessage(res.Message)
		// A message that names a persona ("Engineering, ...") goes to it.
		return c.waitReply(firstNonEmpty(res.Message.Persona, personaID(*persona)), res.Message)
	case "search":
		res, err := c.magi.Search(c.ctx, magiapi.SearchRequest{Text: strings.Join(args, " ")})
		if err != nil {
			return err
		}
		for _, m := range res.Messages {
			printMessage(m)
		}
	case "pages":
		if len(args) > 0 && args[0] == "show" {
			if len(args) != 2 {
				return errors.New("pages show ID")
			}
			return c.showPage(args[1])
		}
		if len(args) > 0 {
			return errors.New("pages [show ID]")
		}
		return c.listPages()
	case "trace":
		fwd, depth := fs.Bool("forward", false, "follow links to the message"), fs.Uint64("depth", 2, "depth")
		if len(args) < 1 {
			return errors.New("trace ID")
		}
		fs.Parse(args[1:])
		dir := "back"
		if *fwd {
			dir = "forward"
		}
		res, err := c.magi.Trace(c.ctx, magiapi.TraceRequest{Message: args[0], Direction: &dir, Depth: depth})
		if err != nil {
			return err
		}
		for _, m := range res.Messages {
			printMessage(m)
		}
	case "links":
		all := fs.Bool("all", false, "also tentative, replaced, and retracted links")
		if len(args) < 1 {
			return errors.New("links ID")
		}
		fs.Parse(args[1:])
		res, err := c.magi.ListLinks(c.ctx, magiapi.ListLinksRequest{Message: args[0], All: all})
		if err != nil {
			return err
		}
		for _, l := range res.Links {
			printLink(l)
		}
	case "link":
		replaces, note := fs.String("replaces", "", "link that this one replaces"), fs.String("m", "", "note")
		if len(args) < 3 {
			return errors.New("link ID KIND TARGET")
		}
		fs.Parse(args[3:])
		target := magiapi.Ref{Kind: "utterance", Ref: args[2]}
		if k, r, ok := strings.Cut(args[2], ":"); ok && !strings.HasPrefix(args[2], "utt_") {
			target = magiapi.Ref{Kind: k, Ref: r}
		}
		l, err := c.magi.Link(c.ctx, magiapi.LinkRequest{Message: args[0], Kind: args[1], Target: target, Replaces: optional(*replaces), Note: optional(*note)})
		if err != nil {
			return err
		}
		printLink(l)
	case "unlink":
		note := fs.String("m", "", "note")
		if len(args) < 1 {
			return errors.New("unlink LINK")
		}
		fs.Parse(args[1:])
		l, err := c.magi.Unlink(c.ctx, magiapi.UnlinkRequest{Link: args[0], Note: optional(*note)})
		if err != nil {
			return err
		}
		printLink(l)
	case "visibility":
		note := fs.String("m", "", "note")
		if len(args) < 2 {
			return errors.New("visibility ID private|shared")
		}
		fs.Parse(args[2:])
		m, err := c.magi.SetVisibility(c.ctx, magiapi.SetVisibilityRequest{Message: args[0], Visibility: args[1], Note: optional(*note)})
		if err != nil {
			return err
		}
		printMessage(m)
	case "reviews":
		res, err := c.magi.ListReviews(c.ctx, magiapi.ListReviewsRequest{})
		if err != nil {
			return err
		}
		if len(res.Reviews) == 0 {
			fmt.Println("no open reviews")
		}
		for _, r := range res.Reviews {
			fmt.Printf("\n%s  %s (confidence %.2f)\n  %s\n  answers: %s\n", r.Id, r.Task, r.Confidence, r.Question, strings.Join(r.Choices, ", "))
			fmt.Printf("  message %s: %s\n", r.Message.Id, oneLine(r.Message.Text, 100))
			if r.Target != nil {
				fmt.Printf("  earlier %s: %s\n", r.Target.Id, oneLine(r.Target.Text, 100))
			}
		}
	case "answer":
		note := fs.String("m", "", "note: why (the librarian learns from it)")
		if len(args) < 2 {
			return errors.New("answer REVIEW ANSWER")
		}
		fs.Parse(args[2:])
		res, err := c.magi.AnswerReview(c.ctx, magiapi.AnswerReviewRequest{Id: args[0], Answer: args[1], Note: optional(*note)})
		if err != nil {
			return err
		}
		fmt.Println(res.Status)
	case "personas":
		res, err := c.magi.ListPersonas(c.ctx, magiapi.ListPersonasRequest{})
		if err != nil {
			return err
		}
		for _, p := range res.Personas {
			fmt.Printf("%-20s %-12s %-8s %s\n", p.Id, p.Name, p.Sharing, strings.Join(p.Members, ","))
		}
	case "persona":
		if len(args) < 3 {
			return errors.New("persona ID NAME never|private|public [MEMBER...]")
		}
		p, err := c.magi.PutPersona(c.ctx, magiapi.PutPersonaRequest{Id: args[0], Name: args[1], Sharing: args[2], Members: args[3:]})
		if err != nil {
			return err
		}
		fmt.Printf("%s %s %s %s\n", p.Id, p.Name, p.Sharing, strings.Join(p.Members, ","))
	case "persona-model":
		return c.personaModel(args)
	case "runners":
		res, err := c.magi.ListRunners(c.ctx, magiapi.ListRunnersRequest{})
		if err != nil {
			return err
		}
		fmt.Printf("runner release: %s\n", deref(res.Release))
		if len(res.Runners) == 0 {
			fmt.Println(noRunners(res.StartedMs, time.Now()))
		}
		for _, r := range res.Runners {
			state := "idle"
			if r.Busy {
				state = "busy"
			}
			// Build the gates field: one entry per repo name, matched by Name.
			var gates []string
			for _, name := range r.Repos {
				gate := "-"
				for _, f := range r.RepoFacts {
					if f.Name == name {
						if v := deref(f.Gate); v != "" {
							gate = v
						}
						break
					}
				}
				gates = append(gates, name+"="+gate)
			}
			// can publish: the token of the runner has the scope magi:publish.
			// Without it, the runner does no release builds and no publish
			// steps, whatever its publishes list says.
			can := "no"
			if r.CanPublish {
				can = "yes"
			}
			fmt.Printf("%-16s %-14s %s/%s  %s  seen %s  repos %s  publishes %s  can publish %s  gates %s\n", r.Name, r.Version, r.Os, r.Arch, state,
				time.UnixMilli(int64(r.SeenMs)).Format("15:04:05"), strings.Join(r.Repos, ","), strings.Join(r.Publishes, ","), can, strings.Join(gates, ","))
			if e := deref(r.UpdateError); e != "" {
				fmt.Printf("%-16s %s\n", "", e)
			}
		}
	case "lessons":
		status := fs.String("status", "", "proposed, approved, or rejected (default: each lesson)")
		fs.Parse(args)
		res, err := c.magi.ListLessons(c.ctx, magiapi.ListLessonsRequest{Status: optional(*status)})
		if err != nil {
			return err
		}
		if len(res.Lessons) == 0 {
			fmt.Println("no lessons")
		}
		for _, l := range res.Lessons {
			fmt.Printf("\n%s  %s  %s (%s)\n  area: %s\n  source: %s\n  %s\n", l.Id, l.Status, l.Title, l.Origin, l.Area, l.Source, l.Text)
		}
	case "lesson":
		title := fs.String("title", "", "the title of the lesson")
		area := fs.String("area", "", "\"all code\" or a path")
		source := fs.String("source", "", "where the lesson comes from (propose)")
		text := fs.String("text", "", "the lesson in one to four short sentences")
		usage := errors.New("lesson propose -title T -area A -source S -text TEXT | lesson approve|reject ID... [-title T] [-area A] [-text TEXT]")
		if len(args) < 1 {
			return usage
		}
		var l magiapi.Lesson
		var err error
		switch args[0] {
		case "propose":
			fs.Parse(args[1:])
			l, err = c.magi.ProposeLesson(c.ctx, magiapi.ProposeLessonRequest{Title: *title, Area: *area, Source: *source, Text: *text})
		case "approve", "reject":
			// Each argument before the first flag is a lesson id.
			n := 1
			for n < len(args) && !strings.HasPrefix(args[n], "-") {
				n++
			}
			if n < 2 {
				return usage
			}
			fs.Parse(args[n:])
			if n > 2 && (*title != "" || *text != "") {
				return errors.New("-title and -text change one lesson: give one id")
			}
			for _, id := range args[1:n] {
				l, err = c.magi.DecideLesson(c.ctx, magiapi.DecideLessonRequest{Id: id, Decision: args[0],
					Title: optional(*title), Area: optional(*area), Text: optional(*text)})
				if err != nil {
					return fmt.Errorf("%s: %w", id, err)
				}
				if id != args[n-1] {
					fmt.Printf("%s  %s  %s\n", l.Id, l.Status, l.Title)
				}
			}
		default:
			return usage
		}
		if err != nil {
			return err
		}
		fmt.Printf("%s  %s  %s\n", l.Id, l.Status, l.Title)
	case "runner-release":
		if len(args) != 2 {
			return errors.New("runner-release VERSION DIR")
		}
		files, _ := filepath.Glob(filepath.Join(args[1], "magi-runner-*-*.tar.gz"))
		if len(files) == 0 {
			return fmt.Errorf("no magi-runner-<os>-<arch>.tar.gz in %s", args[1])
		}
		for _, f := range files {
			plat := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "magi-runner-"), ".tar.gz")
			goos, arch, _ := strings.Cut(plat, "-")
			b, err := os.ReadFile(f)
			if err != nil {
				return err
			}
			res, err := c.magi.PutRunnerPackage(c.ctx, magiapi.PutRunnerPackageRequest{Version: args[0], Os: goos, Arch: arch, Body: b})
			if err != nil {
				return err
			}
			fmt.Printf("%s/%s %s\n", goos, arch, res.Digest)
		}
		res, err := c.magi.SetRunnerRelease(c.ctx, magiapi.SetRunnerReleaseRequest{Version: args[0]})
		if err != nil {
			return err
		}
		fmt.Printf("runner release %s: %s\n", res.Version, strings.Join(res.Packages, ", "))
	case "app-release":
		if len(args) != 3 && len(args) != 4 {
			return errors.New("app-release VERSION_CODE VERSION_NAME APK [TASK]")
		}
		var task *string
		if len(args) == 4 {
			task = &args[3]
		}
		code, err := strconv.ParseUint(args[0], 10, 64)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		rel, err := c.magi.PutAppRelease(c.ctx, magiapi.PutAppReleaseRequest{VersionCode: code, VersionName: args[1], Body: b, Task: task})
		if err != nil {
			return err
		}
		fmt.Printf("app release %d (%s) %s, %d bytes\n", rel.VersionCode, rel.VersionName, rel.Digest, rel.Size)
	case "usage":
		days := fs.Int("days", 7, "days to count")
		fs.Parse(args)
		return c.usage(time.Now().Add(-time.Duration(*days) * 24 * time.Hour))
	case "read":
		persona, n, follow := fs.String("persona", "", "persona"), fs.Uint64("n", 20, "messages"), fs.Bool("follow", false, "wait for new messages")
		asJSON := fs.Bool("json", false, "print each message as one line of JSON")
		fs.Parse(args)
		c.json = *asJSON
		res, err := c.magi.Read(c.ctx, magiapi.ReadRequest{Persona: optional(personaID(*persona)), BeforeSeq: ptr(uint64(1) << 62), Limit: n})
		if err != nil {
			return err
		}
		for _, m := range res.Messages {
			c.printMessage(m)
		}
		if !*follow {
			return nil
		}
		return c.read(personaID(*persona), res.LastSeq, true, nil)
	case "connect":
		if len(args) != 1 {
			return errors.New("usage: magi connect calendar|longhouse")
		}
		r, err := c.magi.Connect(c.ctx, magiapi.ConnectRequest{System: args[0]})
		if err != nil {
			return err
		}
		fmt.Println(r.Message)
		fmt.Println(r.Url)
		return nil
	case "import-history":
		// The file is {"messages": [{"text": ..., "at_ms": ...}, ...]}.
		fs := flag.NewFlagSet("import-history", flag.ContinueOnError)
		p := fs.String("persona", "", "persona")
		from := fs.Int("from", 0, "first message to import (to continue a stopped import)")
		batch := fs.Int("batch", 10, "messages in one call (at most 20)")
		asJSON := fs.Bool("json", false, "print one JSON line for each message")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: magi import-history [-persona P] [-from N] FILE")
		}
		b, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			return err
		}
		var f struct {
			Messages []magiapi.HistoryMessage `json:"messages"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			return err
		}
		for i := *from; i < len(f.Messages); i += *batch {
			part := f.Messages[i:min(i+*batch, len(f.Messages))]
			r, err := c.magi.ImportHistory(c.ctx, magiapi.ImportHistoryRequest{Persona: optional(personaID(*p)), Messages: part})
			for try := 0; err != nil && gatewayTimeout(err) && try < 5; try++ {
				// Magi still imports the batch; the next call waits for it
				// and skips the messages that it has.
				fmt.Fprintf(os.Stderr, "messages %d to %d: %v; trying again\n", i, i+len(part)-1, err)
				time.Sleep(10 * time.Second)
				r, err = c.magi.ImportHistory(c.ctx, magiapi.ImportHistoryRequest{Persona: optional(personaID(*p)), Messages: part})
			}
			if err != nil {
				return fmt.Errorf("messages %d to %d: %w (continue with -from %d)", i, i+len(part)-1, err, i)
			}
			for j, m := range r.Messages {
				if *asJSON {
					line, _ := json.Marshal(map[string]any{"n": i + j, "id": m.Id, "at_ms": m.AtMs, "ms": m.Ms, "notes": m.Notes, "error": deref(m.Error)})
					fmt.Println(string(line))
				} else {
					fmt.Printf("%d %s %d ms %d notes %s\n", i+j, time.UnixMilli(int64(m.AtMs)).Format("2006-01-02"), m.Ms, len(m.Notes), deref(m.Error))
				}
			}
		}
		return nil
	case "activity":
		fs := flag.NewFlagSet("activity", flag.ContinueOnError)
		p := fs.String("persona", "", "only this persona")
		if err := fs.Parse(args); err != nil {
			return err
		}
		a, err := c.magi.Activity(c.ctx, magiapi.ActivityRequest{Persona: optional(personaID(*p))})
		if err != nil {
			return err
		}
		if !a.Working {
			fmt.Println("idle")
			return nil
		}
		fmt.Printf("%s is %s\n", deref(a.Persona), deref(a.Text))
		return nil
	case "connections":
		r, err := c.magi.ListConnections(c.ctx, magiapi.ListConnectionsRequest{})
		if err != nil {
			return err
		}
		for _, x := range r.Connections {
			line := x.System + " " + x.State
			if x.Detail != nil && *x.Detail != "" {
				line += " (" + *x.Detail + ")"
			}
			if x.ExpiresMs != nil && *x.ExpiresMs > 0 {
				line += " until " + time.UnixMilli(int64(*x.ExpiresMs)).Format("2006-01-02 15:04")
			}
			fmt.Println(line)
		}
		return nil
	case "disconnect":
		if len(args) != 1 {
			return errors.New("usage: magi disconnect calendar|longhouse")
		}
		r, err := c.magi.Disconnect(c.ctx, magiapi.DisconnectRequest{System: args[0]})
		if err != nil {
			return err
		}
		fmt.Println(r.System, r.State, deref(r.Detail))
		return nil
	case "todos":
		fs := flag.NewFlagSet("todos", flag.ContinueOnError)
		all := fs.Bool("all", false, "also ended to-dos")
		plan := fs.String("plan", "", "only this plan")
		asJSON := fs.Bool("json", false, "print JSON")
		if err := fs.Parse(args); err != nil {
			return err
		}
		res, err := c.magi.ListTodos(c.ctx, magiapi.ListTodosRequest{Plan: optional(*plan), IncludeEnded: all})
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(res.Todos)
		}
		for _, t := range res.Todos {
			line := fmt.Sprintf("%s  %-9s %-8s %s", t.Id, t.State, t.Kind, t.Title)
			if t.Plan != nil {
				line += "  [plan " + *t.Plan + "]"
			}
			if t.DueMs != nil {
				line += "  due " + time.UnixMilli(int64(*t.DueMs)).Format("Mon 2 Jan 15:04")
			}
			if t.RemindMs != nil {
				line += "  remind " + time.UnixMilli(int64(*t.RemindMs)).Format("Mon 2 Jan 15:04")
			}
			fmt.Println(line)
		}
	case "todo":
		if len(args) != 2 {
			return errors.New("todo ID done|skip|cancel")
		}
		t, err := c.magi.FinishTodo(c.ctx, magiapi.FinishTodoRequest{Id: args[0], Outcome: args[1]})
		if err != nil {
			return err
		}
		fmt.Printf("%s  %s  %s\n", t.Id, t.State, t.Title)
	case "tasks":
		asJSON := fs.Bool("json", false, "print JSON")
		fs.Parse(args)
		res, err := c.magi.ListTasks(c.ctx, magiapi.ListTasksRequest{})
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(res.Tasks)
		}
		for _, t := range res.Tasks {
			fmt.Printf("%s  %-10s %-8s %s\n", t.Id, t.Status, t.CurrentStep, t.Title)
		}
	case "task":
		asJSON := fs.Bool("json", false, "print JSON")
		full := fs.Bool("full", false, "print all lines of the output of a failed step")
		fs.Parse(args)
		if fs.NArg() != 1 {
			return errors.New("task [-json] [-full] ID")
		}
		t, err := c.magi.GetTask(c.ctx, magiapi.GetTaskRequest{Id: fs.Arg(0)})
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(t)
		}
		printTaskOutput(t, *full)
	case "terminal":
		if len(args) != 1 {
			return errors.New("terminal ID")
		}
		code, err := c.terminal(args[0], os.Stdin, os.Stdout)
		if err == nil {
			os.Exit(code)
		}
		return err
	case "diff":
		if len(args) != 1 {
			return errors.New("diff ID")
		}
		d, err := c.magi.GetTaskDiff(c.ctx, magiapi.GetTaskDiffRequest{Id: args[0]})
		if err != nil {
			return err
		}
		if d.Partial != nil && *d.Partial {
			fmt.Fprintln(os.Stderr, "(the task stopped before its checks passed; this is the state of its work directory)")
		}
		for _, f := range d.Files {
			fmt.Printf("%5d+ %5d-  %s\n", f.Additions, f.Deletions, f.Path)
		}
		fmt.Println()
		fmt.Print(d.Patch)
	case "output":
		if len(args) != 2 || (args[1] != "check" && args[1] != "transcript") {
			return errors.New("output ID check|transcript")
		}
		name := map[string]string{"check": "check.output", "transcript": "apprentice.transcript"}[args[1]]
		o, err := c.magi.GetTaskOutput(c.ctx, magiapi.GetTaskOutputRequest{Id: args[0], Name: name})
		if err != nil {
			return err
		}
		if o.Truncated {
			fmt.Fprintln(os.Stderr, "(the start is cut)")
		}
		fmt.Print(o.Text)
	case "decide":
		comment := fs.String("m", "", "comment")
		if len(args) < 2 {
			return errors.New("decide ID OUTCOME [-m TEXT]")
		}
		fs.Parse(args[2:])
		t, err := c.magi.Decide(c.ctx, magiapi.DecideRequest{Task: args[0], Outcome: args[1], Comment: optional(*comment)})
		if err != nil {
			return err
		}
		printTask(t)
	case "cancel":
		reason, yes := fs.String("m", "", "reason"), fs.Bool("yes", false, "accept the risk of a risky step without a question")
		if len(args) < 1 {
			return errors.New("cancel ID [-m TEXT] [-yes]")
		}
		fs.Parse(args[1:])
		req := magiapi.CancelTaskRequest{Task: args[0], Reason: optional(*reason), Confirm: yes}
		t, err := c.magi.CancelTask(c.ctx, req)
		if msg, ok := strings.CutPrefix(rpcMessage(err), "confirm: "); ok && !*yes {
			fmt.Printf("Stopping this task is risky: %s\nStop it anyway? [y/N] ", msg)
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
				return errors.New("not stopped")
			}
			req.Confirm = ptr(true)
			t, err = c.magi.CancelTask(c.ctx, req)
		}
		if err != nil {
			return err
		}
		printTask(t)
	case "retry-release":
		if len(args) != 1 {
			return errors.New("retry-release ID")
		}
		t, err := c.magi.RetryRelease(c.ctx, magiapi.RetryReleaseRequest{Task: args[0]})
		if err != nil {
			return err
		}
		printTask(t)
	case "start":
		repo, title, runner, model := fs.String("repo", "", "repository"), fs.String("title", "", "title"), fs.String("runner", "", "runner"),
			fs.String("model", "", `model of the change: {"name": <catalog model name>} and optional max_tokens, max_steps, context_tokens, temperature, max_cost_usd (an operator)`)
		base := fs.String("base", "", "commit of the default branch where the change starts: an eval run, which ends at review and never merges (an operator)")
		gate := fs.String("gate", "", "what approves the change: task (you, in Magi), review (a person, on the pull request), or ci (the checks of the pull request); default: the rule of the repository")
		fs.Parse(args)
		t, err := c.magi.StartTask(c.ctx, magiapi.StartTaskRequest{Kind: "code-change", Instructions: strings.Join(fs.Args(), " "),
			Repo: optional(*repo), Title: optional(*title), Runner: optional(*runner), Model: optional(*model), Base: optional(*base), Gate: optional(*gate)})
		if err != nil {
			return err
		}
		printTask(t)
	case "study":
		readers := fs.String("readers", "", "subjects and groups that can read the records, separated by commas (default: you)")
		if len(args) < 1 || strings.HasPrefix(args[0], "-") {
			return errors.New("study REPO [-readers a,b,...]")
		}
		fs.Parse(args[1:])
		if fs.NArg() != 0 {
			return errors.New("study REPO [-readers a,b,...]")
		}
		t, err := c.magi.StartStudy(c.ctx, magiapi.StartStudyRequest{Repo: args[0], Readers: commaList(*readers)})
		if err != nil {
			return err
		}
		fmt.Println(t.Id)
	case "know":
		past := fs.Bool("past", false, "also facts that are no longer true")
		asJSON := fs.Bool("json", false, "print JSON")
		fs.Parse(args)
		res, err := c.magi.QueryKnowledge(c.ctx, magiapi.QueryKnowledgeRequest{Text: optional(strings.Join(fs.Args(), " ")), IncludeEnded: past})
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(res)
		}
		printKnowledge(res.Items, res.Records)
	case "remember":
		if len(args) < 2 {
			return errors.New("remember SUBJECT RELATION [OBJECT] [-value V] [-subject-kind K] [-object-kind K] [-summary S] [-also]")
		}
		n := 2
		if len(args) > 2 && !strings.HasPrefix(args[2], "-") {
			n = 3
		}
		value, sk, ok, summary := fs.String("value", "", ""), fs.String("subject-kind", "", ""), fs.String("object-kind", "", ""), fs.String("summary", "", "")
		also := fs.Bool("also", false, "")
		fs.Parse(args[n:])
		req := magiapi.RememberRequest{Subject: args[0], Relation: args[1], Value: optional(*value), SubjectKind: optional(*sk), ObjectKind: optional(*ok),
			Summary: optional(*summary), Also: also}
		if n == 3 {
			req.Object = &args[2]
		}
		r, err := c.magi.Remember(c.ctx, req)
		if err != nil {
			return err
		}
		if r.Note != nil {
			fmt.Println(*r.Note)
		}
		printKnowledge([]magiapi.KnowledgeItem{r.Item}, nil)
	case "fix", "update", "retract":
		usage := cmd + " ID VALUE [-field F] [-m REASON]"
		n := 2
		if cmd == "retract" {
			usage, n = "retract ID [-m REASON] [-erase]", 1
		}
		if len(args) < n {
			return errors.New(usage)
		}
		field, reason, erase := fs.String("field", "", ""), fs.String("m", "", ""), fs.Bool("erase", false, "")
		fs.Parse(args[n:])
		req := magiapi.ChangeKnowledgeRequest{Id: args[0], Operation: cmd, Field: optional(*field), Reason: optional(*reason), Erase: erase}
		if n == 2 {
			req.Value = &args[1]
		}
		r, err := c.magi.ChangeKnowledge(c.ctx, req)
		if err != nil {
			return err
		}
		fmt.Printf("%s %s %s\n", r.Change.Id, r.Change.Operation, r.Change.Record)
		if r.Item != nil {
			printKnowledge([]magiapi.KnowledgeItem{*r.Item}, nil)
		}
	case "undo":
		if len(args) < 1 {
			return errors.New("undo CHANGE [-m REASON]")
		}
		reason := fs.String("m", "", "")
		fs.Parse(args[1:])
		r, err := c.magi.ChangeKnowledge(c.ctx, magiapi.ChangeKnowledgeRequest{Id: args[0], Operation: "undo", Reason: optional(*reason)})
		if err != nil {
			return err
		}
		fmt.Printf("%s %s %s undoes %s\n", r.Change.Id, r.Change.Operation, r.Change.Record, deref(r.Change.Undoes))
		if r.Item != nil {
			printKnowledge([]magiapi.KnowledgeItem{*r.Item}, nil)
		}
	case "merge", "unmerge":
		var r magiapi.ChangeKnowledgeResponse
		var err error
		if cmd == "merge" {
			if len(args) < 2 {
				return errors.New("merge KEEP MERGE [-m REASON]")
			}
			reason := fs.String("m", "", "")
			fs.Parse(args[2:])
			r, err = c.magi.MergeKnowledge(c.ctx, magiapi.MergeKnowledgeRequest{Keep: args[0], Merge: args[1], Reason: optional(*reason)})
		} else {
			if len(args) < 1 {
				return errors.New("unmerge CHANGE")
			}
			r, err = c.magi.UnmergeKnowledge(c.ctx, magiapi.UnmergeKnowledgeRequest{Change: args[0]})
		}
		if err != nil {
			return err
		}
		fmt.Printf("%s %s %s\n", r.Change.Id, r.Change.Operation, r.Change.Record)
		if r.Item != nil {
			printKnowledge([]magiapi.KnowledgeItem{*r.Item}, nil)
		}
	case "history":
		id := ""
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			id, args = args[0], args[1:]
		}
		days, n := fs.Uint64("days", 0, "only the changes of the last N days"), fs.Uint64("n", 0, "at most N changes (default 100, at most 1000)")
		fs.Parse(args)
		req := magiapi.KnowledgeHistoryRequest{Id: id}
		if *days > 0 {
			req.SinceMs = ptr(uint64(time.Now().Add(-time.Duration(*days) * 24 * time.Hour).UnixMilli()))
		}
		if *n > 0 {
			req.Limit = n
		}
		r, err := c.magi.KnowledgeHistory(c.ctx, req)
		if err != nil {
			return err
		}
		if len(r.Changes) == 0 {
			fmt.Println("no changes")
		}
		for _, h := range r.Changes {
			fmt.Printf("%s  %s  %-8s %s  %s", time.UnixMilli(int64(h.AtMs)).Format("2006-01-02 15:04"), h.Id, h.Operation, h.Actor, deref(h.Reason))
			// The audit log has the changes of many records: name each one.
			if id == "" {
				fmt.Printf("\n      record %s", h.Record)
			}
			if h.Via != nil {
				fmt.Printf("\n      via    %s", *h.Via)
			}
			if h.Origin != nil {
				fmt.Printf("\n      origin %s", *h.Origin)
			}
			if h.Undoes != nil {
				fmt.Printf("\n      undoes %s", *h.Undoes)
			}
			if h.Before != nil {
				fmt.Printf("\n      before %s", *h.Before)
			}
			if h.After != nil {
				fmt.Printf("\n      after  %s", *h.After)
			}
			fmt.Println()
		}
	case "audio":
		out := fs.String("o", "", "output file")
		if len(args) < 1 {
			return errors.New("audio DIGEST -o FILE")
		}
		fs.Parse(args[1:])
		a, err := c.magi.GetAudio(c.ctx, magiapi.GetAudioRequest{Digest: args[0]})
		if err != nil {
			return err
		}
		if *out == "" {
			return errors.New("-o FILE is required")
		}
		return os.WriteFile(*out, a.Body, 0o644)
	case "voices":
		res, err := c.magi.ListVoices(c.ctx, magiapi.ListVoicesRequest{})
		if err != nil {
			return err
		}
		for _, v := range res.Voices {
			fmt.Printf("%-12s %-10s %s\n", v.Id, v.Language, v.Name)
		}
	case "words":
		res, err := c.magi.ListLexicon(c.ctx, magiapi.ListLexiconRequest{})
		if err != nil {
			return err
		}
		for _, w := range res.Words {
			say := deref(w.Spoken)
			if w.Ipa != nil {
				say += " /" + *w.Ipa + "/"
			}
			fmt.Printf("%-20s %-30s heard: %s\n", w.Written, strings.TrimSpace(say), strings.Join(w.HeardAs, ", "))
		}
		if !res.CanEdit {
			fmt.Println("(you can read the lexicon; a lexicon editor can change it)")
		}
	case "word":
		say := fs.String("say", "", "text to say instead of the word")
		ipa := fs.String("ipa", "", "misaki phonemes, without slashes")
		heard := fs.String("heard", "", "comma-separated forms that speech to text writes")
		note := fs.String("m", "", "note")
		if len(args) < 1 {
			return errors.New("word WRITTEN [-say S] [-ipa P] [-heard A,B] [-m NOTE]")
		}
		fs.Parse(args[1:])
		w, err := c.magi.PutLexiconWord(c.ctx, magiapi.PutLexiconWordRequest{Written: args[0], Spoken: optional(*say),
			Ipa: optional(strings.Trim(*ipa, "/")), HeardAs: commaList(*heard), Note: optional(*note)})
		if err != nil {
			return err
		}
		fmt.Printf("%s saved\n", w.Written)
	case "unword":
		if len(args) < 1 {
			return errors.New("unword WRITTEN")
		}
		res, err := c.magi.DeleteLexiconWord(c.ctx, magiapi.DeleteLexiconWordRequest{Written: args[0]})
		if err != nil {
			return err
		}
		if !res.Deleted {
			return fmt.Errorf("%q is not in the lexicon", args[0])
		}
	case "speak":
		voice := fs.String("voice", "", "voice")
		out := fs.String("o", "", "output WAV file")
		if len(args) < 1 {
			return errors.New("speak TEXT [-voice V] [-o FILE]")
		}
		fs.Parse(args[1:])
		res, err := c.magi.Speak(c.ctx, magiapi.SpeakRequest{Text: args[0], Voice: optional(*voice)})
		if err != nil {
			return err
		}
		fmt.Println(res.Spoken)
		if *out != "" {
			return os.WriteFile(*out, res.Audio, 0o644)
		}
	case "egress-reviews":
		state := fs.String("state", "open", "open or decided")
		fs.Parse(args)
		res, err := c.magi.ListEgressReviews(c.ctx, magiapi.ListEgressReviewsRequest{State: state})
		if err != nil {
			return err
		}
		for _, r := range res.Reviews {
			fmt.Printf("%s  %s %s %s  (%d times, last %s, %s)\n  why: %s (%s)\n", r.Id, r.Kind, r.Method, r.Url, r.Count,
				time.UnixMilli(int64(r.LastMs)).Format("2006-01-02 15:04"), r.Owner, r.Reason, r.By)
			if r.Decision != nil {
				fmt.Printf("  decided: %s by %s\n", *r.Decision, deref(r.DecidedBy))
			}
			if len(r.Body) > 0 {
				fmt.Printf("  body: %s\n", trunc(string(r.Body), 400))
			}
		}
		if len(res.Reviews) == 0 {
			fmt.Println("no egress reviews")
		}
	case "egress-review":
		note := fs.String("m", "", "note")
		if len(args) < 2 {
			return errors.New("egress-review ID allow-host|allow-path|allow-layer4|block|dismiss [-m NOTE]")
		}
		fs.Parse(args[2:])
		res, err := c.magi.DecideEgressReview(c.ctx, magiapi.DecideEgressReviewRequest{Id: args[0], Decision: args[1], Note: optional(*note)})
		if err != nil {
			return err
		}
		if res.Rule != nil {
			fmt.Printf("%s: %s (rule: %s)\n", res.Id, res.Decision, *res.Rule)
		} else {
			fmt.Printf("%s: %s\n", res.Id, res.Decision)
		}
	case "learn":
		return c.learn(args)
	case "admin":
		return c.admin(args)
	default:
		if ok, err := c.attention(cmd, args); ok {
			return err
		}
		return fmt.Errorf("unknown command %q", cmd)
	}
	return nil
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// linkchainLogin signs in through linkchain, for the audience magi, with a
// browser on any machine. The browser shows a code after the sign in, and
// the person pastes it here. remote (--remote) opens no browser on this
// machine. The profile keeps the credential, and each run exchanges it for
// a token.
func (c *cli) linkchainLogin(linkchainURL, identity string, remote bool) error {
	lc := linkchainapi.NewTokenClient(rpc.NewClient(linkchainURL, nil))
	// linkchain seals the credential to a one-time key of this login, so a
	// copy of the poll-login reply (a proxy, a log) does not give the
	// session. The decapsulation key stays in memory and ends with the
	// login.
	dk, err := mlkem.GenerateKey768()
	if err != nil {
		return err
	}
	key := base64.RawURLEncoding.EncodeToString(dk.EncapsulationKey().Bytes())
	req := linkchainapi.BeginLoginRequest{Client: "magi", CredentialKey: &key}
	if identity != "" {
		req.IdentityHint = &identity
	}
	b, err := lc.BeginLogin(c.ctx, req)
	if err != nil {
		return err
	}
	fmt.Printf("Open this URL in a browser on any device and sign in:\n\n  %s\n\n", b.Url)
	if !remote && !headless() {
		openBrowser(b.Url)
	}
	// Poll without the code to learn when the browser part ends or fails.
	// linkchain waits at most 10 s for each poll.
	for {
		if time.Now().UnixMilli() >= int64(b.ExpiresMs) {
			return errors.New("login expired")
		}
		r, err := lc.PollLogin(c.ctx, linkchainapi.PollLoginRequest{LoginId: b.LoginId, WaitMs: ptr(uint64(10000))})
		if err != nil {
			return err
		}
		if r.Status == "needs_code" {
			break
		}
		if r.Status != "pending" {
			return fmt.Errorf("login %s", r.Status)
		}
	}
	code, err := readSecret("Paste the code from the browser (it is not shown): ")
	if err != nil {
		return err
	}
	if n := len(code); n >= 6 {
		fmt.Printf("Code ending in %s.\n", code[n-6:])
	}
	r, err := lc.PollLogin(c.ctx, linkchainapi.PollLoginRequest{LoginId: b.LoginId, Code: &code})
	if err != nil {
		return err
	}
	if r.Status != "complete" {
		return fmt.Errorf("login %s", r.Status)
	}
	// A plain credential is a server that ignored credential_key: the
	// credential was in the clear on the way, so do not use it.
	if r.Credential != nil || r.SealedCredential == nil {
		return errors.New("linkchain did not seal the credential to the key of this login; it must seal it when it gets a credential_key")
	}
	credential, err := tokensource.OpenSealedCredential(dk, *r.SealedCredential)
	if err != nil {
		return err
	}
	c.p.Credential, c.p.LinkchainURL, c.p.Subject = credential, linkchainURL, deref(r.Subject)
	// A new credential needs no renewal for 10 minutes.
	c.p.CredentialRenewedMs = time.Now().UnixMilli()
	c.p.Token, c.p.TokenDueMs = "", 0
	if err := saveProfile(c.p); err != nil {
		return err
	}
	if err := c.freshToken(time.Now()); err != nil {
		return err
	}
	fmt.Printf("Signed in as %s.\n", c.p.Subject)
	return nil
}

// readSecret reads one line without echo when stdin is a terminal.
func readSecret(prompt string) (string, error) {
	fmt.Print(prompt)
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Println()
		return strings.TrimSpace(string(b)), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// headless reports whether no local browser is likely, for example in SSH.
// Then the program does not try to open one.
func headless() bool {
	if os.Getenv("SSH_CONNECTION") != "" {
		return true
	}
	return runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
}

// openBrowser is a variable so that the tests can see the calls and open
// no browser.
var openBrowser = func(u string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", u).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	}
	return exec.Command("xdg-open", u).Start()
}

// waitReply prints messages after sent until a persona reply to it arrives.
func (c *cli) waitReply(persona string, sent magiapi.Message) error {
	done := false
	spin := startSpinner("Magi is working")
	c.spin = spin
	defer func() { spin.done(); c.spin = nil }()
	// The activity tells the step ("checking the calendar").
	stopActivity := make(chan struct{})
	defer close(stopActivity)
	if spin.on {
		go func() {
			for {
				select {
				case <-stopActivity:
					return
				case <-time.After(2 * time.Second):
				}
				if a, err := c.magi.Activity(c.ctx, magiapi.ActivityRequest{Persona: optional(persona)}); err == nil && a.Working && a.Text != nil {
					spin.set("Magi is " + *a.Text)
				}
			}
		}()
	}
	return c.read(persona, sent.Seq, true, func(m magiapi.Message) bool {
		for _, l := range m.Links {
			if m.AuthorKind == "persona" && l.Kind == "reply-to" && l.Target.Ref == sent.Id {
				done = true
			}
		}
		return done
	})
}

// read prints messages of the stream with persona after seq. With follow,
// it waits for more until stop returns true.
func (c *cli) read(persona string, after uint64, follow bool, stop func(magiapi.Message) bool) error {
	for {
		res, err := c.magi.Read(c.ctx, magiapi.ReadRequest{Persona: optional(persona), AfterSeq: ptr(after), WaitMs: ptr(uint64(25000))})
		if err != nil {
			if rpc.CodeOf(err) == 0 {
				time.Sleep(2 * time.Second)
				continue
			}
			return err
		}
		for _, m := range res.Messages {
			c.spin.clear(func() { c.printMessage(m) })
			after = m.Seq
			if stop != nil && stop(m) {
				return nil
			}
		}
		if !follow && len(res.Messages) == 0 {
			return nil
		}
	}
}

// usage counts the persona replies since a time by the model that wrote
// them. It reads through the API, so it sees only the caller's streams.
func (c *cli) usage(since time.Time) error {
	from := uint64(since.UnixMilli())
	personas, err := c.magi.ListPersonas(c.ctx, magiapi.ListPersonasRequest{})
	if err != nil {
		return err
	}
	count, total := map[string]int{}, 0
	for _, p := range personas.Personas {
		for after := uint64(0); ; {
			res, err := c.magi.Read(c.ctx, magiapi.ReadRequest{Persona: &p.Id, AfterSeq: ptr(after), Limit: ptr(uint64(1000))})
			if err != nil {
				return err
			}
			for _, m := range res.Messages {
				after = m.Seq
				if m.AuthorKind == "persona" && m.CreatedMs >= from {
					count[deref(m.GeneratedBy)]++
					total++
				}
			}
			if len(res.Messages) == 0 || after >= res.LastSeq {
				break
			}
		}
	}
	if total == 0 {
		fmt.Println("no replies since", since.Format("2006-01-02 15:04"))
		return nil
	}
	models := make([]string, 0, len(count))
	for m := range count {
		models = append(models, m)
	}
	sort.Slice(models, func(i, j int) bool { return count[models[i]] > count[models[j]] })
	for _, m := range models {
		name := m
		if name == "" {
			name = "(not recorded)"
		}
		fmt.Printf("%-40s %6d %5.1f%%\n", name, count[m], 100*float64(count[m])/float64(total))
	}
	return nil
}

// listPages prints the pages that personas made for the caller: the title,
// the persona, the date, and the link that opens the page on any device.
func (c *cli) listPages() error {
	res, err := c.magi.ListPages(c.ctx, magiapi.ListPagesRequest{})
	if err != nil {
		return err
	}
	if len(res.Pages) == 0 {
		fmt.Println("no pages")
		return nil
	}
	for _, p := range res.Pages {
		fmt.Printf("%-28s %-10s %s  %s\n", p.Title, p.Persona,
			time.UnixMilli(int64(p.CreatedMs)).Format("2006-01-02 15:04"), c.pageLink(p.Id))
	}
	return nil
}

// showPage prints the text of one page.
func (c *cli) showPage(id string) error {
	p, err := c.magi.GetPage(c.ctx, magiapi.GetPageRequest{Id: id})
	if err != nil {
		return err
	}
	fmt.Printf("%s\n%s, %s\n\n", p.Title, p.Persona, time.UnixMilli(int64(p.CreatedMs)).Format("2006-01-02 15:04"))
	fmt.Println(p.Text)
	return nil
}

// pageLink is the address that opens a page on any device.
func (c *cli) pageLink(id string) string {
	return strings.TrimRight(c.p.Server, "/") + "/#/page/" + id
}

func (c *cli) chat(persona string) error {
	in := bufio.NewScanner(os.Stdin)
	fmt.Println("Type a message; an empty line or Ctrl-D ends.")
	for {
		fmt.Print("> ")
		if !in.Scan() || strings.TrimSpace(in.Text()) == "" {
			return in.Err()
		}
		text := in.Text()
		res, err := c.magi.Say(c.ctx, magiapi.SayRequest{Persona: optional(persona), Text: &text})
		if err != nil {
			fmt.Fprintln(os.Stderr, "magi:", err)
			continue
		}
		if err := c.waitReply(persona, res.Message); err != nil {
			fmt.Fprintln(os.Stderr, "magi:", err)
		}
	}
}

// printMessage prints one message: a line of JSON with -json, else text.
func (c *cli) printMessage(m magiapi.Message) {
	if c.json {
		json.NewEncoder(os.Stdout).Encode(m)
		return
	}
	printMessage(m)
}

func printMessage(m magiapi.Message) {
	who := m.Author
	if m.AuthorKind == "persona" {
		who = strings.TrimPrefix(m.Author, "persona:")
	}
	extra := " [" + m.Id
	if m.Visibility == "shared" {
		extra += ", shared"
	}
	extra += "]"
	if m.GeneratedBy != nil {
		extra += " (" + *m.GeneratedBy + ")"
	}
	if m.Audio != nil {
		extra += " [audio " + *m.Audio + "]"
	}
	fmt.Printf("\n%s %s%s:\n%s\n", time.UnixMilli(int64(m.CreatedMs)).Format("15:04:05"), who, extra, m.Text)
	for _, r := range m.Refs {
		if r.Kind == "knowledge-record" {
			continue // the records that the persona read: for Magi, not for people
		}
		fmt.Printf("  -> %s %s %s\n", r.Kind, r.Ref, deref(r.Title))
	}
	for _, l := range m.Links {
		if l.Kind == "reply-to" {
			continue
		}
		fmt.Printf("  %s %s\n", strings.ReplaceAll(l.Kind, "-", " ")+":", firstOf(deref(l.Snippet), deref(l.Target.Title), l.Target.Kind+" "+l.Target.Ref))
	}
}

func printLink(l magiapi.MessageLink) {
	part := ""
	if l.SpanStart != nil {
		part = fmt.Sprintf(" part %d-%d (%.0f%%)", *l.SpanStart, deref(l.SpanEnd), 100*l.Weight)
	}
	fmt.Printf("%s  %-10s %-14s %s %s%s  by %s, confidence %.2f\n", l.Id, l.State, l.Kind, l.Target.Kind, l.Target.Ref, part, l.Author, l.Confidence)
	if s := deref(l.Snippet); s != "" {
		fmt.Printf("      %q\n", s)
	}
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "..."
	}
	return s
}

func firstOf(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func printTask(t magiapi.Task) { printTaskOutput(t, false) }

// stepOutputLines is how many lines of the output of a failed step the
// task view shows without -full: the end of a build output has the error.
const stepOutputLines = 40

// lastLines gives the last n lines of s, and the number of lines that it
// leaves out.
func lastLines(s string, n int) (string, int) {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n"), 0
	}
	return strings.Join(lines[len(lines)-n:], "\n"), len(lines) - n
}

// printTaskOutput prints the task. A failed step shows the end of its
// output, or all of it with full.
func printTaskOutput(t magiapi.Task, full bool) {
	fmt.Printf("%s  %s\n  status %s, step %s, branch %s\n", t.Id, t.Title, t.Status, t.CurrentStep, deref(t.Branch))
	if t.Status == "waiting" && (t.CurrentStep == "merge-wait" || t.CurrentStep == "rebuild-wait" || t.CurrentStep == "retry-wait") && deref(t.MergeAfter) != "" {
		fmt.Printf("  waits for task %s to reach the default branch\n", deref(t.MergeAfter))
	}
	if u := deref(t.PullRequest); u != "" {
		fmt.Printf("  pull request: %s\n", u)
	}
	if t.WaitingFor != nil {
		fmt.Printf("  waiting for a decision (%s): %s\n", strings.Join(t.Decisions, ", "), *t.WaitingFor)
	}
	if t.Error != nil {
		fmt.Printf("  error: %s\n", *t.Error)
	}
	for _, s := range t.Steps {
		fmt.Printf("  - %-8s %-9s %s\n", s.Step, s.Status, deref(s.Outcome))
		for _, n := range s.Notes {
			fmt.Printf("      %s\n", n)
		}
		if s.Output == nil {
			continue
		}
		// Magi sends the output as plain text (compose.plainText): it has
		// no escape sequences that could control the terminal.
		out, cut := *s.Output, 0
		if !full {
			out, cut = lastLines(out, stepOutputLines)
		}
		if cut > 0 {
			fmt.Printf("      output (the last %d lines; magi task -full %s shows %d more):\n", stepOutputLines, t.Id, cut)
		} else {
			fmt.Printf("      output:\n")
		}
		for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			fmt.Printf("      | %s\n", l)
		}
	}
	for _, r := range t.Refs {
		fmt.Printf("  ref %s %s (%s)\n", r.Kind, r.Ref, deref(r.Title))
	}
}

func audioType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".webm":
		return "audio/webm"
	case ".ogg", ".opus":
		return "audio/ogg"
	case ".mp3":
		return "audio/mpeg"
	}
	return "audio/wav"
}

// rpcMessage returns the message of an RPC error, or "".
func rpcMessage(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return ""
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref[T any](p *T) T {
	var z T
	if p == nil {
		return z
	}
	return *p
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// printKnowledge prints entities with their facts, each fact once.
func printKnowledge(items []magiapi.KnowledgeItem, records []magiapi.KnowledgeRecord) {
	seen := map[string]bool{}
	for _, it := range items {
		fmt.Printf("%s  [%s] %s", it.Id, it.Kind, it.Label)
		if len(it.Aliases) > 0 {
			fmt.Printf(" (%s)", strings.Join(it.Aliases, ", "))
		}
		if it.Summary != "" {
			fmt.Printf(": %s", it.Summary)
		}
		fmt.Println()
		if it.System != nil {
			fmt.Printf("      in %s at %s\n", *it.System, deref(it.Locator))
		}
		for _, f := range it.Facts {
			if seen[f.Id] {
				continue
			}
			seen[f.Id] = true
			other := deref(f.Value)
			if f.Other != nil {
				other = *f.Other
			}
			line := it.Label + " " + f.Relation + " " + other
			switch f.Direction {
			case "in":
				line = other + " " + f.Relation + " " + it.Label
			case "document":
				line = deref(f.Subject) + " " + f.Relation + " " + other
			}
			var notes []string
			if f.Status != "current" {
				notes = append(notes, f.Status)
			}
			if !f.Supported {
				notes = append(notes, "no evidence")
			}
			if f.Stale {
				notes = append(notes, "stale")
			}
			if f.Disputed {
				notes = append(notes, "disputed")
			}
			if !f.Mine {
				notes = append(notes, "not yours")
			}
			if len(notes) > 0 {
				line += "  (" + strings.Join(notes, ", ") + ")"
			}
			fmt.Printf("      %s  %s\n", f.Id, line)
		}
	}
	for _, r := range records {
		fmt.Printf("%s  [%s] %s: %s\n", r.Id, r.Kind, r.Title, r.Summary)
	}
}

// gatewayTimeout: a gateway ended the call (502, 503, 504) or the
// connection broke (an edge proxy resets a long call); the server can still
// be at work, and the import skips what it has.
func gatewayTimeout(err error) bool {
	m := err.Error()
	for _, w := range []string{"rpc 504", "rpc 502", "rpc 503", "rpc 520", "rpc 521", "rpc 522", "rpc 523", "rpc 524", "connection reset", "EOF", "broken pipe", "timeout"} {
		if strings.Contains(m, w) {
			return true
		}
	}
	return false
}
