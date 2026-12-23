package server

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	rp "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go"
)

// Runtime is the private RP connection file (MAGI_LINKKEYS_RUNTIME). The
// act-as grants and the application keys use it:
//
//	{"rp_domain": "example.local", "tcp_address": "rp.example.local:4987",
//	 "fingerprints": ["<64 hex>"], "api_key": "<secret>"}
//
// The fingerprints are the fp= values of the _linkkeys DNS record of
// rp_domain. The RP server proves its domain with a key of that set.
type Runtime struct {
	RPDomain     string   `json:"rp_domain"`
	TCPAddress   string   `json:"tcp_address"`
	Fingerprints []string `json:"fingerprints"`
	APIKey       string   `json:"api_key"`
}

var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// validDomain checks a lowercase ASCII DNS name with at least one dot.
func validDomain(d string) bool {
	if len(d) > 253 || !strings.Contains(d, ".") {
		return false
	}
	for _, l := range strings.Split(d, ".") {
		if !labelRE.MatchString(l) {
			return false
		}
	}
	return true
}

// LoadRuntime reads and checks a runtime file. Errors never contain the key.
func LoadRuntime(path string) (Runtime, error) {
	var r Runtime
	b, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("linkkeys runtime %s: invalid JSON", path)
	}
	r.RPDomain = strings.ToLower(strings.TrimSpace(r.RPDomain))
	if !strings.Contains(r.TCPAddress, ":") {
		r.TCPAddress += ":4987"
	}
	switch {
	case !validDomain(r.RPDomain):
		return r, errors.New("linkkeys runtime: rp_domain is not a DNS name")
	case r.TCPAddress == ":4987":
		return r, errors.New("linkkeys runtime: tcp_address is required")
	case len(r.Fingerprints) == 0:
		return r, errors.New("linkkeys runtime: fingerprints are required")
	case r.APIKey == "":
		return r, errors.New("linkkeys runtime: api_key is required")
	}
	for _, f := range r.Fingerprints {
		if len(f) != 64 {
			return r, errors.New("linkkeys runtime: a fingerprint is not 64 hex characters")
		}
		if _, err := hex.DecodeString(f); err != nil {
			return r, errors.New("linkkeys runtime: a fingerprint is not hex")
		}
	}
	return r, nil
}

// Transport gives a CSIL-RPC transport to the RP server of the runtime
// that authenticates with apiKey. The server must prove that it is
// rp_domain with a key of the fingerprints.
func (r Runtime) Transport(apiKey string) (*rp.PinnedRpcTransport, error) {
	return rp.NewPinnedRpcTransport(rp.PinnedRpcTransportOptions{TCPAddress: r.TCPAddress, Fingerprints: r.Fingerprints, APIKey: apiKey, Domain: r.RPDomain})
}
