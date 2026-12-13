package compose

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/magi/model"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
)

// withLossClass gives subject the loss class for the test.
func withLossClass(t *testing.T, subject, class string) {
	t.Helper()
	old, had := lossClasses[subject]
	lossClasses[subject] = class
	t.Cleanup(func() {
		if had {
			lossClasses[subject] = old
		} else {
			delete(lossClasses, subject)
		}
	})
}

// The most specific key wins: the longest key that is a start of the
// subject, in each order of the keys.
func TestLossClassLongestKey(t *testing.T) {
	for _, keys := range [][2]string{{"service/app", "service/apple"}, {"service/apple", "service/app"}} {
		classes := map[string]string{}
		classes[keys[0]] = map[string]string{"service/app": "high", "service/apple": "page"}[keys[0]]
		classes[keys[1]] = map[string]string{"service/app": "high", "service/apple": "page"}[keys[1]]
		// A map has no fixed order: try it many times.
		for range 50 {
			if c := lossClass(classes, "service/apples"); c != "page" {
				t.Fatalf("keys %q: service/apples = %s, want page", keys, c)
			}
			if c := lossClass(classes, "service/appl"); c != "high" {
				t.Fatalf("keys %q: service/appl = %s, want high", keys, c)
			}
		}
	}
	if c := lossClass(map[string]string{"service/": "page"}, "thing/new"); c != "high" {
		t.Fatalf("a subject with no key = %s, want high", c)
	}
}

// Each part and each role of Magi has a declared class, and today it is
// "high". The urgency of one notice for many losses is the highest class.
func TestLossClassesOfMagi(t *testing.T) {
	if len(lossClasses) == 0 {
		t.Fatal("no loss classes")
	}
	for _, k := range []string{"service/", "database/", "queue/", "inference/", "role/"} {
		if c, ok := lossClasses[k]; !ok || c != "high" {
			t.Errorf("loss class of %s = %q (declared %v), want high", k, c, ok)
		}
	}
	for k, c := range lossClasses {
		if c != "high" && c != "page" {
			t.Errorf("loss class of %s = %q: a loss is page or high", k, c)
		}
	}
	withLossClass(t, "service/security-watch", "page")
	if u := lossUrgency("service/web", "service/security-watch"); u != "page" {
		t.Fatalf("urgency of two losses = %s, want page", u)
	}
	if u := lossUrgency("service/web", "queue/magi.persona"); u != "high" {
		t.Fatalf("urgency of two losses = %s, want high", u)
	}
}

// The urgency of each kind of incident of the release watch: a loss has
// the class of its part, and a thing that happened is low.
func TestIncidentUrgency(t *testing.T) {
	withLossClass(t, "service/security-watch", "page")
	for _, c := range []struct{ kind, subject, want string }{
		{"unhealthy", "service/web", "high"},
		{"unhealthy", "service/security-watch", "page"},
		{"unhealthy", "database/db-1", "high"},
		{"a-new-kind", "service/security-watch", "page"},
		{"failover", "database/db-2", "low"},
		{"restarted", "service/security-watch", "low"},
		{"recovered", "service/security-watch", "low"},
	} {
		if got := incidentUrgency(releaseapi.Incident{Kind: c.kind, Subject: c.subject}); got != c.want {
			t.Errorf("%s of %s = %s, want %s", c.kind, c.subject, got, c.want)
		}
	}
}

// A part with the class "page" is lost, and the rules and the health model
// cannot repair it: the admin gets a page in the system feed, through the
// conversation service, on the device. persona:engineering gets nothing.
// The recovery is a low entry of the feed.
func TestLostPagePartSendsAPage(t *testing.T) {
	withLossClass(t, "service/security-watch", "page")
	s := turnSystem(t)
	rel := &healthRelease{log: "open /var/lib/feed/state: input/output error\n"}
	rs := &rpc.Server{Verifier: testVerifier}
	rs.Register("ReleaseService", releaseapi.ReleaseServiceOps(rel))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	s.Release = releaseapi.NewReleaseClient(rpc.NewClient(hs.URL, nil))
	admin := "user:page-admin@example.local"
	s.Cfg.Admins = []string{admin}
	s.Model = &schemaModel{reply: func([]model.Message) string {
		return `{"cause":"The volume of the feed has an input/output error.","action":"person","why":"Data can be lost."}`
	}}
	ctx := s.AsService(context.Background())
	tok, err := testIssuer.Issue(authn.Principal{Subject: admin, Kind: authn.KindUser}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	asAdmin := rpc.WithToken(context.Background(), tok)
	if _, err := s.Conversation.PutDevice(asAdmin, conversationapi.PutDeviceRequest{Id: "phone-page-1", Kind: "phone", Name: "Pixel", Can: []string{"notify"}}); err != nil {
		t.Fatal(err)
	}
	now := nowMs()
	rel.incidents = []releaseapi.Incident{
		{Seq: 1, Kind: "unhealthy", Subject: "service/security-watch", Message: "Service security-watch is still not ready 10 minutes after its restart.", AtMs: now - 2000},
	}
	if after := s.healthIncidents(ctx, 0, s.incidentNotice); after != 1 {
		t.Fatalf("after = %d", after)
	}
	if len(rel.did) != 0 {
		t.Fatalf("Magi acted: %q", rel.did)
	}
	feed, err := s.Conversation.ListNotices(ctx, conversationapi.ListNoticesRequest{Person: ptr(admin), Persona: ptr(SystemFeed)})
	if err != nil || len(feed.Notices) != 1 {
		t.Fatalf("notices of the feed: %+v %v", feed, err)
	}
	n := feed.Notices[0]
	if n.Urgency != "page" || n.Title != "A part of Magi is not healthy" || !strings.Contains(n.Text, "a person must look at it") {
		t.Fatalf("notice = %+v", n)
	}
	got, err := s.Conversation.WaitNotices(asAdmin, conversationapi.WaitNoticesRequest{Device: "phone-page-1"})
	if err != nil || len(got.Notices) != 1 || got.Notices[0].Id != n.Id || got.Notices[0].Urgency != "page" {
		t.Fatalf("the device got %+v, %v", got, err)
	}
	if eng, err := s.Conversation.ListNotices(ctx, conversationapi.ListNoticesRequest{Person: ptr(admin), Persona: ptr(Engineering)}); err != nil || len(eng.Notices) != 0 {
		t.Fatalf("notices of persona:engineering: %+v %v", eng, err)
	}

	rel.incidents = append(rel.incidents, releaseapi.Incident{Seq: 2, Kind: "recovered", Subject: "service/security-watch", Message: "Service security-watch is ready again.", AtMs: now - 1000})
	s.healthIncidents(ctx, 1, s.incidentNotice)
	feed, err = s.Conversation.ListNotices(ctx, conversationapi.ListNoticesRequest{Person: ptr(admin), Persona: ptr(SystemFeed)})
	if err != nil || len(feed.Notices) != 2 || feed.Notices[0].Urgency != "low" || feed.Notices[0].Title != "A part of Magi is healthy again" {
		t.Fatalf("notices of the feed after the recovery: %+v %v", feed, err)
	}
	// No persona answers in the feed, and the person does not write in it.
	st, err := s.Conversation.OpenStream(ctx, conversationapi.OpenStreamRequest{Persona: SystemFeed, Person: ptr(admin)})
	if err != nil {
		t.Fatal(err)
	}
	us, err := s.Conversation.ListUtterances(ctx, conversationapi.ListUtterancesRequest{Stream: st.Id})
	if err != nil || len(us.Utterances) == 0 {
		t.Fatalf("feed: %+v %v", us, err)
	}
	for _, u := range us.Utterances {
		if u.AuthorKind != "system" || u.Author != "magi" {
			t.Fatalf("an utterance of the feed that is not of the system: %+v", u)
		}
	}
}

// A queue with the class "page" fails and Magi cannot repair it: the
// notice of the call watch is a page.
func TestCallWatchPagesForAPagePart(t *testing.T) {
	withLossClass(t, "queue/magi.security", "page")
	sys, _, _ := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, nil)
	set := callClock(sys, time.Now())
	ctx := context.Background()
	var told toldCalls
	sys.noteClaim(ctx, "magi.security", errors.New("rpc 503: claim"))
	sys.noteClaim(ctx, "magi.persona", errors.New("rpc 503: claim"))
	set(3 * time.Minute)
	sys.callRound(ctx, told.tell)
	if told.count() != 1 || told.got[0].urgency != "page" {
		t.Fatalf("notices = %+v", told.got)
	}
}

// A placement incident: a role with no model has the class of the role. A
// "page" goes at once. An incident that ended before its first notice
// happened: a low entry. The first notice of a "high" incident waits until
// the incident is open for repairWait, with a repair or with none.
func TestPlacementNoticeUrgency(t *testing.T) {
	withLossClass(t, "role/security", "page")
	sys, _, _ := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, nil)
	now := time.Now()
	sys.placing.at = now
	sys.placing.incidents = []*placeIncident{
		{subject: "inference/c", since: now.Add(-repairWait + time.Second), roles: []string{"note-taker"}, message: "Inference host c left.", repair: []string{"load notes on b for note-taker"}},
		{subject: "role/security", since: now, roles: []string{"security"}, message: "No GPU model of the decision role security can be placed."},
		{subject: "inference/a", since: now.Add(-time.Minute), roles: []string{"decide"}, message: "Inference host a left.", ended: now, repair: []string{"load dec on b for decide"}},
		{subject: "role/decide.host", since: now.Add(-repairWait), roles: []string{"decide.host"}, message: "No GPU model of the decision role decide.host can be placed."},
	}
	var got []callNotice
	sys.placeNotices(context.Background(), func(_ context.Context, _ string, n callNotice) error {
		got = append(got, n)
		return nil
	})
	// The oldest incident first. The incident of host c waits.
	if len(got) != 3 {
		t.Fatalf("notices = %+v", got)
	}
	for i, want := range []string{"high", "low", "page"} {
		if got[i].urgency != want {
			t.Errorf("notice %d = %+v, want urgency %s", i, got[i], want)
		}
	}
	if got[1].title != "Magi repaired a part of itself" {
		t.Errorf("entry of the repair = %+v", got[1])
	}
	// The incident of host c is open for repairWait: the notice has the
	// class of the role.
	sys.placing.at = now.Add(time.Second)
	got = nil
	sys.placeNotices(context.Background(), func(_ context.Context, _ string, n callNotice) error {
		got = append(got, n)
		return nil
	})
	if len(got) != 1 || got[0].urgency != "high" || !strings.Contains(got[0].text, "Inference host c left.") {
		t.Fatalf("notices after the wait = %+v", got)
	}
}
