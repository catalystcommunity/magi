package compose

import (
	"context"
	"errors"
	"fmt"
	csilrpc "github.com/catalystcommunity/csilgen/transports/go"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	cal "github.com/catalystcommunity/catalystcal/clients/go"
	lh "github.com/catalystcommunity/longhouse/clients/go"
)

func TestContentWords(t *testing.T) {
	for in, want := range map[string][]string{
		"When's my next dentist appointment?":                   {"dentist"},
		"Who did I use to have one-on-ones with on Wednesdays?": {"use", "1:1", "wednesday"},
		"Is the kitchen remodel still on budget?":               {"kitchen", "remodel", "budget"},
		"What's on Alex's calendar while Alex is in Chicago?":   {"alex", "chicago"},
		"When is the final kitchen inspection?":                 {"final", "kitchen", "inspection"},
	} {
		if got := contentWords(in); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestRepeatRule(t *testing.T) {
	loc, _ := time.LoadLocation("America/Denver")
	for in, want := range map[[2]string]string{
		{"weekly", ""}:                  "FREQ=WEEKLY",
		{"every 2 weeks", "2026-12-31"}: "FREQ=WEEKLY;INTERVAL=2;UNTIL=20270101T065959Z",
		{"FREQ=MONTHLY;BYDAY=1SU", ""}:  "FREQ=MONTHLY;BYDAY=1SU",
		{"RRULE:FREQ=YEARLY", ""}:       "FREQ=YEARLY",
	} {
		got, err := repeatRule(in[0], in[1], loc)
		if err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	if _, err := repeatRule("whenever", "", loc); err == nil {
		t.Error("whenever: no error")
	}
}

func TestAllDayText(t *testing.T) {
	one := cal.Occurrence{Event: cal.Event{AllDay: ptr(true)}, Start: "2026-09-27T00:00:00Z", End: "2026-09-28T00:00:00Z"}
	if got := allDayText(one); got != "Sun 2026-09-27 all day" {
		t.Errorf("one day: %q", got)
	}
	trip := cal.Occurrence{Event: cal.Event{AllDay: ptr(true)}, Start: "2026-11-16T00:00:00Z", End: "2026-11-19T00:00:00Z"}
	if got := allDayText(trip); got != "Mon 2026-11-16 to Wed 2026-11-18 all day" {
		t.Errorf("trip: %q", got)
	}
}

func TestDaysIn(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 11, 9, 10, 0, 0, 0, loc) // a Monday
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, loc) }
	for text, want := range map[string][]time.Time{
		"Is anything on Alex's calendar on Friday November 13?": {day(11, 13)},
		"What's on 2026-11-20?":                                 {day(11, 20)},
		"What do I have tomorrow?":                              {day(11, 10)},
		"What's on Saturday?":                                   {day(11, 14)},
		"Lunch on 3 December":                                   {day(12, 3)},
		"Who's Ruby's coach?":                                   nil,
	} {
		got := daysIn(text, now, loc)
		if len(got) != len(want) {
			t.Errorf("%q: %v", text, got)
			continue
		}
		for i := range got {
			if !got[i].Equal(want[i]) {
				t.Errorf("%q: %v", text, got)
			}
		}
	}
}

func TestDescribeTaskTimes(t *testing.T) {
	loc, _ := time.LoadLocation("America/Denver")
	due := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	updated := time.Date(2026, 11, 10, 3, 0, 0, 0, time.UTC)
	status := lh.TaskStatusOpen
	tag := "home"
	desc := "Call the shop\ntoday"
	tk := lh.Task{
		Title:         "Order tile",
		TaskId:        lh.TaskID("t1"),
		Status:        &status,
		DueAt:         &due,
		UpdatedAt:     updated,
		OwnerMemberId: lh.MemberID("m1"),
		Assignees:     []lh.MemberID{"m2"},
		Tag:           &tag,
		Description:   &desc,
	}
	h := lhHouse{members: map[lh.MemberID]string{"m2": "Alex"}}
	projects := map[lh.TaskID][]string{"t1": {"Kitchen"}}
	got := (&System{Cfg: Config{TimeZone: loc}}).describeTask(tk, h, projects)
	want := "Order tile [open] due Fri 2026-11-20 17:00 for Alex in Kitchen #home id t1 updated 2026-11-09\n  Call the shop today"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// UTC format must fail (different day)
	utcDue := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	utcUpdated := time.Date(2026, 11, 10, 3, 0, 0, 0, time.UTC)
	tkUTC := tk
	tkUTC.DueAt = &utcDue
	tkUTC.UpdatedAt = utcUpdated
	gotUTC := (&System{Cfg: Config{TimeZone: time.UTC}}).describeTask(tkUTC, h, projects)
	if gotUTC == want {
		t.Error("UTC format must differ from local")
	}
}

func TestLhDue(t *testing.T) {
	loc, _ := time.LoadLocation("America/Denver")
	// Date alone: midnight local = 17:00 UTC next day
	d, err := lhDue("2026-11-20", loc)
	if err != nil {
		t.Fatalf("2026-11-20: %v", err)
	}
	want := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	if !d.Equal(want) {
		t.Errorf("2026-11-20: %v, want %v", d, want)
	}
	// Date with time
	d, err = lhDue("2026-11-20 09:30", loc)
	if err != nil {
		t.Fatalf("2026-11-20 09:30: %v", err)
	}
	want = time.Date(2026, 11, 20, 16, 30, 0, 0, time.UTC)
	if !d.Equal(want) {
		t.Errorf("2026-11-20 09:30: %v, want %v", d, want)
	}
	// Invalid input
	if _, err := lhDue("soon", loc); err == nil {
		t.Error("soon: no error")
	} else if got := err.Error(); got != `due: "soon" is not YYYY-MM-DD or YYYY-MM-DD HH:MM` {
		t.Errorf("soon: %q", got)
	}
}

func TestTimeMs(t *testing.T) {
	if got := timeMs(time.Time{}); got != 0 {
		t.Errorf("zero time: %d, want 0", got)
	}
	want := int64(1796083200000)
	if got := timeMs(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); got != want {
		t.Errorf("2026-12-01 UTC: %d, want %d", got, want)
	}
}

// A refresh that Longhouse refuses with 401 means that the session is
// gone, in the two forms in which the error can come.
func TestLonghouseSessionGone(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"the transport, 401":      {fmt.Errorf("longhouse: %w", &cal.ClientError{Code: 401, Message: "session revoked"}), true},
		"the transport, 503":      {&cal.ClientError{Code: 503, Message: "try again"}, false},
		"an error arm, 401":       {&lh.RPCApplicationError[lh.ServiceError]{Value: lh.ServiceError{Code: 401, Message: "session revoked"}}, true},
		"an error arm, 403":       {&lh.RPCApplicationError[lh.ServiceError]{Value: lh.ServiceError{Code: 403, Message: "no"}}, false},
		"an error of the network": {errors.New("connection refused"), false},
	} {
		if got := lhGone(c.err); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// The start of a Longhouse connection needs no session of the person: the
// call goes to Longhouse with no bearer, and it does not ask the identity
// service for a credential.
func TestLonghouseConnectNeedsNoSession(t *testing.T) {
	var paths, auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths, auth = append(paths, r.URL.Path), append(auth, r.Header.Get("Authorization"))
		http.Error(w, "no", http.StatusTeapot)
	}))
	defer srv.Close()
	// No System: a look for a credential would stop the test.
	l := &Longhouse{URL: srv.URL, HTTP: srv.Client()}
	_, err := l.connect(context.Background(), "user:a@example.local")
	var nc errNotConnected
	if err == nil || errors.As(err, &nc) || len(paths) != 1 || auth[0] != "" {
		t.Fatalf("err = %v, requests %v, bearer %q", err, paths, auth)
	}
}

type countTokens struct {
	n       int
	dropped []string
}

func (c *countTokens) Token(context.Context) (string, error) {
	c.n++
	return fmt.Sprintf("tok%d", c.n), nil
}
func (c *countTokens) Invalidate(t string) { c.dropped = append(c.dropped, t) }

// The transport gives the client the variant of a reply. A ServiceError
// and a status of the transport are errors with an HTTP code. A bearer
// that Longhouse refuses is dropped, and the call runs one more time.
func TestLonghouseTransport(t *testing.T) {
	var bearers []string
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearers = append(bearers, r.Header.Get("Authorization"))
		resp := csilrpc.NewRpcResponseOk("EmptyResponse", []byte{0xa0})
		switch {
		case r.URL.Path != "/api/csil/v1/rpc":
			http.NotFound(w, r)
			return
		case down:
			resp = csilrpc.NewRpcResponseTransportError(csilrpc.StatusUnavailable, "the database is away")
		case r.Header.Get("Authorization") == "Bearer tok1":
			se, err := lh.EncodeServiceError(lh.ServiceError{Code: 401, Message: "the token is expired"})
			if err != nil {
				t.Error(err)
			}
			resp = csilrpc.NewRpcResponseOk("ServiceError", se)
		}
		b, err := resp.Encode()
		if err != nil {
			t.Error(err)
		}
		w.Write(b)
	}))
	defer srv.Close()
	toks := &countTokens{}
	tr := &lhTransport{tokens: toks, HTTP: srv.Client(), URL: srv.URL + "/"}
	reply, err := tr.CallReply(context.Background(), "AuthService", "logout", []byte{0xa0})
	if err != nil || reply.Variant == nil || *reply.Variant != "EmptyResponse" || len(reply.Payload) != 1 {
		t.Fatalf("reply = %+v, %v", reply, err)
	}
	if !slices.Equal(bearers, []string{"Bearer tok1", "Bearer tok2"}) || !slices.Equal(toks.dropped, []string{"tok1"}) {
		t.Fatalf("bearers %v, dropped %v", bearers, toks.dropped)
	}
	down = true
	_, err = tr.Call(context.Background(), "AuthService", "logout", []byte{0xa0})
	var ce *cal.ClientError
	if !errors.As(err, &ce) || ce.Code != http.StatusServiceUnavailable || ce.Message != "the database is away" || lhGone(err) {
		t.Fatalf("err = %v", err)
	}
	// A call with no bearer source sends none.
	down, bearers = false, nil
	if _, err := (&lhTransport{HTTP: srv.Client(), URL: srv.URL}).Call(context.Background(), "AuthService", "begin-cli-login", []byte{0xa0}); err != nil || bearers[0] != "" {
		t.Fatalf("public call: %v, bearers %v", err, bearers)
	}
}
