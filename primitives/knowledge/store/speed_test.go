package store

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The speed data is 10 times the knowledge of the development installation
// of 2026-12-08 (4,318 entities, 6,164 claims). The labels, summaries, and
// is-a values come from word lists. The links have a long-tail degree:
// the object of a link is a Zipf draw, so the installation ("Magi") has
// thousands of links and most things have one or two.
const (
	speedEntities = 45000
	speedIsa      = 18000
	speedValues   = 6000
	speedLinks    = 36000
)

var (
	speedFirst = strings.Fields(`Dana Alex Sam Jordan Casey Riley Morgan Taylor Jamie Robin Avery Quinn Drew Harper Rowan Emery
		Sage Reese Parker Logan Hayden Kendall Blair Elliot Frankie Mika Noor Priya Mateo Ines Kenji Amara Tomas Leila Omar Freya Arjun Lucia Hugo Selma`)
	speedLast = strings.Fields(`Rivera Chen Okafor Novak Haddad Larsen Moreau Tanaka Silva Kowalski Brennan Duarte Ivanova Mbeki Lindqvist
		Petrov Romero Nakamura Fischer Abbott Castillo Hughes Patel Kim Nguyen Schmidt Rossi Murphy Costa Weber Dubois Jensen Ortiz Flores Reyes Bauer`)
	speedSyllables = strings.Fields(`kes tra vo lun dor ka mi ra zen tal or bi ne fa quo rim sel ta pon gra hel vik mar sto ben lo cri dan
		wy ther gal mo pex ul tor ash fen ri`)
	speedAdjectives = strings.Fields(`small shared old new private public local remote quiet fast simple main backup family home weekly
		monthly open hosted personal secure cheap red blue green silver north south`)
	speedNouns = strings.Fields(`calendar service tool library server cluster forge repository database queue dashboard bot runner
		pipeline script notebook budget garden recipe trip project plan account device router printer camera bike car clinic
		school gym store bank team club band book game app site wiki feed backup monitor sensor`)
	speedPurposes = []string{"the family budget", "photos and videos", "the build of the apps", "the release of the services",
		"notes and plans", "the home network", "the garden beds", "school pickups", "the weekly groceries", "the climbing trips",
		"the band practice", "tax papers", "the job search", "the move to a new house", "the dog and the vet visits",
		"the side project of a friend", "the CI/CD of the team", "the TCP/IP lab", "music and podcasts", "the reading list"}
	speedPlaces = strings.Fields(`Tucson Denver Portland Austin Boise Madison Raleigh Tacoma Eugene Flagstaff Duluth Ithaca`)
	speedKinds  = map[string][]string{
		"person":       {"dentist", "friend", "coworker", "neighbor", "teacher", "doctor", "plumber", "cousin", "coach", "landlord"},
		"system":       {"web service", "CI/CD system", "git forge", "database", "message queue", "Magi component", "home server", "backup system", "chat bot", "monitoring system"},
		"project":      {"side project", "open source project", "Magi project", "home project", "school project", "garden project"},
		"place":        {"clinic", "school", "climbing gym", "office", "park", "store", "restaurant", "library"},
		"organization": {"company", "dental practice", "school district", "bank", "club", "band", "nonprofit"},
		"thing":        {"calendar service", "tool", "device", "book", "game", "app", "car", "bike"},
	}
	speedRelations = strings.Fields(`uses part-of depends-on knows works-at located-in member-of mentions runs-on owns`)
)

// speedNamed are things that the queries name.
var speedNamed = []struct{ kind, label, summary, isa string }{
	{"system", "Magi", "personal assistant system of the household", "assistant"},
	{"system", "Longhouse", "git forge of the team", "git forge"},
	{"system", "Corndogs", "task-state service", "web service"},
	{"system", "Reactorcide", "CI/CD system", "CI/CD system"},
	{"system", "Release Controller", "rolls out new versions of the services", "Magi component"},
	{"thing", "Daybook", "calendar service", "calendar service"},
	{"person", "Dana Rivera", "dentist in Tucson", "dentist"},
}

// speedQueries are the fixed queries of the speed test, by kind.
var speedQueries = []struct{ kind, text string }{
	{"one word", "calendar"},
	{"one word", "dentist"},
	{"one word", "garden"},
	{"two words", "git forge"},
	{"two words", "release controller"},
	{"two words", "backup server"},
	{"name", "Longhouse"},
	{"name", "Dana Rivera"},
	{"name", "Corndogs"},
	{"installation", "magi"},
	{"question", "Which CI should I expect a new repo to use?"},
	{"question", "What database does the calendar project use?"},
	{"no match", "zyxwvq"},
	{"no match", "qqqqqq"},
}

// speedData is a seeded store: a normal principal (an owner of a part of
// the records and a member of two groups) and entities for about and
// neighbors.
type speedData struct {
	st                *Store
	user              Who
	hub, middle, leaf string
}

// seedSpeed fills st with the speed data. It writes the rows with COPY,
// without the triggers, and lets migrate compute the search columns, as at
// the start of an installation with rows of the schema before them.
func seedSpeed(t *testing.T, st *Store) speedData {
	t.Helper()
	if _, err := st.DB.Exec(ctx, `ALTER TABLE entities DISABLE TRIGGER USER; ALTER TABLE claims DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(2026, 12))
	pick := func(v []string) string { return v[r.IntN(len(v))] }
	users := make([]string, 12)
	for i := range users {
		users[i] = fmt.Sprintf("user:p%02d@example.local", i+1)
	}
	groups := map[string][]string{"group:home": users[:3], "group:team": {users[0], users[3], users[4], users[5]}}
	for g, m := range groups {
		if _, err := st.PutGroup(ctx, Who{All: true}, g, g, m, []string{users[0]}); err != nil {
			t.Fatal(err)
		}
	}
	principals, err := st.Principals(ctx, users[0])
	if err != nil {
		t.Fatal(err)
	}
	owners := func() []string {
		switch x := r.Float64(); {
		case x < 0.4:
			return []string{users[0]}
		case x < 0.5:
			return []string{"group:home"}
		default:
			return []string{pick(users[1:])}
		}
	}
	readers := func() []string {
		if r.Float64() < 0.2 {
			return []string{pick([]string{"group:home", "group:team", pick(users)})}
		}
		return []string{}
	}
	now := time.Now().UnixMilli()
	type ent struct {
		id, kind, label, summary string
		aliases, owners, readers []string
	}
	ents := make([]ent, 0, speedEntities)
	cap1 := func(s string) string { return strings.ToUpper(s[:1]) + s[1:] }
	for i, n := range speedNamed {
		ents = append(ents, ent{fmt.Sprintf("ent_speed%06d", i), n.kind, n.label, n.summary, []string{}, []string{users[0]}, []string{"group:home"}})
	}
	kinds := []string{"person", "person", "system", "system", "project", "place", "organization", "thing", "thing", "thing"}
	for i := len(ents); i < speedEntities; i++ {
		e := ent{id: fmt.Sprintf("ent_speed%06d", i), kind: pick(kinds), aliases: []string{}, owners: owners(), readers: readers()}
		switch e.kind {
		case "person":
			e.label = pick(speedFirst) + " " + pick(speedLast)
			e.summary = pick(speedKinds["person"]) + " from " + pick(speedPlaces)
		case "system", "project":
			name := ""
			for range 2 + r.IntN(2) {
				name += pick(speedSyllables)
			}
			e.label = cap1(name)
			e.summary = pick(speedAdjectives) + " " + pick(speedNouns) + " for " + pick(speedPurposes)
		case "place":
			e.label = cap1(pick(speedAdjectives)) + " " + cap1(pick(speedNouns))
			e.summary = pick(speedKinds["place"]) + " in " + pick(speedPlaces)
		case "organization":
			e.label = pick(speedLast) + " " + cap1(pick(speedNouns))
			e.summary = pick(speedKinds["organization"]) + " in " + pick(speedPlaces)
		default:
			e.label = cap1(pick(speedNouns)) + " " + pick(speedNouns) + fmt.Sprintf(" %d", i%997)
			e.summary = pick(speedNouns) + " " + pick(speedNouns) + " from " + pick(speedPurposes)
		}
		// The installation is in many summaries: the word of the
		// installation matches thousands of things.
		if r.Float64() < 0.1 {
			e.summary += ", part of Magi"
		}
		if r.Float64() < 0.05 {
			e.aliases = []string{strings.ToLower(e.label[:min(len(e.label), 6)])}
		}
		ents = append(ents, e)
	}
	if _, err := st.DB.CopyFrom(ctx, pgx.Identifier{"entities"},
		[]string{"id", "kind", "label", "aliases", "summary", "owners", "readers", "confidence", "created_ms", "updated_ms"},
		pgx.CopyFromSlice(len(ents), func(i int) ([]any, error) {
			e := ents[i]
			at := now - int64(len(ents)-i)*60000
			return []any{e.id, e.kind, e.label, e.aliases, e.summary, e.owners, e.readers, 1.0, at, at}, nil
		})); err != nil {
		t.Fatal(err)
	}

	type claim struct {
		subject, relation string
		object, value     *string
	}
	claims := make([]claim, 0, speedIsa+speedValues+speedLinks)
	for i, n := range speedNamed {
		v := n.isa
		claims = append(claims, claim{subject: ents[i].id, relation: "is-a", value: &v})
	}
	for len(claims) < speedIsa {
		e := ents[len(speedNamed)+r.IntN(len(ents)-len(speedNamed))]
		v := pick(speedKinds[e.kind])
		claims = append(claims, claim{subject: e.id, relation: "is-a", value: &v})
	}
	for range speedValues {
		v := pick([]string{"Go", "Rust", "Python", "TypeScript"})
		rel := "written-in"
		if r.Float64() < 0.3 {
			rel, v = "source-at", "https://git.example.local/team/"+strings.ToLower(pick(speedSyllables)+pick(speedSyllables))
		}
		claims = append(claims, claim{subject: ents[r.IntN(len(ents))].id, relation: rel, value: &v})
	}
	// The popularity rank of each entity: rank 0 is Magi, the others are
	// in a random order. Zipf with s = 1.1 gives Magi about 4,000 links.
	rank := r.Perm(len(ents) - 1)
	zipf := rand.NewZipf(r, 1.1, 1, uint64(len(ents)-1))
	for range speedLinks {
		k := int(zipf.Uint64())
		o := 0
		if k > 0 {
			o = rank[k-1] + 1
		}
		s := r.IntN(len(ents))
		if s == o {
			continue
		}
		claims = append(claims, claim{subject: ents[s].id, relation: pick(speedRelations), object: &ents[o].id})
	}
	byID := map[string]int{}
	for i, e := range ents {
		byID[e.id] = i
	}
	if _, err := st.DB.CopyFrom(ctx, pgx.Identifier{"claims"},
		[]string{"id", "subject", "relation", "object", "value", "valid_from_ms", "valid_to_ms", "status", "confidence", "owners", "readers", "created_ms", "updated_ms"},
		pgx.CopyFromSlice(len(claims), func(i int) ([]any, error) {
			c := claims[i]
			e := ents[byID[c.subject]]
			at := now - int64(len(claims)-i)*45000
			status, to := "current", (*int64)(nil)
			switch x := r.Float64(); {
			case x < 0.04:
				status, to = "ended", &at
			case x < 0.06:
				status = "retracted"
			}
			return []any{fmt.Sprintf("clm_speed%06d", i), c.subject, c.relation, c.object, c.value, nil, to, status, 1.0, e.owners, e.readers, at, at}, nil
		})); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(ctx, `UPDATE entities SET links = NULL, describe = NULL;
		ALTER TABLE entities ENABLE TRIGGER USER; ALTER TABLE claims ENABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if err := st.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(ctx, "VACUUM ANALYZE"); err != nil {
		t.Fatal(err)
	}
	d := speedData{st: st, user: Who{Subject: users[0], Principals: principals}, hub: ents[0].id, middle: ents[4].id}
	for _, e := range ents[speedEntities/2:] {
		if slices.Equal(e.owners, []string{users[0]}) {
			d.leaf = e.id
			break
		}
	}
	return d
}

// speedResult is the p50 and the p95 of one kind of call.
type speedResult struct {
	kind, access string
	p50, p95     time.Duration
	n            int
}

// measureSpeed runs each query of speedQueries rounds times, as the
// normal principal and with all, and about and neighbors (depth 3, limit
// 100) of three entities. The first round warms the caches and does not
// count.
func measureSpeed(t *testing.T, d speedData, rounds int) []speedResult {
	t.Helper()
	times := map[[2]string][]time.Duration{}
	var order [][2]string
	add := func(kind, access string, f func() error) {
		t.Helper()
		start := time.Now()
		if err := f(); err != nil {
			t.Fatalf("%s (%s): %v", kind, access, err)
		}
		k := [2]string{kind, access}
		if _, ok := times[k]; !ok {
			order = append(order, k)
		}
		times[k] = append(times[k], time.Since(start))
	}
	ids := []string{d.hub, d.middle, d.leaf}
	for round := range rounds + 1 {
		for _, a := range []struct {
			name string
			w    Who
		}{{"all", Who{All: true}}, {"user", d.user}} {
			for _, q := range speedQueries {
				add("search: "+q.kind, a.name, func() error {
					_, err := d.st.Search(ctx, a.w, SearchInput{Text: q.text, Limit: 20})
					return err
				})
			}
			for _, id := range ids {
				add("about", a.name, func() error { _, err := d.st.About(ctx, a.w, id, nil, true); return err })
				add("neighbors depth 3", a.name, func() error { _, err := d.st.Neighbors(ctx, a.w, id, "", 3, 100); return err })
			}
		}
		if round == 0 {
			clear(times)
			order = nil
		}
	}
	var out []speedResult
	for _, k := range order {
		v := slices.Clone(times[k])
		slices.Sort(v)
		at := func(p float64) time.Duration { return v[min(len(v)-1, int(p*float64(len(v))))] }
		out = append(out, speedResult{k[0], k[1], at(0.5), at(0.95), len(v)})
	}
	return out
}

// TestSearchSpeed fails when a change makes search, about, or neighbors
// slow again at 10 times the data of the development installation. The
// limit is generous (the goal is 50 ms for search and 20 ms for about and
// neighbors), so that a slow test machine does not fail it.
func TestSearchSpeed(t *testing.T) {
	d := seedSpeed(t, testDB(t))
	for _, r := range measureSpeed(t, d, 5) {
		t.Logf("%-24s %-4s p50 %6.1f ms  p95 %6.1f ms", r.kind, r.access, ms(r.p50), ms(r.p95))
		if r.p95 > 200*time.Millisecond {
			t.Errorf("%s (%s): p95 %v, want under 200 ms", r.kind, r.access, r.p95)
		}
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
