package linkkeys_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/primitives/identity/internal/fakelk"
	lk "github.com/catalystcommunity/magi/primitives/identity/linkkeys"
)

func signRequest(t *lk.PinnedTransport) error {
	_, err := lk.NewRpClient(t).SignRequest(context.Background(), lk.RpSignRequest{CallbackUrl: "https://x.example.local", Nonce: "nonce-123456"})
	return err
}

func loadRuntime(t *testing.T, fingerprints []string) (lk.Runtime, error) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"rp_domain": "example.local", "tcp_address": "rp.example.local:4987", "fingerprints": fingerprints, "api_key": "k"})
	path := filepath.Join(t.TempDir(), "runtime.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return lk.LoadRuntime(path)
}

func TestRuntimePins(t *testing.T) {
	good := strings.Repeat("ab", 32)
	if _, err := loadRuntime(t, []string{good, strings.ToUpper(good)}); err != nil {
		t.Fatalf("hex pins: %v", err)
	}
	for name, c := range map[string]struct {
		pins []string
		want string
	}{
		"empty list":    {nil, "fingerprints are required"},
		"short pin":     {[]string{good[:62]}, "not 64 hex characters"},
		"one non-hex":   {[]string{good[:63] + "g"}, "not hex"},
		"a second, bad": {[]string{good, "z" + good[1:]}, "not hex"},
	} {
		if _, err := loadRuntime(t, c.pins); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestPins(t *testing.T) {
	d := fakelk.New(t, "example.local")
	rt := d.Runtime()
	pin := rt.Fingerprints[0]
	with := func(pins ...string) *lk.PinnedTransport {
		tr := rt.Transport()
		tr.Fingerprints = pins
		return tr
	}
	if err := signRequest(with()); err == nil || !strings.Contains(err.Error(), "fingerprints") {
		t.Errorf("empty list err = %v", err)
	}
	if err := signRequest(with(strings.Repeat("0", 64))); err == nil || !strings.Contains(err.Error(), "not pinned") {
		t.Errorf("wrong pin err = %v", err)
	}
	// A pin from a configuration file in upper case still matches.
	if err := signRequest(with(strings.ToUpper(pin))); err != nil {
		t.Errorf("upper-case pin: %v", err)
	}
}

// During a rotation of the RP TLS key the runtime file pins the old and the
// new key. The server with either key is accepted. After the rotation the
// old key is refused.
func TestPinRotation(t *testing.T) {
	old, next := fakelk.New(t, "example.local"), fakelk.New(t, "example.local")
	pins := []string{old.Pins[0], next.Pins[0]}
	for name, d := range map[string]*fakelk.Domain{"old": old, "new": next} {
		tr := d.Runtime().Transport()
		tr.Fingerprints = pins
		if err := signRequest(tr); err != nil {
			t.Errorf("%s key during rotation: %v", name, err)
		}
	}
	tr := old.Runtime().Transport()
	tr.Fingerprints = next.Pins
	if err := signRequest(tr); err == nil || !strings.Contains(err.Error(), "not pinned") {
		t.Errorf("old key after rotation err = %v", err)
	}
}

// An expired certificate fails even when its key is pinned.
func TestPinExpiredCertificate(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.(*tls.Conn).Handshake()
			c.Close()
		}
	}()
	tr := &lk.PinnedTransport{Address: l.Addr().String(), Fingerprints: []string{lk.Fingerprint(pub)}, APIKey: "k"}
	if err := signRequest(tr); err == nil || !strings.Contains(err.Error(), "outside its validity period") {
		t.Fatalf("expired certificate err = %v", err)
	}
}
