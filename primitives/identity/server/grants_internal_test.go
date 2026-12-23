package server

import (
	"context"
	"errors"
	"testing"
)

type txt map[string][]string

func (t txt) LookupTXT(_ context.Context, name string) ([]string, error) {
	if v, ok := t[name]; ok {
		return v, nil
	}
	return nil, errors.New("no such record")
}

// The person approves a grant at the browser address of the home domain:
// the https= value of its v=lk1 API record, else the domain itself.
func TestBrowserBase(t *testing.T) {
	for name, c := range map[string]struct {
		records []string
		want    string
	}{
		"record":          {[]string{"v=lk1 tcp=rp.example.local:4987 https=idp.example.local/lk/"}, "https://idp.example.local/lk"},
		"other version":   {[]string{"v=lk2 https=idp.example.local"}, "https://example.local"},
		"no https":        {[]string{"v=lk1 tcp=rp.example.local:4987"}, "https://example.local"},
		"user in address": {[]string{"v=lk1 https=a@idp.example.local"}, "https://example.local"},
		"query":           {[]string{"v=lk1 https=idp.example.local/?x=1"}, "https://example.local"},
		"no record":       {nil, "https://example.local"},
	} {
		dns := txt{}
		if c.records != nil {
			dns["_linkkeys_apis.example.local"] = c.records
		}
		if got := (&Grantee{DNS: dns}).browserBase(context.Background(), "example.local"); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
