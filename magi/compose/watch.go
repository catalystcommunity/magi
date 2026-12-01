package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// Watches (docs/attention.md, "Watches"): Magi looks at the sites that the
// installation names, for example the production of a product. A site that
// does not answer gives a notice to its owners, with the urgency that the
// operator selected for it: "page" for a site whose failure customers
// feel, a lower urgency for one that can wait until the morning. The
// attention settings of each person then decide when the notice goes to a
// device. Code decides all of it; no model does.

// Watch is one site that Magi looks at.
type Watch struct {
	// Name is what the notice calls the site.
	Name string `json:"name"`
	// URL gets a GET request. An answer with a status from 200 to 299
	// is healthy.
	URL string `json:"url"`
	// Contains, when set, must be in the first 64 KiB of the answer.
	Contains string `json:"contains,omitempty"`
	// EverySeconds is the time between two looks (default 60, least 10).
	EverySeconds int `json:"every_s,omitempty"`
	// Failures is how many looks in a row must fail before the site is
	// down (default 3): one lost request is not an outage.
	Failures int `json:"failures,omitempty"`
	// Urgency is the urgency of the notice that the site is down: "page"
	// (the default), "high", "normal", or "low".
	Urgency string `json:"urgency,omitempty"`
	// Owners get the notices. The default is the admins.
	Owners []string `json:"owners,omitempty"`
}

var watchUrgencies = []string{"low", "normal", "high", "page"}

// LoadWatches reads the watches of the installation: a JSON array.
func LoadWatches(path string) ([]Watch, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var ws []Watch
	if err := json.Unmarshal(b, &ws); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	seen := map[string]bool{}
	for i := range ws {
		w := &ws[i]
		u, err := url.Parse(w.URL)
		switch {
		case strings.TrimSpace(w.Name) == "" || seen[w.Name]:
			return nil, fmt.Errorf("%s: each watch needs a name of its own", path)
		case err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "":
			return nil, fmt.Errorf("%s: watch %s: url must be an http or https URL", path, w.Name)
		}
		seen[w.Name] = true
		if w.EverySeconds == 0 {
			w.EverySeconds = 60
		}
		if w.Failures == 0 {
			w.Failures = 3
		}
		if w.Urgency == "" {
			w.Urgency = "page"
		}
		if w.EverySeconds < 10 || w.Failures < 1 || !slices.Contains(watchUrgencies, w.Urgency) {
			return nil, fmt.Errorf("%s: watch %s: every_s is 10 or more, failures is 1 or more, urgency is one of %v", path, w.Name, watchUrgencies)
		}
	}
	return ws, nil
}

// watchState is what Magi knows about one watch. It is in memory: after a
// start of Magi, a site that is still down gives its notice one more time.
type watchState struct {
	fails int
	down  bool
	since time.Time // the first look that failed
	why   string
}

// probe looks at the site one time. why says what failed.
func probe(ctx context.Context, c *http.Client, w Watch) (ok bool, why string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.URL, nil)
	if err != nil {
		return false, err.Error()
	}
	req.Header.Set("User-Agent", "magi-watch")
	res, err := c.Do(req)
	if err != nil {
		// The error of the client has the URL; the notice has it already.
		if ue, isURL := err.(*url.Error); isURL {
			err = ue.Err
		}
		return false, "no answer: " + err.Error()
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return false, fmt.Sprintf("the answer has the status %d", res.StatusCode)
	}
	if w.Contains != "" {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if !strings.Contains(string(body), w.Contains) {
			return false, fmt.Sprintf("the answer does not have %q", w.Contains)
		}
	}
	return true, ""
}

// watchLook applies the result of one look. It gives the notice to send,
// or a title of "" for no notice: "Down" when the looks failed Failures
// times in a row, and "Recovered" at the first healthy look after that.
func watchLook(w Watch, st *watchState, ok bool, why string, now time.Time) (title, text, urgency, key string) {
	if ok {
		wasDown, since := st.down, st.since
		*st = watchState{}
		if !wasDown {
			return "", "", "", ""
		}
		return "Recovered: " + w.Name, fmt.Sprintf("%s answers again. It was down for %s. %s", w.Name, now.Sub(since).Round(time.Minute), w.URL),
			"normal", fmt.Sprintf("watch:%s:up:%d", w.Name, since.UnixMilli())
	}
	if st.fails == 0 {
		st.since = now
	}
	st.fails, st.why = st.fails+1, why
	if st.down || st.fails < w.Failures {
		return "", "", "", ""
	}
	st.down = true
	return "Down: " + w.Name, fmt.Sprintf("%s is down: %s, in %d looks since %s. %s", w.Name, why, st.fails, st.since.Format("15:04"), w.URL),
		w.Urgency, fmt.Sprintf("watch:%s:down:%d", w.Name, st.since.UnixMilli())
}

// SiteWatch looks at the watches of the installation until ctx ends.
func (s *System) SiteWatch(ctx context.Context) {
	if len(s.Cfg.Watches) == 0 {
		return
	}
	client := &http.Client{Timeout: 20 * time.Second}
	for _, w := range s.Cfg.Watches {
		go func() {
			st := &watchState{}
			t := time.NewTicker(time.Duration(w.EverySeconds) * time.Second)
			defer t.Stop()
			for {
				ok, why := probe(ctx, client, w)
				if ctx.Err() != nil {
					return
				}
				s.watchTell(ctx, w, st, ok, why, time.Now())
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
}

// watchTell sends the notice of a look, when it has one, to each owner.
func (s *System) watchTell(ctx context.Context, w Watch, st *watchState, ok bool, why string, now time.Time) {
	title, text, urgency, key := watchLook(w, st, ok, why, now.In(s.zone()))
	if title == "" {
		return
	}
	owners := w.Owners
	if len(owners) == 0 {
		owners = s.Cfg.Admins
	}
	s.Log.Warn("watch", "site", w.Name, "notice", title, "why", why, "urgency", urgency)
	for _, owner := range owners {
		if _, err := s.sendNotice(ctx, noticeReq{owner: owner, persona: Engineering, system: true, urgency: urgency, title: clip(title, 110),
			text: text, key: key + "/" + owner}); err != nil {
			s.Log.Warn("watch: notice", "site", w.Name, "owner", owner, "err", err)
		}
	}
}
