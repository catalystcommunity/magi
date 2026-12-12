package compose

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
)

// feedConv is the conversation service of the notices, with the devices
// of the people and the notices of each persona.
type feedConv struct {
	*noticeConv
	devices []conversationapi.Device
	// listed is the persona of the last list-notices request.
	listed *string
}

func (c *feedConv) ListDevices(context.Context, conversationapi.ListDevicesRequest) (conversationapi.ListDevicesResponse, error) {
	return conversationapi.ListDevicesResponse{Devices: c.devices}, nil
}

// GetPersona finds no persona: the feed has none.
func (c *feedConv) GetPersona(_ context.Context, r conversationapi.GetPersonaRequest) (conversationapi.Persona, error) {
	return conversationapi.Persona{}, rpc.NotFound("no persona %s", r.Id)
}

func (c *feedConv) ListNotices(_ context.Context, r conversationapi.ListNoticesRequest) (conversationapi.ListNoticesResponse, error) {
	c.mu.Lock()
	c.listed = r.Persona
	c.mu.Unlock()
	out := conversationapi.ListNoticesResponse{Notices: []conversationapi.Notice{}}
	for _, n := range c.sent() {
		if deref(r.Persona) == "" || n.Persona == deref(r.Persona) {
			out.Notices = append(out.Notices, n)
		}
	}
	return out, nil
}

// An app update needs no action: a low entry of the system feed of the
// person of each phone with an older build, not a notice of
// persona:engineering.
func TestAppReleaseIsAnEntryOfTheFeed(t *testing.T) {
	person := "user:kim@example.local"
	conv := &feedConv{noticeConv: &noticeConv{}, devices: []conversationapi.Device{
		{Id: "phone-old", Person: person, Kind: "phone", Name: "Pixel", AppBuild: ptr(uint64(40))},
		{Id: "phone-new", Person: person, Kind: "phone", Name: "Other", AppBuild: ptr(uint64(50))},
	}}
	sys, _, _ := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(conv)})
	sys.announceAppRelease(context.Background(), magiapi.AppRelease{VersionCode: 50, VersionName: "0.1.0-new"})
	got := conv.sent()
	if len(got) != 1 {
		t.Fatalf("notices = %+v", got)
	}
	if n := got[0]; !conv.fromFeed(n) || n.Urgency != "low" || n.Title != "App update" || !strings.Contains(n.Text, "0.1.0-new") {
		t.Fatalf("notice = %+v", n)
	}
}

// The system feed is read-only: say refuses it, through the transport.
// list-notices with persona gives only the notices of the feed.
func TestSystemFeedThroughTheTransport(t *testing.T) {
	admin := "user:admin@example.local"
	conv := &feedConv{noticeConv: &noticeConv{}}
	sys, mc, as := adminEnv(t, Config{Admins: []string{admin}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(conv)})
	_, err := mc.Say(as(admin), magiapi.SayRequest{Persona: ptr(SystemFeed), Text: ptr("Why did the queue fail?")})
	if rpc.CodeOf(err) != http.StatusBadRequest {
		t.Fatalf("say in the feed: %v, want 400", err)
	}
	if len(conv.sent()) != 0 {
		t.Fatalf("notices after say = %+v", conv.sent())
	}

	ctx := context.Background()
	if err := sys.callNotice(ctx, admin, callNotice{title: "A part of Magi is not healthy", urgency: "high", text: "The queue fails."}); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.sendNotice(ctx, noticeReq{owner: admin, persona: Engineering, urgency: "normal", title: "Site down", text: "The shop fails."}); err != nil {
		t.Fatal(err)
	}
	res, err := mc.ListNotices(as(admin), magiapi.ListNoticesRequest{Persona: ptr(SystemFeed)})
	if err != nil {
		t.Fatal(err)
	}
	if deref(conv.listed) != SystemFeed || len(res.Notices) != 1 || res.Notices[0].Persona != SystemFeed || res.Notices[0].Urgency != "high" {
		t.Fatalf("notices of the feed = %+v (persona of the request %q)", res.Notices, deref(conv.listed))
	}
	if all, err := mc.ListNotices(as(admin), magiapi.ListNoticesRequest{}); err != nil || len(all.Notices) != 2 {
		t.Fatalf("all notices = %+v, %v", all, err)
	}
}
