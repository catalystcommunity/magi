package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	rp "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go"
	lk "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go/generated"
)

// The SDK has no exported fake home domain, so homeDomain is a small one.
// It checks each request with the verifiers of the SDK, as a home domain
// does: an addition needs the quorum of the attested keys, and a
// revocation needs the quorum of the keys that remain.

var (
	beforeSunset = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	afterSunset  = time.Unix(rp.ClassicalSunsetUnix, 0).Add(time.Hour)
)

type homeChallenge struct {
	nonce     []byte
	usage     lk.KeyUsage
	algorithm lk.KeyAlgorithm
	publicKey []byte
}

type homeDomain struct {
	t            *testing.T
	instance     rp.InstanceRef
	now          time.Time
	keys         []rp.ApplicationKeyRef
	revocations  []lk.ApplicationKeyRevocation
	challenges   map[string]homeChallenge
	calls        int
	adds         int
	revokes      int
	failAddAt    int // the 1-based AddKey call that fails; 0 is none
	failRevokeAt int // the 1-based RevokeKey call that fails; 0 is none
	onAdd        func()
}

func newHomeDomain(t *testing.T, keys AppKeys, now time.Time) *homeDomain {
	t.Helper()
	held, err := keys.held()
	if err != nil {
		t.Fatal(err)
	}
	d := &homeDomain{t: t, instance: keys.instance(), now: now, challenges: map[string]homeChallenge{}}
	for _, k := range held {
		d.keys = append(d.keys, rp.ApplicationKeyRef{KeyID: k.KeyID, KeyUsage: k.KeyUsage, Algorithm: k.Algorithm, PublicKey: k.PublicKey, Fingerprint: k.Fingerprint(),
			CreatedAt: now.Add(-24 * time.Hour), ExpiresAt: now.Add(30 * 24 * time.Hour)})
	}
	return d
}

func (d *homeDomain) GetApplicationKeys(_ context.Context, req lk.GetApplicationKeysRequest) (lk.GetApplicationKeysResponse, error) {
	d.calls++
	resp := lk.GetApplicationKeysResponse{SubjectUserId: req.SubjectUserId, SubjectDomain: d.instance.SubjectDomain, ApplicationId: req.ApplicationId, InstanceId: req.InstanceId, Revocations: d.revocations}
	for _, k := range d.keys {
		b, err := lk.EncodeApplicationKeyAttestation(lk.ApplicationKeyAttestation{SubjectUserId: d.instance.SubjectUserID, SubjectDomain: d.instance.SubjectDomain,
			ApplicationId: d.instance.ApplicationID, InstanceId: d.instance.InstanceID, KeyId: k.KeyID, KeyUsage: k.KeyUsage, Algorithm: k.Algorithm,
			PublicKey: k.PublicKey, Fingerprint: k.Fingerprint, KeyCreatedAt: k.CreatedAt, KeyExpiresAt: k.ExpiresAt, AttestedAt: d.now, AttestationExpiresAt: d.now.Add(time.Hour)})
		if err != nil {
			return resp, err
		}
		resp.Keys = append(resp.Keys, lk.SignedApplicationKeyAttestation{Attestation: b})
	}
	return resp, nil
}

func (d *homeDomain) StartKeyChallenge(_ context.Context, req lk.StartApplicationKeyChallengeRequest) (lk.StartApplicationKeyChallengeResponse, error) {
	d.calls++
	if err := rp.CheckKeyShape(req.KeyUsage, req.Algorithm, req.PublicKey, rp.Fingerprint(req.PublicKey)); err != nil {
		return lk.StartApplicationKeyChallengeResponse{}, err
	}
	if req.KeyUsage != lk.KeyUsageSign {
		return lk.StartApplicationKeyChallengeResponse{}, errors.New("this fake seals no challenges")
	}
	nonce := make([]byte, 32)
	rand.Read(nonce)
	id := fmt.Sprintf("challenge-%d", len(d.challenges)+1)
	d.challenges[id] = homeChallenge{nonce: nonce, usage: req.KeyUsage, algorithm: req.Algorithm, publicKey: req.PublicKey}
	return lk.StartApplicationKeyChallengeResponse{ChallengeId: id, ExpiresAt: d.now.Add(5 * time.Minute), Challenge: &nonce}, nil
}

func (d *homeDomain) live() []rp.ApplicationKeyRef {
	var out []rp.ApplicationKeyRef
	for _, k := range d.keys {
		if k.RevokedAt == nil {
			out = append(out, k)
		}
	}
	return out
}

func (d *homeDomain) AddKey(_ context.Context, req lk.AddApplicationKeyRequest) (lk.AddApplicationKeyResponse, error) {
	d.calls++
	d.adds++
	if d.onAdd != nil {
		d.onAdd()
	}
	if d.adds == d.failAddAt {
		return lk.AddApplicationKeyResponse{}, errors.New("unavailable")
	}
	a, err := rp.VerifyAddition(req.Request, d.live(), d.instance, d.now, 300)
	if err != nil {
		return lk.AddApplicationKeyResponse{}, err
	}
	c, ok := d.challenges[a.ChallengeId]
	if !ok || !bytes.Equal(c.nonce, a.Challenge) || !bytes.Equal(c.publicKey, a.PublicKey) || c.usage != a.KeyUsage || c.algorithm != a.Algorithm {
		return lk.AddApplicationKeyResponse{}, errors.New("the challenge does not match")
	}
	delete(d.challenges, a.ChallengeId)
	for _, k := range d.keys {
		if k.KeyID == a.KeyId {
			return lk.AddApplicationKeyResponse{}, errors.New("key id taken")
		}
	}
	d.keys = append(d.keys, rp.ApplicationKeyRef{KeyID: a.KeyId, KeyUsage: a.KeyUsage, Algorithm: a.Algorithm, PublicKey: a.PublicKey, Fingerprint: a.Fingerprint,
		CreatedAt: d.now.Add(-time.Second), ExpiresAt: d.now.Add(time.Duration(a.RequestedKeyLifetimeSeconds) * time.Second)})
	return lk.AddApplicationKeyResponse{}, nil
}

func (d *homeDomain) RevokeKey(_ context.Context, req lk.RevokeApplicationKeyRequest) (lk.RevokeApplicationKeyResponse, error) {
	d.calls++
	d.revokes++
	if d.revokes == d.failRevokeAt {
		return lk.RevokeApplicationKeyResponse{}, errors.New("unavailable")
	}
	if err := rp.VerifyRevocation(req.Revocation, d.keys, d.instance); err != nil {
		return lk.RevokeApplicationKeyResponse{}, err
	}
	for i := range d.keys {
		if d.keys[i].KeyID == req.Revocation.TargetKeyId {
			at := req.Revocation.RevokedAt
			d.keys[i].RevokedAt = &at
		}
	}
	d.revocations = append(d.revocations, req.Revocation)
	return lk.RevokeApplicationKeyResponse{RevokedAt: req.Revocation.RevokedAt}, nil
}

// oldKeyFile is a key file from before the post-quantum keys: three
// Ed25519 seeds, and no algorithm or key_usage.
const oldKeyFile = `{
  "application": {"subject_domain": "home.example.local", "subject_user_id": "magi-app", "application_id": "magi"},
  "instance_id": "magi-1",
  "keys": [
    {"key_id": "sign-1", "seed": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="},
    {"key_id": "sign-2", "seed": "AgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="},
    {"key_id": "sign-3", "seed": "AwAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}
  ]
}
`

func writeOld(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app-keys.json")
	if err := os.WriteFile(path, []byte(oldKeyFile), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func load(t *testing.T, path string) AppKeys {
	t.Helper()
	k, err := LoadAppKeys(path)
	if err != nil {
		t.Fatalf("load %s: %v", path, err)
	}
	return k
}

func keyIDs(k AppKeys) []string {
	var ids []string
	for _, key := range k.Keys {
		ids = append(ids, key.KeyID)
	}
	return ids
}

func TestOldKeyFileLoads(t *testing.T) {
	k := load(t, writeOld(t))
	held, err := k.held()
	if err != nil {
		t.Fatal(err)
	}
	for i, h := range held {
		var seed [32]byte
		seed[0] = byte(i + 1)
		pub, _ := rp.SigningPublicKey(lk.KeyAlgorithmEd25519, seed)
		if h.KeyUsage != lk.KeyUsageSign || h.Algorithm != lk.KeyAlgorithmEd25519 || !bytes.Equal(h.PublicKey, pub) {
			t.Fatalf("key %s: usage %v algorithm %v; want an Ed25519 signing key of its seed", h.KeyID, h.KeyUsage, h.Algorithm)
		}
	}
	s, err := k.grantSigner(beforeSunset)
	if err != nil || s.KeyID != "sign-1" || s.Algorithm != lk.KeyAlgorithmEd25519 {
		t.Fatalf("signer before the sunset: %q %v %v", s.KeyID, s.Algorithm, err)
	}
	if _, err := k.grantSigner(afterSunset); err == nil || !strings.Contains(err.Error(), "2027-01-21") {
		t.Fatalf("signer after the sunset: %v", err)
	}
}

func TestMigrateKeys(t *testing.T) {
	path := writeOld(t)
	old := load(t, path)
	home := newHomeDomain(t, old, beforeSunset)
	var saved AppKeys
	home.onAdd = func() {
		if home.adds == 1 {
			saved = load(t, path)
		}
	}
	res, err := MigrateKeys(context.Background(), home, old, path, func() time.Time { return beforeSunset })
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"sign-1-pq", "sign-2-pq", "sign-3-pq"}; !slices.Equal(res.Added, want) {
		t.Fatalf("added %v, want %v", res.Added, want)
	}
	if want := []string{"sign-1", "sign-2", "sign-3"}; !slices.Equal(res.Revoked, want) {
		t.Fatalf("revoked %v, want %v", res.Revoked, want)
	}
	// The new seeds are in the file before the home domain knows the keys.
	if want := []string{"sign-1", "sign-2", "sign-3", "sign-1-pq", "sign-2-pq", "sign-3-pq"}; !slices.Equal(keyIDs(saved), want) {
		t.Fatalf("file at the first addition has %v, want %v", keyIDs(saved), want)
	}

	k := load(t, path)
	if want := []string{"sign-1-pq", "sign-2-pq", "sign-3-pq"}; !slices.Equal(keyIDs(k), want) {
		t.Fatalf("file has %v, want %v", keyIDs(k), want)
	}
	if k.Application != old.Application || k.InstanceID != old.InstanceID {
		t.Fatalf("file identity changed: %+v %q", k.Application, k.InstanceID)
	}
	held, _ := k.held()
	attested := map[string]string{}
	for _, r := range home.live() {
		attested[r.KeyID] = r.Fingerprint
	}
	if len(attested) != 3 {
		t.Fatalf("home domain has %d live keys, want 3", len(attested))
	}
	for i, h := range held {
		if k.Keys[i].Algorithm != "ml_dsa_65" || k.Keys[i].KeyUsage != "sign" {
			t.Fatalf("key %s is %q %q", h.KeyID, k.Keys[i].Algorithm, k.Keys[i].KeyUsage)
		}
		if attested[h.KeyID] != h.Fingerprint() {
			t.Fatalf("key %s is not the key that the home domain attests", h.KeyID)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".app-keys-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	s, err := k.grantSigner(afterSunset)
	if err != nil || s.KeyID != "sign-1-pq" || s.Algorithm != lk.KeyAlgorithmMlDsa65 {
		t.Fatalf("signer after the sunset: %q %v %v", s.KeyID, s.Algorithm, err)
	}

	// A second run has nothing to do and does not change the file.
	before, _ := os.ReadFile(path)
	res, err = MigrateKeys(context.Background(), home, k, path, func() time.Time { return beforeSunset })
	if err != nil || len(res.Added) != 0 || len(res.Revoked) != 0 {
		t.Fatalf("second run: %+v %v", res, err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("second run changed the file")
	}
}

func TestMigrateKeysContinues(t *testing.T) {
	path := writeOld(t)
	home := newHomeDomain(t, load(t, path), beforeSunset)
	now := func() time.Time { return beforeSunset }
	ctx := context.Background()

	// The second addition fails: the file keeps the old keys and all the
	// new seeds.
	home.failAddAt = 2
	if _, err := MigrateKeys(ctx, home, load(t, path), path, now); err == nil {
		t.Fatal("no error from a failed addition")
	}
	k := load(t, path)
	if len(k.Keys) != 6 {
		t.Fatalf("file has %v after the failed addition", keyIDs(k))
	}
	seeds := map[string]string{}
	for _, key := range k.Keys {
		seeds[key.KeyID] = key.Seed
	}

	// The next run adds the other keys with the saved seeds. Its second
	// revocation fails.
	home.adds, home.failAddAt, home.failRevokeAt = 0, 0, 2
	res, err := MigrateKeys(ctx, home, k, path, now)
	if err == nil {
		t.Fatal("no error from a failed revocation")
	}
	if want := []string{"sign-2-pq", "sign-3-pq"}; !slices.Equal(res.Added, want) {
		t.Fatalf("second run added %v, want %v", res.Added, want)
	}
	k = load(t, path)
	for _, key := range k.Keys {
		if seeds[key.KeyID] != key.Seed {
			t.Fatalf("the seed of %s changed", key.KeyID)
		}
	}
	if len(k.Keys) != 6 {
		t.Fatalf("file has %v after the failed revocation", keyIDs(k))
	}

	// The last run revokes the two old keys that are left.
	home.revokes, home.failRevokeAt = 0, 0
	res, err = MigrateKeys(ctx, home, k, path, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 0 || !slices.Equal(res.Revoked, []string{"sign-2", "sign-3"}) {
		t.Fatalf("last run: added %v, revoked %v", res.Added, res.Revoked)
	}
	if want := []string{"sign-1-pq", "sign-2-pq", "sign-3-pq"}; !slices.Equal(keyIDs(load(t, path)), want) {
		t.Fatalf("file has %v, want %v", keyIDs(load(t, path)), want)
	}
}

func TestMigrateKeysAfterTheSunset(t *testing.T) {
	path := writeOld(t)
	home := newHomeDomain(t, load(t, path), afterSunset)
	_, err := MigrateKeys(context.Background(), home, load(t, path), path, func() time.Time { return afterSunset })
	var ke *rp.ApplicationKeyError
	if !errors.As(err, &ke) || ke.Kind != rp.ErrClassicalSunset {
		t.Fatalf("error %v, want the classical sunset", err)
	}
	if b, _ := os.ReadFile(path); string(b) != oldKeyFile {
		t.Fatal("the file changed")
	}
	if home.calls != 0 {
		t.Fatalf("%d calls to the home domain", home.calls)
	}
}

func seed64(t *testing.T, seed [32]byte) string {
	t.Helper()
	return base64.StdEncoding.EncodeToString(seed[:])
}

func TestGrantSignerSelectsByUse(t *testing.T) {
	_, pqSeed, err := rp.GenerateSigningKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	_, agreeSeed, err := rp.GenerateKemKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	var k AppKeys
	k.Application.SubjectDomain, k.Application.SubjectUserID, k.Application.ApplicationID = "home.example.local", "magi-app", "magi"
	k.InstanceID = "magi-1"

	// The keys before the ML-DSA key have seeds that do not decode: the
	// selection must not read them.
	k.Keys = []AppKey{
		{KeyID: "agree-1", Seed: "not a seed", Algorithm: "x_wing", KeyUsage: "agree"},
		{KeyID: "classical", Seed: "not a seed"},
		{KeyID: "sign-pq", Seed: seed64(t, pqSeed), Algorithm: "ml_dsa_65", KeyUsage: "sign"},
	}
	s, err := k.grantSigner(afterSunset)
	if err != nil || s.KeyID != "sign-pq" || s.Algorithm != lk.KeyAlgorithmMlDsa65 {
		t.Fatalf("signer: %q %v %v", s.KeyID, s.Algorithm, err)
	}

	// A set with an agree key and no signing key.
	k.Keys = []AppKey{{KeyID: "agree-1", Seed: seed64(t, agreeSeed), Algorithm: "x_wing", KeyUsage: "agree"}}
	if _, err := k.grantSigner(beforeSunset); err == nil || err.Error() != "application keys: there is no signing key" {
		t.Fatalf("signer of agree keys only: %v", err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	b, _ := json.Marshal(k)
	os.WriteFile(path, b, 0o600)
	if _, err := LoadAppKeys(path); err == nil || err.Error() != "application keys: there is no signing key" {
		t.Fatalf("load of agree keys only: %v", err)
	}
	if _, err := NewGrantee(k, nil, nil); err == nil {
		t.Fatal("grantee with no signing key")
	}

	// A mixed set loads, and its agree key has the X-Wing public key.
	k.Keys = append(k.Keys, AppKey{KeyID: "sign-pq", Seed: seed64(t, pqSeed), Algorithm: "ml_dsa_65", KeyUsage: "sign"})
	b, _ = json.Marshal(k)
	os.WriteFile(path, b, 0o600)
	held, err := load(t, path).held()
	if err != nil {
		t.Fatal(err)
	}
	if pub, _ := rp.KemPublicKey(agreeSeed); held[0].KeyUsage != lk.KeyUsageAgree || !bytes.Equal(held[0].PublicKey, pub) {
		t.Fatal("the agree key does not have its X-Wing public key")
	}
}

func TestLoadAppKeysRefuses(t *testing.T) {
	seed := "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	for name, tc := range map[string]struct {
		keys []AppKey
		want string
	}{
		"x25519 agree":     {[]AppKey{{KeyID: "s", Seed: seed}, {KeyID: "a", Seed: seed, Algorithm: "x25519", KeyUsage: "agree"}}, "not one of its key_usage"},
		"x_wing sign":      {[]AppKey{{KeyID: "s", Seed: seed, Algorithm: "x_wing"}}, "not one of its key_usage"},
		"unknown":          {[]AppKey{{KeyID: "s", Seed: seed, Algorithm: "rsa"}}, "unknown algorithm"},
		"usage":            {[]AppKey{{KeyID: "s", Seed: seed, KeyUsage: "encrypt"}}, "key_usage must be sign or agree"},
		"same key_id":      {[]AppKey{{KeyID: "s", Seed: seed}, {KeyID: "s", Seed: seed}}, "two times"},
		"short seed":       {[]AppKey{{KeyID: "s", Seed: "AQID"}}, "not 32 bytes"},
		"no key_id":        {[]AppKey{{Seed: seed}}, "no key_id"},
		"no keys":          {nil, "are required"},
		"seed not base 64": {[]AppKey{{KeyID: "s", Seed: "%%%"}}, "not 32 bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			var k AppKeys
			k.Application.SubjectDomain, k.Application.SubjectUserID, k.Application.ApplicationID = "home.example.local", "magi-app", "magi"
			k.InstanceID = "magi-1"
			k.Keys = tc.keys
			path := filepath.Join(t.TempDir(), "keys.json")
			b, _ := json.Marshal(k)
			os.WriteFile(path, b, 0o600)
			_, err := LoadAppKeys(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), seed) {
				t.Fatal("the error has the seed")
			}
		})
	}
}

func TestGenerateAppKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app-keys.json")
	if err := GenerateAppKeys(path, "home.example.local", "magi-app", "magi", "magi-1"); err != nil {
		t.Fatal(err)
	}
	k := load(t, path)
	if want := []string{"sign-1", "sign-2", "sign-3"}; !slices.Equal(keyIDs(k), want) {
		t.Fatalf("keys %v, want %v", keyIDs(k), want)
	}
	for _, key := range k.Keys {
		if key.Algorithm != "ml_dsa_65" || key.KeyUsage != "sign" {
			t.Fatalf("key %s is %q %q", key.KeyID, key.Algorithm, key.KeyUsage)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if _, err := NewGrantee(k, nil, nil); err != nil {
		t.Fatal(err)
	}
	// The migration has nothing to do for these keys.
	home := newHomeDomain(t, k, beforeSunset)
	if res, err := MigrateKeys(context.Background(), home, k, path, nil); err != nil || len(res.Added) != 0 || home.calls != 0 {
		t.Fatalf("migration of new keys: %+v %v, %d calls", res, err, home.calls)
	}
	if err := GenerateAppKeys(path, "home.example.local", "magi-app", "magi", "magi-1"); err == nil {
		t.Fatal("generate replaced a file")
	}
}
