package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"

	api "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// SearchInput is a validated search request.
type SearchInput struct {
	Text           string
	Types          []string
	Kind, Relation string
	At             *uint64
	IncludeEnded   bool
	Limit          int
}

var word = regexp.MustCompile(`[\p{L}\p{N}]+`)

// orQuery is a tsquery text that matches any of the words of text. A word
// of three or more letters also matches as a prefix ("vet" finds
// "veterinarian").
func orQuery(text string) string {
	ws := word.FindAllString(strings.ToLower(text), 32)
	for i, w := range ws {
		if len([]rune(w)) >= 3 {
			ws[i] = w + ":*"
		}
	}
	return strings.Join(ws, " | ")
}

// claimTime is the SQL condition on the time and status of claims c.
func (s *Store) claimTime(at *uint64, includeEnded bool, args *[]any) string {
	switch {
	case at != nil:
		*args = append(*args, *at)
		n := len(*args)
		return fmt.Sprintf(`c.status IN ('current', 'ended') AND (c.valid_from_ms IS NULL OR c.valid_from_ms <= $%d) AND (c.valid_to_ms IS NULL OR c.valid_to_ms > $%d)`, n, n)
	case includeEnded:
		return `c.status IN ('current', 'ended')`
	}
	*args = append(*args, s.now())
	return fmt.Sprintf(`c.status = 'current' AND (c.valid_to_ms IS NULL OR c.valid_to_ms > $%d)`, len(*args))
}

// isaClaims are the current is-a claims of entity e that the caller can
// read ($ISAVIS): what the entity is ("forum for communities").
const isaClaims = `FROM claims c WHERE c.subject = e.id AND c.relation = 'is-a' AND c.status = 'current' AND $ISAVIS`

// entityScore ranks an entity for the words of a question. A label that
// is similar to a part of the text adds up to 2: a whole name ("Corndogs")
// adds 2, and a short label that shares one word adds almost as much
// ("CLI", "GitHub" for "git"). ts_rank of a summary match adds only 0 to
// 0.1. Thus each word of the question ($WORDS, one tsquery each) that the
// summary or the is-a claims contain adds 1.5: two describing words ("git
// forge") rank above a label that shares one word.
//
// A label of 4 or more letters that is whole words of the question names
// the thing ("Corndogs", "Dr. Chen"). It adds 3 + 1.5 for each word of the
// question: more than the description and the label parts of any other
// entity can add, so the named thing comes first also when the summary of
// an other thing holds many words of the question. A shorter label ("CLI")
// is often a common word, so it does not get this part.
//
// The link part puts the thing of the person before one-off mentions. Many
// mentions can share the words of the thing of the person, and they can
// have one more word of the question ("calendar service from a friend's side
// project" for "the calendar project"). But a question about "the calendar
// project" means the thing of the person, and that thing has many links to
// the other things of the person. Thus each entity adds min(ln(L), 2), where
// L is the count of current claims that the caller can read and that link
// the entity to a different entity. A value is not a link: its object is
// NULL, so "c.object <> c.subject" is not true. A mention has one link
// (written-in a language), and ln(1) is 0. Six links add 1.79: more than one
// more word of the description (1.5) and the small label and rank parts
// that a mention can get from it. The limit of 2 keeps two more words of
// the description (3) and the name part above the link part.
//
// The review gave min(ln(1 + L), 2). This code does not use it, because
// with it the mentions also get a link part: ln(2) = 0.69 for one link.
// Then the lead of six links is 1.95 - 0.69 = 1.26, less than the one more
// word of a mention (1.5), and the mentions fill the results. ln(L) counts
// only the links after the first. A person must accept this change of the
// rule (TestSearchLinkPart pins it).
//
// The description part also has the parts of the words with a slash
// (withSlashParts): "CI" is a word of the description "CI/CD system".
//
// The score uses two columns that the store keeps (schema.sql): describe,
// the description of all owners, and links, the count of current links of
// all owners. describe is the description for a caller that can read all
// is-a claims of the entity. Else describeVisible computes the description
// of the claims that the caller can read, as before. The link part counts
// at most 8 links: ln(8) is more than the limit 2. An entity with links 0
// or 1 has the link part 0 for each caller, because a caller sees at most
// links current links.
//
// A label of one word gets the label part and the name part times the
// weight of that word in the store (iw, questionWords), when the word is a
// word of the question. A common word ("list", "Solid", "Catalyst") is the
// label of many one-off things, and the name part of each one filled the
// items of a question that had the word once (2026-12-28: "solid input
// loses focus each keystroke in a list" gave "solid()", "list", and
// "Solid"). A rare word ("Contour", "5433") keeps almost all of it. A label
// of more words ("Dr. Chen", "tools.sh") keeps the whole part: the words
// together are rare.
//
// A document gets documentPart for its label, summary, and facts. The
// label and the summary are its search text (e.search).
//
// p is one row with the query (q), the text in lower case (t), the text as
// words with a space before and after each word (n), and the distinct
// tsqueries of the words (ws). $DESCCOUNT is the count of the ws that the
// description d.v matches (descCount).
var entityScore = `ts_rank(e.search, p.q)
	+ CASE WHEN e.links <= 1 THEN 0 ELSE least(ln(greatest(1, (SELECT count(*) FROM (
		SELECT 1 FROM claims c WHERE c.subject = e.id AND c.object <> e.id AND $LINKTIME AND $ISAVIS
		UNION ALL SELECT 1 FROM claims c WHERE c.object = e.id AND c.subject <> e.id AND $LINKTIME AND $ISAVIS
		LIMIT 8) l))), 2.0) END
	+ (SELECT l.w * (CASE WHEN length(e.label) >= 3 THEN 2 * word_similarity(lower(e.label), p.t) ELSE 0 END
		+ CASE WHEN length(l.n) >= 4 AND position(' ' || l.n || ' ' IN p.n) > 0 THEN 3 + 1.5 * cardinality($WORDS::text[]) ELSE 0 END)
		FROM (SELECT l0.n, ` + strings.ReplaceAll(nameWeight, "$NAME", "l0.n") + ` w FROM (SELECT ` + nameLabel + ` n) l0) l)
	+ 1.5 * (SELECT $DESCCOUNT FROM (SELECT $DESCRIBE v) d)
	+ CASE WHEN e.kind = 'document' THEN (SELECT ` + strings.NewReplacer("$DOCTEXT", "d.v", "$FIELDTEXT", "e.search", "$DOCLEN", "d.n").Replace(documentPart) + `
		FROM (SELECT e.search || coalesce(to_tsvector('english', string_agg(c.search_text, ' ')), ''::tsvector) v, ` + documentLength + ` n ` + visibleFacts + `) d) ELSE 0 END`

// visibleFacts selects the facts of document e that are current and that
// the caller can read (claims c).
var visibleFacts = `FROM claims c WHERE ` + strings.ReplaceAll(documentFact, "$DOC", "e.id") + ` AND $LINKTIME AND $ISAVIS`

// documentLength is the length of document e for the length norm of
// documentPart: the lexemes of its search text and of each fact
// (visibleFacts). The score of a document and the mean length (dl in
// entityQuery) must use the same measure. It adds the stored lengths and
// does not make a tsvector of all facts of each document for the mean.
const documentLength = `length(e.search) + coalesce(sum(length(c.search)), 0)`

// documentFact is the SQL condition that claim c is a fact of the document
// $DOC: evidence of c points to a current import episode that names the
// document. The import of a document makes such an episode, and its facts
// are on the things of the document, not on the document entity
// (docs/knowledge.md, "Documents").
const documentFact = `c.id IN (SELECT v.subject FROM evidence v JOIN episodes ep ON ep.id = v.ref WHERE v.ref_kind = 'episode' AND NOT v.retracted
	AND ep.kind = 'import' AND ep.status = 'current' AND ep.entities @> ARRAY[$DOC])`

// documentPart ranks a document or a procedure by the match of the whole
// question against its text ($DOCTEXT): for a document its label, summary,
// and facts; for a procedure its name, goal, and steps. k is the count of
// the words of the question (p.ws) in the text, and s the sum of their
// weights (iw), each times its BM25 part g. The part is 1.5 s, and with 2
// or more words also (3 + 1.5 n) min(1, s / 2), with n the count of the
// words of the question. That is the name part of entityScore times
// min(1, s / 2): two rare words of the question name the document as a
// whole label names a thing. A thing whose label is one common word gets
// its name part times the weight of the word, so a document with several
// words of the question is before it. Before this part, a document ranked
// only by its label and summary, and the document that answered "503 from
// envoy after a rollout but the pod is ready" (its facts: 503 from Envoy,
// pod Ready, Contour OOMKilled) was not in the items.
//
// g is the BM25 term part with k1 = 1.2 and b = 0.75:
// g = f (k1 + 1) / (f + k1 (1 - b + b L / M)). L is the length of the text
// ($DOCLEN) and M the mean length of the documents of this kind that the
// caller can read (the CTE dl). f is 3 for a word of the label or the
// summary ($FIELDTEXT) and 1 for a word that is only in the steps or the
// facts. A word counts one time in each document: f is not the count of
// the facts that have the word. Thus a document of mean length gets g = 1
// for a word of a fact, as before the norm, and g = 1.57 for a word of its
// label or summary. A document of 5 times the mean length gets g = 0.38 for
// a word of a fact. A long document has most common words of any question
// (go, fails, pod, after, list), and without the norm it got the full part
// for many questions (2026-12-28: "go get fails unknown revision lib/authn
// v0.0.0" gave four long documents, and the short document that answered
// it was not in the items). The weights (iw) and M count only the records
// that the caller can read.
const documentPart = `(SELECT CASE WHEN m.k >= 2 THEN (3 + 1.5 * cardinality($WORDS::text[])) * least(1, m.s / 2) ELSE 0 END + 1.5 * m.s
	FROM (SELECT count(*) k, coalesce(sum(iw.w[i] * f.f * 2.2 / (f.f + 1.2 * (0.25 + 0.75 * ($DOCLEN) / (SELECT dl.n FROM dl)))), 0) s
		FROM generate_subscripts(p.ws, 1) i, LATERAL (SELECT CASE WHEN $FIELDTEXT @@ p.ws[i] THEN 3 ELSE 1 END f) f WHERE $DOCTEXT @@ p.ws[i]) m)`

// questionWords are the CTEs of the words of a question. p is one row with
// the query (q), the text in lower case (t), the text as words with a space
// before and after each word (n), the distinct tsqueries of the words (ws),
// and the words (words). iw has the weight of each item of ws, in the order
// of ws: ln(1 + N / df) / ln(1 + N). N is the count of the current entities
// that the caller can read ($XVIS), at most entityCount, and df the count of
// those whose search text has the word: at least 1, and at most wordCount.
// A word of one
// entity weighs 1, and a word of each entity weighs ln 2 / ln(1 + N). Only
// the entities of the caller count: a weight must not tell anything about
// the records of other people.
var questionWords = `p AS MATERIALIZED (SELECT to_tsquery('english', $Q) q, lower($TEXT) t,
		' ' || regexp_replace(lower($TEXT), '[^[:alnum:]]+', ' ', 'g') || ' ' n,
		ARRAY(SELECT DISTINCT x FROM unnest($WORDS::text[]) w, to_tsquery('english', w) x WHERE numnode(x) > 0) ws,
		string_to_array(trim(regexp_replace(lower($TEXT), '[^[:alnum:]]+', ' ', 'g')), ' ') words),
	iw AS MATERIALIZED (SELECT ARRAY(SELECT ln(1 + a.n / greatest(1, (SELECT count(*) FROM (SELECT 1 FROM entities x
			WHERE x.search @@ u.w AND x.status = 'current' AND $XVIS LIMIT ` + fmt.Sprint(wordCount) + `) f))) / ln(1 + a.n)
		FROM unnest(p.ws) WITH ORDINALITY u(w, i) ORDER BY u.i) w
		FROM p, (SELECT greatest(1, count(*))::float8 n FROM (SELECT 1 FROM entities x WHERE x.status = 'current' AND $XVIS LIMIT ` + fmt.Sprint(entityCount) + `) x) a)`

// wordCount is the most entities that df of a word counts, and entityCount
// the most that N counts (questionWords). A count reads each row, and a
// weight changes little past these counts: a cut N is 10 times the most df.
// At 45,000 entities, the count of all entities added 6 to 8 ms to each
// search.
const (
	wordCount   = 1000
	entityCount = 10 * wordCount
)

// describeVisible is the description of e for a caller that cannot read
// all current is-a claims of e.
var describeVisible = `CASE WHEN NOT EXISTS (SELECT 1 FROM claims c WHERE c.subject = e.id AND c.relation = 'is-a' AND c.status = 'current' AND NOT $ISAVIS)
	THEN e.describe ELSE to_tsvector('english', ` + withSlashParts(`concat_ws(' ', e.summary, (SELECT string_agg(c.value, ' ') `+isaClaims+`))`) + `) END`

// nameWeight is the weight of the name $NAME (nameLabel) in the name part
// of entityScore: for one word of the question, the weight of that word
// (iw, questionWords); else 1.
const nameWeight = `coalesce(CASE WHEN $NAME ~ '^[[:alnum:]]+$' THEN (SELECT iw.w[k] FROM generate_subscripts(p.ws, 1) k
	WHERE p.ws[k] = to_tsquery('english', $NAME || CASE WHEN length($NAME) >= 3 THEN ':*' ELSE '' END) LIMIT 1) END, 1)`

// textNames are the names in the text of p (questionWords): the parts of
// at most 8 words of its first 128 words.
const textNames = `ARRAY(SELECT array_to_string(p.words[i:j], ' ')
	FROM p, generate_series(1, least(cardinality(p.words), 128)) i, generate_series(i, least(i + 7, cardinality(p.words))) j)`

// nameLabel is the label of e as words: lower case, one space between the
// alphanumeric parts. The index entities_name has the same expression.
const nameLabel = `trim(regexp_replace(lower(e.label), '[^[:alnum:]]+', ' ', 'g'))`

// entityPrerank is entityScore without the label parts, from the stored
// columns only. It selects the candidates of a text that matches many
// entities ("magi" matches thousands). It is not less than the description
// and link parts of entityScore.
const entityPrerank = `ts_rank(e.search, p.q) + least(ln(greatest(1, e.links)), 2.0) + 1.5 * ($PRECOUNT)`

// descCount is the SQL count of the tsqueries in p.ws that the tsvector v
// matches. ws has at most n items: one for each distinct word that is not
// a stop word. An item past the end is NULL and adds 0. It is a sum and not
// a subquery, because the search computes it for thousands of rows.
func descCount(v string, n int) string {
	terms := []string{"0"}
	for i := range n {
		terms = append(terms, fmt.Sprintf("coalesce((%s @@ p.ws[%d])::int, 0)", v, i+1))
	}
	return strings.Join(terms, " + ")
}

// entityCandidates is the count of the entities with the highest
// entityPrerank that get the full score.
func entityCandidates(limit int) int { return max(300, 2*limit) }

// entityQuery is the entity query of a text. Its candidates are:
//   - found: the entities whose search text matches, and the entities with
//     a current is-a claim that matches and that the caller can read. Only
//     the entityCandidates(LIMIT) of them with the highest entityPrerank.
//   - named: the entities whose label is whole words of the text (the name
//     part), with an index on nameLabel. A name is thus never cut from the
//     found entities. It uses the first 128 words, and names of at most 8
//     words.
//   - like_label: the entities whose label is similar to the whole text (the
//     % operator of pg_trgm, with the index on the label).
//   - documents: the documents with a current fact that the caller can read
//     and that matches the text (documentFact). The words of the question
//     are often only in the facts of the document that answers it.
//
// entityScore ranks only these. An entity is a candidate only when it
// matches as before: its search text, a visible is-a claim, a label
// similar to a part of the text (word_similarity 0.6 or more), or a fact
// of the document.
//
// dl is the mean documentLength of the current documents that the caller
// can read, at least 1. PostgreSQL computes a CTE only when a query reads
// it, so a search that ranks no document does not compute it.
var entityQuery = `WITH ` + questionWords + `,
	dl AS MATERIALIZED (SELECT greatest(1, coalesce(avg((SELECT ` + documentLength + ` ` + visibleFacts + `)), 1))::float8 n
		FROM entities e WHERE e.kind = 'document' AND $COND),
	found AS (
		SELECT e.id, ` + entityPrerank + ` r FROM entities e, p WHERE e.search @@ to_tsquery('english', $Q) AND $COND
		UNION ALL
		SELECT e.id, ` + entityPrerank + ` FROM entities e, p WHERE e.id IN (SELECT c.subject FROM claims c WHERE c.relation = 'is-a'
			AND c.status = 'current' AND c.search @@ to_tsquery('english', $Q) AND $ISAVIS) AND NOT e.search @@ to_tsquery('english', $Q) AND $COND),
	named AS (
		SELECT e.id FROM entities e, p WHERE ` + nameLabel + ` = ANY(` + textNames + `)
			AND length(` + nameLabel + `) >= 4 AND word_similarity(lower(e.label), p.t) >= 0.6 AND $COND),
	like_label AS (
		SELECT e.id FROM entities e, p WHERE lower(e.label) % lower($TEXT) AND length(e.label) >= 3 AND word_similarity(lower(e.label), p.t) >= 0.6 AND $COND),
	documents AS (
		SELECT e.id FROM entities e WHERE e.kind = 'document' AND $COND AND e.id IN (SELECT d FROM episodes ep, unnest(ep.entities) d
			WHERE ep.kind = 'import' AND ep.status = 'current' AND ep.id IN (SELECT v.ref FROM evidence v WHERE v.ref_kind = 'episode' AND NOT v.retracted
				AND v.subject IN (SELECT c.id FROM claims c WHERE c.search @@ to_tsquery('english', $Q) AND $LINKTIME AND $ISAVIS))))
	SELECT e.id, ($SCORE)::float8 AS score FROM entities e, p, iw
	WHERE e.id IN (SELECT id FROM (SELECT id FROM found ORDER BY r DESC LIMIT $CANDIDATES) f UNION SELECT id FROM named UNION SELECT id FROM like_label
		UNION SELECT id FROM documents)
	ORDER BY score DESC LIMIT $LIMIT`

// procedureQuery ranks the procedures that match a text: ts_rank and
// documentPart of the name, the goal, and the steps. The name and the goal
// have the place of the label and the summary of a document. dl is the
// mean length of the procedures that the caller can read.
var procedureQuery = `WITH ` + questionWords + `,
	dl AS MATERIALIZED (SELECT greatest(1, coalesce(avg(length(r.search)), 1))::float8 n FROM procedures r WHERE $COND)
	SELECT r.id, (ts_rank(r.search, p.q) + ` + strings.NewReplacer("$DOCTEXT", "r.search", "$DOCLEN", "length(r.search)",
	"$FIELDTEXT", "to_tsvector('english', concat_ws(' ', replace(r.name, '-', ' '), r.goal))").Replace(documentPart) + `)::float8 AS score FROM procedures r, p, iw
	WHERE r.search @@ p.q AND $COND ORDER BY score DESC LIMIT $LIMIT`

// latestProcedure is the newest revision of each trust: an untrusted
// revision does not hide the trusted one.
const latestProcedure = `NOT r.retracted AND NOT EXISTS (SELECT 1 FROM procedures n WHERE n.name = r.name AND n.owners = r.owners AND n.trust = r.trust
	AND n.revision > r.revision AND NOT n.retracted)`

// Search finds records with any of the words of the text (full-text
// search), entities whose label is similar to a part of the text, and
// entities whose is-a claims match (entityScore ranks them). Without text
// it gives the records that changed last. The queries of the record types
// run at the same time.
func (s *Store) Search(ctx context.Context, w Who, in SearchInput) (api.SearchResponse, error) {
	out := api.SearchResponse{Hits: []api.Hit{}, Entities: []api.Entity{}, Claims: []api.Claim{}, Episodes: []api.Episode{}, Procedures: []api.Procedure{}}
	want := func(t string) bool { return len(in.Types) == 0 || slices.Contains(in.Types, t) }
	q := orQuery(in.Text)
	type part struct{ typ, table, alias, cond, score string }
	var parts []part
	if want("entity") {
		cond := `e.status = 'current'`
		if in.Kind != "" {
			cond += ` AND e.kind = $KIND`
		}
		parts = append(parts, part{"entity", "entities", "e", cond, entityScore})
	}
	if want("claim") {
		cond := "CLAIMTIME"
		if in.Relation != "" {
			cond += ` AND c.relation = $REL`
		}
		parts = append(parts, part{"claim", "claims", "c", cond, `ts_rank(c.search, to_tsquery('english', $Q))`})
	}
	if want("episode") {
		cond := `p.status = 'current'`
		if in.Kind != "" {
			cond += ` AND p.kind = $KIND`
		}
		parts = append(parts, part{"episode", "episodes", "p", cond, `ts_rank(p.search, to_tsquery('english', $Q))`})
	}
	if want("procedure") {
		// procedureQuery has the score.
		parts = append(parts, part{"procedure", "procedures", "r", latestProcedure, ""})
	}
	hits := make([][]api.Hit, len(parts))
	queries := make([]func() error, len(parts))
	for i, p := range parts {
		args := []any{}
		named := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
		cond := p.cond
		if strings.Contains(cond, "CLAIMTIME") {
			cond = strings.Replace(cond, "CLAIMTIME", s.claimTime(in.At, in.IncludeEnded, &args), 1)
		}
		if strings.Contains(cond, "$KIND") {
			cond = strings.ReplaceAll(cond, "$KIND", named(in.Kind))
		}
		if strings.Contains(cond, "$REL") {
			cond = strings.ReplaceAll(cond, "$REL", named(in.Relation))
		}
		cond += " AND " + access(w, p.alias, false, &args)
		// question fills the placeholders of questionWords and documentPart.
		question := func(sql string) string {
			sql = strings.ReplaceAll(sql, "$XVIS", access(w, "x", false, &args))
			sql = strings.ReplaceAll(sql, "$Q", named(q))
			sql = strings.ReplaceAll(sql, "$TEXT", named(in.Text))
			return strings.ReplaceAll(sql, "$WORDS", named(strings.Split(q, " | ")))
		}
		var sql string
		switch {
		case q == "":
			sql = fmt.Sprintf(`SELECT %s.id, 0::float8 FROM %s %s WHERE %s ORDER BY %s.updated_ms DESC LIMIT %d`, p.alias, p.table, p.alias, cond, p.alias, in.Limit)
		case p.typ == "entity":
			vis := access(w, "c", false, &args)
			describe := "e.describe"
			if !w.All {
				describe = describeVisible
			}
			words := strings.Split(q, " | ")
			score := strings.NewReplacer("$DESCCOUNT", descCount("d.v", len(words)), "$DESCRIBE", describe).Replace(p.score)
			sql = strings.NewReplacer("$SCORE", score, "$PRECOUNT", descCount("e.describe", len(words)), "$COND", cond, "$CANDIDATES", fmt.Sprint(entityCandidates(in.Limit)), "$LIMIT", fmt.Sprint(in.Limit)).Replace(entityQuery)
			sql = strings.ReplaceAll(sql, "$LINKTIME", `c.status = 'current' AND (c.valid_to_ms IS NULL OR c.valid_to_ms > `+named(s.now())+`)`)
			sql = strings.ReplaceAll(sql, "$ISAVIS", vis)
			sql = question(sql)
		case p.typ == "procedure":
			sql = question(strings.NewReplacer("$COND", cond, "$LIMIT", fmt.Sprint(in.Limit)).Replace(procedureQuery))
		default:
			score := strings.ReplaceAll(p.score, "$Q", named(q))
			match := fmt.Sprintf(`%s.search @@ to_tsquery('english', %s)`, p.alias, named(q))
			sql = fmt.Sprintf(`SELECT id, score FROM (SELECT %s.id, (%s)::float8 AS score FROM %s %s WHERE %s AND %s) x ORDER BY score DESC LIMIT %d`,
				p.alias, score, p.table, p.alias, cond, match, in.Limit)
		}
		queries[i] = func() error {
			rows, err := s.DB.Query(ctx, sql, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				h := api.Hit{Type: p.typ}
				if err := rows.Scan(&h.Id, &h.Score); err != nil {
					return err
				}
				hits[i] = append(hits[i], h)
			}
			return rows.Err()
		}
	}
	if err := parallel(queries...); err != nil {
		return out, err
	}
	for _, h := range hits {
		out.Hits = append(out.Hits, h...)
	}
	slices.SortStableFunc(out.Hits, func(a, b api.Hit) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return 0
	})
	if len(out.Hits) > in.Limit {
		out.Hits = out.Hits[:in.Limit]
	}
	byType := map[string][]string{}
	for _, h := range out.Hits {
		byType[h.Type] = append(byType[h.Type], h.Id)
	}
	var err error
	all := Who{All: true}
	if out.Claims, err = s.claims(ctx, all, `c.id = ANY($1)`, byType["claim"]); err != nil {
		return out, err
	}
	if out.Episodes, err = collect(ctx, s.DB, scanEpisode, `SELECT `+episodeCols+` FROM episodes p WHERE p.id = ANY($1)`, nonNil(byType["episode"])); err != nil {
		return out, err
	}
	if out.Procedures, err = collect(ctx, s.DB, scanProcedure, `SELECT `+procedureCols+` FROM procedures r WHERE r.id = ANY($1)`, nonNil(byType["procedure"])); err != nil {
		return out, err
	}
	ents := byType["entity"]
	for _, c := range out.Claims {
		ents = append(ents, c.Subject)
		if c.Object != nil {
			ents = append(ents, *c.Object)
		}
	}
	for _, e := range out.Episodes {
		ents = append(ents, e.Entities...)
	}
	out.Entities, err = s.Entities(ctx, s.DB, w, ents)
	return out, err
}

func (s *Store) claims(ctx context.Context, w Who, cond string, args ...any) ([]api.Claim, error) {
	if len(args) == 1 {
		if v, ok := args[0].([]string); ok {
			args[0] = nonNil(v)
		}
	}
	cond += " AND " + access(w, "c", false, &args)
	cs, err := collect(ctx, s.DB, scanClaim, `SELECT `+claimCols+` FROM claims c WHERE `+cond+` ORDER BY c.created_ms`, args...)
	return s.ended(cs), err
}

// About gives an entity with its claims, the entities that they name, its
// episodes and procedures, the evidence, and the open disputes. The queries
// run at the same time: the queries of the entities, the evidence, and the
// disputes select the claims again in a subquery.
func (s *Store) About(ctx context.Context, w Who, id string, at *uint64, includeEnded bool) (api.AboutResponse, error) {
	var out api.AboutResponse
	e, err := s.Entity(ctx, s.DB, w, id)
	if err != nil {
		return out, err
	}
	out.Entity = e
	claimArgs := []any{e.Id}
	claimCond := `(c.subject = $1 OR c.object = $1) AND ` + s.claimTime(at, includeEnded, &claimArgs)
	claimCond += ` AND ` + access(w, "c", false, &claimArgs)
	claimIDs := `SELECT c.id FROM claims c WHERE ` + claimCond
	err = parallel(func() (err error) {
		out.Claims, err = collect(ctx, s.DB, scanClaim, `SELECT `+claimCols+` FROM claims c WHERE `+claimCond+` ORDER BY c.created_ms`, claimArgs...)
		out.Claims = s.ended(out.Claims)
		return err
	}, func() (err error) {
		args := slices.Clone(claimArgs)
		// An array, so that the plan looks up each entity by its key.
		out.Related, err = collect(ctx, s.DB, scanEntity, `SELECT `+entityCols+` FROM entities e WHERE e.id = ANY(ARRAY(
			SELECT CASE WHEN c.subject = $1 THEN c.object ELSE c.subject END FROM claims c WHERE `+claimCond+`))
			AND e.id <> $1 AND e.status = 'current' AND `+access(w, "e", false, &args), args...)
		return err
	}, func() (err error) {
		args := []any{e.Id}
		out.Episodes, err = collect(ctx, s.DB, scanEpisode, `SELECT `+episodeCols+` FROM episodes p WHERE $1 = ANY(p.entities) AND p.status = 'current' AND `+
			access(w, "p", false, &args)+` ORDER BY p.started_ms DESC LIMIT 20`, args...)
		return err
	}, func() (err error) {
		args := []any{e.Id}
		out.Procedures, err = collect(ctx, s.DB, scanProcedure, `SELECT `+procedureCols+` FROM procedures r WHERE $1 = ANY(r.entities) AND `+latestProcedure+` AND `+
			access(w, "r", false, &args)+` ORDER BY r.updated_ms DESC LIMIT 20`, args...)
		return err
	}, func() (err error) {
		out.Evidence, err = collect(ctx, s.DB, scanEvidence, `SELECT `+evidenceCols+` FROM evidence v WHERE (v.subject = $1 OR v.subject IN (`+claimIDs+`))
			AND NOT v.retracted ORDER BY v.created_ms`, claimArgs...)
		return err
	}, func() (err error) {
		args := append(slices.Clone(claimArgs), w.Subject)
		by := len(args)
		out.Disputes, err = collect(ctx, s.DB, scanDispute, `SELECT `+disputeCols+` FROM disputes d WHERE (d.record = $1 OR d.record IN (`+claimIDs+`)) AND d.state = 'open'
			AND (d.by_subject = $`+fmt.Sprint(by)+` OR `+access(w, "d", true, &args)+`) ORDER BY d.created_ms`, args...)
		return err
	})
	return out, err
}

// DocumentFacts gives at most limit facts of the document id (documentFact)
// that w can read and that match the words of text. The facts with the
// highest sum of the weights of the words (questionWords) come first: a
// fact with a rare word of the question ("5433") is before a fact with a
// common one ("port"). at and includeEnded are as in About.
func (s *Store) DocumentFacts(ctx context.Context, w Who, id, text string, at *uint64, includeEnded bool, limit int) ([]api.Claim, error) {
	return s.weightedFacts(ctx, w, strings.ReplaceAll(documentFact, "$DOC", "$1::text"), id, orQuery(text), text, at, includeEnded, limit)
}

// NamedFacts gives the ids of at most limit current claims of the entity e
// that w can read and that match the words of text that are not words of
// the label of e. It gives them only when text names e: the label, of 4 or
// more letters, is whole words of text (the name part of entityScore). The
// claims with the highest sum of the weights of those words (questionWords)
// come first. The label words match each claim of e: only the other words
// tell which facts answer the question. Thus "pysocha search?" gives the
// facts of Pysocha with "search" (2026-12-28: the context had other facts
// of Pysocha and the generic thing Search, and the answer did not name
// Pagefind).
//
// A label of one word is a name only when the text does not name an other
// thing whose name weighs more (nameWeight, the weight of the name part of
// entityScore). "Search" is a common word: for "pysocha search?" the text
// names Pysocha, and Search is not named. Else a claim "Pysocha
// has-feature Search" matched, and the generic thing Search with its facts
// took the lines before the facts of Pysocha.
func (s *Store) NamedFacts(ctx context.Context, w Who, e api.Entity, text string, at *uint64, limit int) ([]string, error) {
	if ok, err := s.names(ctx, w, e, text, false); !ok || err != nil {
		return nil, err
	}
	label := word.FindAllString(strings.ToLower(e.Label), -1)
	words := word.FindAllString(strings.ToLower(text), -1)
	other := slices.DeleteFunc(words, func(x string) bool { return slices.Contains(label, x) })
	cs, err := s.weightedFacts(ctx, w, `(c.subject = $1 OR c.object = $1)`, e.Id, orQuery(strings.Join(other, " ")), text, at, false, limit)
	ids := []string{}
	for _, c := range cs {
		ids = append(ids, c.Id)
	}
	return ids, err
}

// names tells if text names the entity e, for the caller w: the rule of
// NamedFacts. With pointed, the caller chose e by its position in text: the
// name that a relation word points at. Then the label must only be whole
// words of text, of 4 or more letters. The other names of text do not count:
// for "which apps use zest for the frontend", "frontend" outweighs the
// common word "zest", and the guard dropped Zest (2026-12-29: the context
// had no incoming lines).
func (s *Store) names(ctx context.Context, w Who, e api.Entity, text string, pointed bool) (bool, error) {
	label := word.FindAllString(strings.ToLower(e.Label), -1)
	name := strings.Join(label, " ")
	words := word.FindAllString(strings.ToLower(text), -1)
	if len([]rune(name)) < 4 || !strings.Contains(" "+strings.Join(words, " ")+" ", " "+name+" ") {
		return false, nil
	}
	if len(label) > 1 || pointed {
		return true, nil
	}
	q := orQuery(text)
	args := []any{e.Id, q, text, strings.Split(q, " | "), name}
	sql := strings.NewReplacer("$Q", "$2", "$TEXT", "$3", "$WORDS", "$4", "$XVIS", access(w, "x", false, &args)).Replace(`WITH ` + questionWords + `
		SELECT EXISTS (SELECT 1 FROM entities e, p, iw WHERE ` + nameLabel + ` = ANY(` + textNames + `) AND length(` + nameLabel + `) >= 4
			AND ` + nameLabel + ` <> $5 AND e.id <> $1 AND e.status = 'current' AND ` + access(w, "e", false, &args) + `
			AND ` + strings.ReplaceAll(nameWeight, "$NAME", nameLabel) + ` > ` + strings.ReplaceAll(nameWeight, "$NAME", "$5::text") + `)`)
	var outweighed bool
	err := s.DB.QueryRow(ctx, sql, args...).Scan(&outweighed)
	return err == nil && !outweighed, err
}

// IncomingFacts gives at most limit current claims whose object is the
// entity e, one for each subject, when text names e (the rule of
// NamedFacts, with pointed as in names). w must read the claim and its
// subject, and both must be trusted: these claims go into a prompt. The
// claims whose relation has the stem of a word of text (relationStem) come
// first, then the older claims. Thus "which apps use zest" gives the
// things that use Zest (Firepit uses Zest, Mercury ui-built-with Zest), and
// not the things that only link to it (2026-12-28: the facts of Zest itself
// filled the context, and the answer named no project).
func (s *Store) IncomingFacts(ctx context.Context, w Who, e api.Entity, text string, pointed bool, limit int) ([]api.Claim, error) {
	if ok, err := s.names(ctx, w, e, text, pointed); !ok || err != nil {
		return []api.Claim{}, err
	}
	args := []any{e.Id}
	sql := `SELECT ` + claimCols + ` FROM claims c JOIN entities e ON e.id = c.subject WHERE c.object = $1 AND c.subject <> $1
		AND ` + s.claimTime(nil, false, &args) + ` AND c.trust <> '` + TrustUntrusted + `' AND ` + access(w, "c", false, &args) + `
		AND e.status = 'current' AND e.trust <> '` + TrustUntrusted + `' AND ` + access(w, "e", false, &args) + `
		ORDER BY c.created_ms, c.id LIMIT ` + fmt.Sprint(incomingRows)
	cs, err := collect(ctx, s.DB, scanClaim, sql, args...)
	if err != nil {
		return nil, err
	}
	stems := map[string]bool{}
	for _, x := range word.FindAllString(strings.ToLower(text), -1) {
		if st := relationStem(x); st != "" {
			stems[st] = true
		}
	}
	matches := func(c api.Claim) bool {
		return slices.ContainsFunc(word.FindAllString(strings.ToLower(c.Relation), -1), func(x string) bool { return stems[relationStem(x)] })
	}
	slices.SortStableFunc(cs, func(x, y api.Claim) int {
		mx, my := matches(x), matches(y)
		switch {
		case mx && !my:
			return -1
		case my && !mx:
			return 1
		}
		return 0
	})
	out := []api.Claim{}
	seen := map[string]bool{}
	for _, c := range cs {
		if len(out) == limit {
			break
		}
		if !seen[c.Subject] {
			seen[c.Subject] = true
			out = append(out, c)
		}
	}
	return out, nil
}

// Named gives at most limit things that text names, for w: the current,
// trusted entities of kind "thing" that w can read, whose label is whole
// words of text, and that the rule of NamedFacts (names, with pointed)
// accepts. It gives one entity for each label, the label with the most
// words first.
// Of the entities with one label: the entity whose label is in text as it
// is written (lower case) first, then the one with the most current claims
// that point to it (at most incomingRows count), then the lowest id. Thus
// "which apps use zest for the frontend" finds Zest when the search gives
// only documents (2026-12-29: the context had no incoming lines, and the
// answer missed Firepit, Reactorcide, and more apps that use Zest).
func (s *Store) Named(ctx context.Context, w Who, text string, pointed bool, limit int) ([]api.Entity, error) {
	args := []any{text}
	sql := `WITH p AS (SELECT string_to_array(trim(regexp_replace(lower($1), '[^[:alnum:]]+', ' ', 'g')), ' ') words)
		SELECT ` + entityCols + ` FROM entities e, p WHERE ` + nameLabel + ` = ANY(` + textNames + `) AND length(` + nameLabel + `) >= 4
		AND e.kind = 'thing' AND e.status = 'current' AND e.trust <> '` + TrustUntrusted + `' AND ` + access(w, "e", false, &args)
	claims := `(SELECT count(*) FROM (SELECT 1 FROM claims c WHERE c.object = e.id AND c.subject <> e.id AND ` + s.claimTime(nil, false, &args) + `
		AND ` + access(w, "c", false, &args) + ` LIMIT ` + fmt.Sprint(incomingRows) + `) n)`
	sql += ` ORDER BY array_length(string_to_array(` + nameLabel + `, ' '), 1) DESC, ` + nameLabel + `,
		position(lower(e.label) IN lower($1)) > 0 DESC, ` + claims + ` DESC, e.id`
	es, err := collect(ctx, s.DB, scanEntity, sql, args...)
	if err != nil {
		return nil, err
	}
	out := []api.Entity{}
	seen := map[string]bool{}
	for _, e := range es {
		name := strings.Join(word.FindAllString(strings.ToLower(e.Label), -1), " ")
		if len(out) == limit {
			break
		}
		if seen[name] {
			continue
		}
		// The rule looks only at the label: the other entities with this
		// label give the same answer.
		seen[name] = true
		ok, err := s.names(ctx, w, e, text, pointed)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// incomingRows is the most claims of an entity that IncomingFacts reads
// before it ranks them. A thing with more incoming claims gives its older
// ones.
const incomingRows = 2000

// sameUse are stems with the meaning of "use": a thing that is built with
// an other thing uses it (Mercury ui-built-with Zest).
var sameUse = map[string]bool{"built": true, "build": true}

// relationWords are words of a question or a relation that tell nothing
// about the relation: "with" of ui-built-with, "on" of depends-on, and
// "us" of "which of us", which is not a form of "use".
var relationWords = map[string]bool{"with": true, "on": true, "of": true, "to": true, "in": true, "for": true, "by": true, "us": true, "is": true, "a": true}

// relationStem gives the stem of a word of a relation or a question, or ""
// for a word that tells nothing (relationWords). "uses", "used", and
// "using" give "us", as "use" does; "depends" gives "depend"; "built"
// gives "us" (sameUse).
func relationStem(w string) string {
	if relationWords[w] || len(w) < 2 {
		return ""
	}
	if sameUse[w] || sameUse[strings.TrimSuffix(w, "s")] {
		return "us"
	}
	for _, suffix := range []string{"ing", "ed", "s"} {
		if st := strings.TrimSuffix(w, suffix); st != w && len(st) >= 2 {
			w = st
			// "running" gives "run".
			if n := len(w); suffix != "s" && n >= 3 && w[n-1] == w[n-2] {
				w = w[:n-1]
			}
			break
		}
	}
	if st := strings.TrimSuffix(w, "e"); len(st) >= 2 {
		w = st
	}
	return w
}

// weightedFacts gives at most limit claims c that meet cond ($1 is id), that
// w can read, and that match the words of q (orQuery). The claims with the
// highest sum of the weights of the words (questionWords) come first.
func (s *Store) weightedFacts(ctx context.Context, w Who, cond, id, q, text string, at *uint64, includeEnded bool, limit int) ([]api.Claim, error) {
	if q == "" {
		return []api.Claim{}, nil
	}
	args := []any{id, q, text, strings.Split(q, " | ")}
	sql := strings.NewReplacer("$Q", "$2", "$TEXT", "$3", "$WORDS", "$4", "$XVIS", access(w, "x", false, &args)).Replace(`WITH ` + questionWords + `
		SELECT ` + claimCols + ` FROM claims c, p, iw WHERE ` + cond + ` AND c.search @@ p.q
		AND ` + s.claimTime(at, includeEnded, &args) + ` AND ` + access(w, "c", false, &args) + `
		ORDER BY (SELECT sum(iw.w[i]) FROM generate_subscripts(p.ws, 1) i WHERE c.search @@ p.ws[i]) DESC NULLS LAST,
			ts_rank(c.search, p.q) DESC, c.created_ms, c.id LIMIT ` + fmt.Sprint(limit))
	cs, err := collect(ctx, s.DB, scanClaim, sql, args...)
	return s.ended(cs), err
}

// parallel runs fs at the same time and returns their errors.
func parallel(fs ...func() error) error {
	errs := make([]error, len(fs))
	var wg sync.WaitGroup
	for i, f := range fs {
		wg.Go(func() { errs[i] = f() })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Neighbors gives the entities at most depth current claims from an entity,
// and the claims between them. It reads one depth at a time and stops at
// limit entities (the entity itself is the first). Thus the nearest
// entities come first, and an entity with thousands of links does not read
// all the entities of its neighborhood.
func (s *Store) Neighbors(ctx context.Context, w Who, id, relation string, depth, limit int) (api.NeighborsResponse, error) {
	out := api.NeighborsResponse{Entities: []api.Entity{}, Claims: []api.Claim{}}
	e, err := s.Entity(ctx, s.DB, w, id)
	if err != nil {
		return out, err
	}
	ids := []string{e.Id}
	for d, ring := 1, ids; d <= depth && len(ids) < limit && len(ring) > 0; d++ {
		if ring, err = s.ring(ctx, w, ring, ids, relation, limit-len(ids)); err != nil {
			return out, err
		}
		ids = append(ids, ring...)
	}
	if out.Entities, err = s.Entities(ctx, s.DB, w, ids); err != nil {
		return out, err
	}
	args := []any{nonNil(ids), relation}
	out.Claims, err = s.claims(ctx, w, `c.subject = ANY($1) AND c.object = ANY($1) AND ($2 = '' OR c.relation = $2) AND `+s.claimTime(nil, false, &args), args...)
	return out, err
}

// ring gives at most n entities that a current claim that w can read links
// to an entity of from, and that are not in seen.
func (s *Store) ring(ctx context.Context, w Who, from, seen []string, relation string, n int) ([]string, error) {
	args := []any{from, seen, relation}
	vis := access(w, "c", false, &args)
	t := s.claimTime(nil, false, &args)
	args = append(args, 0)
	sql := fmt.Sprintf(`SELECT x FROM (
			SELECT c.object x FROM claims c WHERE c.subject = ANY($1) AND c.object IS NOT NULL AND ($3 = '' OR c.relation = $3) AND %[1]s AND %[2]s
			UNION ALL
			SELECT c.subject FROM claims c WHERE c.object = ANY($1) AND ($3 = '' OR c.relation = $3) AND %[1]s AND %[2]s
		) n WHERE NOT x = ANY($2) LIMIT $%[3]d`, vis, t, len(args))
	// Two claims can link the same entity: read more rows until there are
	// n entities or no more rows.
	for rows := n; ; rows *= 4 {
		args[len(args)-1] = rows
		r, err := s.DB.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		xs, err := pgx.CollectRows(r, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		var out []string
		have := map[string]bool{}
		for _, x := range xs {
			if !have[x] {
				have[x] = true
				out = append(out, x)
			}
		}
		if len(out) >= n || len(xs) < rows {
			return out[:min(n, len(out))], nil
		}
	}
}

// Timeline gives the episodes, claims, and changes in a period, of one
// entity or of all.
func (s *Store) Timeline(ctx context.Context, w Who, entity string, from, to uint64, limit int) (api.TimelineResponse, error) {
	out := api.TimelineResponse{}
	var err error
	args := []any{from, to, entity}
	if out.Episodes, err = collect(ctx, s.DB, scanEpisode, `SELECT `+episodeCols+` FROM episodes p WHERE p.status = 'current'
		AND p.started_ms < $2 AND coalesce(p.ended_ms, p.started_ms) >= $1 AND ($3 = '' OR $3 = ANY(p.entities)) AND `+access(w, "p", false, &args)+
		fmt.Sprintf(` ORDER BY p.started_ms LIMIT %d`, limit), args...); err != nil {
		return out, err
	}
	args = []any{from, to, entity}
	if out.Claims, err = s.claims(ctx, w, `c.status <> 'retracted' AND ($3 = '' OR c.subject = $3 OR c.object = $3)
		AND (c.created_ms >= $1::bigint AND c.created_ms < $2::bigint OR c.valid_from_ms >= $1 AND c.valid_from_ms < $2 OR c.valid_to_ms >= $1 AND c.valid_to_ms < $2)`, args...); err != nil {
		return out, err
	}
	if len(out.Claims) > limit {
		out.Claims = out.Claims[:limit]
	}
	args = []any{from, to, entity}
	out.Changes, err = collect(ctx, s.DB, scanChange, `SELECT `+changeCols+` FROM changes h WHERE h.at_ms >= $1 AND h.at_ms < $2
		AND ($3 = '' OR h.record = $3 OR h.record IN (SELECT id FROM claims WHERE subject = $3 OR object = $3)) AND `+access(w, "h", true, &args)+
		fmt.Sprintf(` ORDER BY h.at_ms, h.seq LIMIT %d`, limit), args...)
	return out, err
}

// History gives the newest limit changes at or after since of a record,
// oldest first. An empty id gives the changes of all records, newest
// first: the audit log of the caller. The caller must own the records.
func (s *Store) History(ctx context.Context, w Who, id string, since uint64, limit int) ([]api.Change, error) {
	args := []any{since}
	where := `h.at_ms >= $1`
	// A separate condition, not "$2 = '' OR", keeps the index on record.
	if id != "" {
		args = append(args, id)
		where += ` AND h.record = $2`
	}
	cs, err := collect(ctx, s.DB, scanChange, `SELECT `+changeCols+` FROM changes h WHERE `+where+` AND `+access(w, "h", true, &args)+
		fmt.Sprintf(` ORDER BY h.at_ms DESC, h.seq DESC LIMIT %d`, limit), args...)
	if id != "" {
		slices.Reverse(cs)
	}
	return cs, err
}

// Get gives one visible record of any type, or a change that w owns.
func (s *Store) Get(ctx context.Context, w Who, id string) (api.GetResponse, error) {
	var out api.GetResponse
	if strings.HasPrefix(id, "chg_") {
		args := []any{id}
		c, err := scanChange(s.DB.QueryRow(ctx, `SELECT `+changeCols+` FROM changes h WHERE h.id = $1 AND `+access(w, "h", true, &args), args...))
		out.Change = &c
		return out, err
	}
	t, err := s.TypeOf(ctx, s.DB, id)
	if err != nil {
		return out, err
	}
	switch t {
	case "entity":
		e, err := s.Entity(ctx, s.DB, w, id)
		out.Entity = &e
		return out, err
	case "claim":
		c, err := s.Claim(ctx, s.DB, w, id)
		out.Claim = &c
		return out, err
	case "episode":
		e, err := s.Episode(ctx, s.DB, w, id)
		out.Episode = &e
		return out, err
	case "procedure":
		p, err := s.Procedure(ctx, s.DB, w, id)
		out.Procedure = &p
		return out, err
	}
	v, err := s.EvidenceRecord(ctx, s.DB, w, id)
	out.Evidence = &v
	return out, err
}
