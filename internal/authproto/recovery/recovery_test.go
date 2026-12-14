package recovery

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"boba/internal/authproto"
)

func testKey(t *testing.T, now time.Time) (PrivateKey, SenderKey) {
	t.Helper()
	key, err := GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	public, err := key.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	id, err := SenderKeyID(public[:])
	if err != nil {
		t.Fatal(err)
	}
	return key, SenderKey{KeyID: id, PublicKey: base64.RawURLEncoding.EncodeToString(public[:]),
		NotBefore: now.Add(-time.Hour).Unix(), NotAfter: now.Add(time.Hour).Unix()}
}

type fixture struct {
	now               time.Time
	context           Context
	result            Result
	sender, recipient PrivateKey
	public            [32]byte
	root              ed25519.PrivateKey
	manifest          Manifest
	trust             *Trust
	pin               Pin
}

func testFixture(t *testing.T) fixture {
	t.Helper()
	f := fixture{now: time.Unix(1_800_000_000, 0)}
	var entry SenderKey
	f.sender, entry = testKey(t, f.now)
	f.recipient, _ = testKey(t, f.now)
	var err error
	f.public, err = f.recipient.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	f.context = Context{Operation: Operation{Connection: Connection{
		Origin: "https://broker.example", ClientID: "fixture-app", AccountID: "42",
		ConnectionID: authproto.Random(), SigningKeyID: authproto.Random(),
	}, OperationID: authproto.Random(), SenderKeyID: entry.KeyID, ExpectedGeneration: 5}, RecoveryExpires: f.now.Add(24 * time.Hour).Unix()}
	f.result = Result{AccessExpires: f.now.Add(time.Hour).Unix(), RefreshExpires: f.now.Add(48 * time.Hour).Unix(),
		AccessToken: "ghu_fixture_access", RefreshToken: "ghr_fixture_refresh", AccountID: f.context.AccountID, CommitReceipt: authproto.Random()}
	pub, root, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.root = root
	f.manifest = Manifest{Protocol: ManifestProtocol, ClientID: f.context.ClientID, Origin: f.context.Origin,
		Version: "1", Keys: []SenderKey{entry}, NotBefore: f.now.Add(-time.Hour).Unix(), ExpiresAt: f.now.Add(time.Hour).Unix()}
	data := manifestBytes(t, f.manifest)
	f.trust, err = NewTrust(f.context.Connection, pub, data, ed25519.Sign(root, data), f.now)
	if err != nil {
		t.Fatal(err)
	}
	f.pin, err = f.trust.Pin(f.context.Operation, f.now)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func manifestBytes(t *testing.T, manifest Manifest) []byte {
	t.Helper()
	data, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (f fixture) seal(t *testing.T) Envelope {
	t.Helper()
	envelope, err := Seal(f.pin, f.context, f.sender, f.public[:], f.result, f.now)
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}

func TestEnvelopeOperationBinding(t *testing.T) {
	f := testFixture(t)
	envelope := f.seal(t)
	if got, err := Open(f.pin, f.context, f.recipient, envelope, f.now); err != nil || got != f.result {
		t.Fatalf("recovery result mismatch: %v", err)
	}
	for _, test := range []struct {
		name   string
		change func(*Context, *Envelope)
	}{
		{"operation", func(c *Context, _ *Envelope) { c.OperationID = authproto.Random() }},
		{"generation", func(c *Context, _ *Envelope) { c.ExpectedGeneration++ }},
		{"authoritative expiry", func(c *Context, e *Envelope) { c.RecoveryExpires++; e.RecoveryExpires++ }},
		{"reported expiry", func(_ *Context, e *Envelope) { e.RecoveryExpires++ }},
		{"claimed key identity", func(_ *Context, e *Envelope) { e.SenderKeyID = authproto.Random() }},
		{"ciphertext", func(_ *Context, e *Envelope) { e.Ciphertext[0] ^= 1 }},
		{"invalid encapsulation", func(_ *Context, e *Envelope) { e.EncapsulatedKey = [32]byte{} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, e := f.context, envelope
			e.Ciphertext = bytes.Clone(e.Ciphertext)
			test.change(&c, &e)
			pin, err := f.trust.Pin(c.Operation, f.now)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := Open(pin, c, f.recipient, e, f.now); err == nil || got != (Result{}) {
				t.Fatal("altered recovery returned credentials")
			}
		})
	}
	other, _ := testKey(t, f.now)
	if _, err := Seal(f.pin, f.context, other, f.public[:], f.result, f.now); !errors.Is(err, ErrKey) {
		t.Fatal("a different sender private key was accepted")
	}
	if _, err := Open(f.pin, f.context, other, envelope, f.now); !errors.Is(err, ErrEnvelope) {
		t.Fatal("a different recipient opened the result")
	}
	if _, err := Open(f.pin, f.context, f.recipient, envelope, time.Unix(f.context.RecoveryExpires, 0)); !errors.Is(err, ErrContext) {
		t.Fatal("expired recovery was accepted")
	}
	if got, err := Open(f.pin, f.context, f.recipient, envelope, f.now.Add(2*time.Hour)); err != nil || got != f.result {
		t.Fatal("operation could not recover after the access token or manifest expired")
	}
	if strings.Contains(fmt.Sprintf("%#v", f.result), f.result.AccessToken) || strings.Contains(fmt.Sprintf("%#v", envelope), "Ciphertext") {
		t.Fatal("sensitive recovery material was formatted")
	}
	if _, err := json.Marshal(f.result); err == nil {
		t.Fatal("plaintext result can be serialized directly")
	}
}

func TestContextCanonicalEncoding(t *testing.T) {
	id := strings.Repeat("A", 42) + "E"
	c := Context{Operation: Operation{Connection: Connection{Origin: "https://broker.example", ClientID: "fixture-app",
		AccountID: "42", ConnectionID: id, SigningKeyID: id}, OperationID: id, SenderKeyID: id,
		ExpectedGeneration: 9007199254740993}, RecoveryExpires: 1800000000}
	want := `{"account_id":"42","client_id":"fixture-app","connection_id":"` + id + `","expected_generation":"9007199254740993",` +
		`"operation_id":"` + id + `","origin":"https://broker.example","recovery_expires_at":"1800000000",` +
		`"result_generation":"9007199254740994","sender_key_id":"` + id + `","signing_key_id":"` + id + `"}`
	data, err := c.Canonical()
	if err != nil || string(data) != want {
		t.Fatalf("unexpected canonical representation: %v", err)
	}
	if parsed, err := ParseContext([]byte(want)); err != nil || parsed != c {
		t.Fatal("canonical context did not round trip")
	}
	for _, invalid := range []string{
		want + "\n", strings.Replace(want, `"42"`, `"042"`, 1), strings.Replace(want, `"42"`, `"\u00342"`, 1),
		strings.Replace(want, `"9007199254740993"`, `9007199254740993`, 1), strings.Replace(want, `9007199254740994`, `9007199254740995`, 1),
		strings.Replace(want, `"fixture-app"`, `"fixture-app","client_id":"fixture-app"`, 1),
		strings.Replace(want, `https://broker.example`, `https://broker.example:443`, 1),
	} {
		if _, err := ParseContext([]byte(invalid)); !errors.Is(err, ErrContext) {
			t.Fatal("noncanonical or malformed context was accepted")
		}
	}
}

func contextFieldChanges() map[string]string {
	return map[string]string{
		"account_id": "43", "client_id": "different-app", "connection_id": authproto.Random(),
		"expected_generation": "6", "operation_id": authproto.Random(), "origin": "https://other-broker.example",
		"recovery_expires_at": "1800086401", "result_generation": "7", "sender_key_id": authproto.Random(),
		"signing_key_id": authproto.Random(),
	}
}

func decodeContextFields(t *testing.T, c Context) ([]byte, map[string]string) {
	t.Helper()
	canonical, err := c.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]string
	if err := json.Unmarshal(canonical, &fields); err != nil {
		t.Fatal(err)
	}
	return canonical, fields
}

func encodeContextFields(t *testing.T, fields map[string]string) []byte {
	t.Helper()
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestContextCanonicalInputsAndFieldChanges(t *testing.T) {
	f := testFixture(t)
	canonical, fields := decodeContextFields(t, f.context)
	if again, err := f.context.Canonical(); err != nil || !bytes.Equal(again, canonical) {
		t.Fatal("identical context produced different canonical bytes")
	}

	// Demonstrate semantic ordering independence separately from the strict
	// wire parser: equivalent JSON objects decode to the same field values.
	// The outer protocol still requires the exact canonical wire order.
	entries := bytes.Split(canonical[1:len(canonical)-1], []byte(","))
	slices.Reverse(entries)
	reordered := append([]byte{'{'}, bytes.Join(entries, []byte(","))...)
	reordered = append(reordered, '}')
	if bytes.Equal(reordered, canonical) {
		t.Fatal("test did not change key order")
	}
	var reorderedFields map[string]string
	if err := json.Unmarshal(reordered, &reorderedFields); err != nil || !maps.Equal(fields, reorderedFields) {
		t.Fatalf("reordering changed the object values: %v", err)
	}
	if _, err := ParseContext(reordered); !errors.Is(err, ErrContext) {
		t.Fatal("noncanonical wire key order was accepted")
	}
	typed, err := ParseContext(encodeContextFields(t, reorderedFields))
	if err != nil || typed != f.context {
		t.Fatalf("equivalent values did not reconstruct the same context: %v", err)
	}
	if again, err := typed.Canonical(); err != nil || !bytes.Equal(again, canonical) {
		t.Fatal("equivalent object order produced different canonical bytes")
	}

	for name, replacement := range contextFieldChanges() {
		t.Run(name, func(t *testing.T) {
			missing := maps.Clone(fields)
			delete(missing, name)
			if _, err := ParseContext(encodeContextFields(t, missing)); !errors.Is(err, ErrContext) {
				t.Fatal("missing required field was accepted")
			}
			invalid := maps.Clone(fields)
			invalid[name] = ""
			if _, err := ParseContext(encodeContextFields(t, invalid)); !errors.Is(err, ErrContext) {
				t.Fatal("empty required field was accepted")
			}
			changed := maps.Clone(fields)
			changed[name] = replacement
			if name == "result_generation" {
				if _, err := ParseContext(encodeContextFields(t, changed)); !errors.Is(err, ErrContext) {
					t.Fatal("result generation can vary independently of the expected generation")
				}
				return
			}
			if name == "expected_generation" {
				changed["result_generation"] = "7"
			}
			typed, err := ParseContext(encodeContextFields(t, changed))
			if err != nil {
				t.Fatalf("valid field substitution was rejected: %v", err)
			}
			if got, err := typed.Canonical(); err != nil || bytes.Equal(got, canonical) {
				t.Fatal("changed field did not change authenticated context bytes")
			}
		})
	}
}

func TestOpenAuthenticatesEveryContextField(t *testing.T) {
	f := testFixture(t)
	canonical, fields := decodeContextFields(t, f.context)
	plaintext, err := json.Marshal(resultJSON(f.result))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(plaintext)
	recipient, err := publicKey(f.public[:])
	if err != nil {
		t.Fatal(err)
	}
	sealWithAAD := func(t *testing.T, sender PrivateKey, aad []byte) Envelope {
		t.Helper()
		enc, ct, err := sealAuth(rand.Reader, sender.key, recipient, []byte(Info), aad, plaintext)
		if err != nil || len(enc) != 32 {
			t.Fatalf("seal binding fixture: %v", err)
		}
		return Envelope{SenderKeyID: f.context.SenderKeyID, RecoveryExpires: f.context.RecoveryExpires,
			EncapsulatedKey: [32]byte(enc), Ciphertext: ct}
	}
	if got, err := Open(f.pin, f.context, f.recipient, sealWithAAD(t, f.sender, canonical), f.now); err != nil || got != f.result {
		t.Fatalf("positive control did not open: %v", err)
	}
	for name, replacement := range contextFieldChanges() {
		t.Run(name, func(t *testing.T) {
			changed := maps.Clone(fields)
			changed[name] = replacement
			if changed[name] == fields[name] {
				t.Fatal("test did not change the field")
			}
			// Use the established sender and unchanged pin and metadata, so
			// the failure must occur while authenticating the changed AAD.
			envelope := sealWithAAD(t, f.sender, encodeContextFields(t, changed))
			if got, err := Open(f.pin, f.context, f.recipient, envelope, f.now); !errors.Is(err, ErrEnvelope) || got != (Result{}) {
				t.Fatal("ciphertext with a different authenticated field was accepted")
			}
		})
	}
	t.Run("sender selected from trusted pin", func(t *testing.T) {
		other, entry := testKey(t, f.now)
		envelope := sealWithAAD(t, other, canonical)
		if got, err := Open(f.pin, f.context, f.recipient, envelope, f.now); !errors.Is(err, ErrEnvelope) || got != (Result{}) {
			t.Fatal("ciphertext from an unpinned sender accepted under the expected ID")
		}
		envelope.SenderKeyID = entry.KeyID
		if got, err := Open(f.pin, f.context, f.recipient, envelope, f.now); !errors.Is(err, ErrContext) || got != (Result{}) {
			t.Fatal("envelope sender ID replaced the trusted pin")
		}
	})
}

func TestMalformedRecoveryKeys(t *testing.T) {
	for _, raw := range [][]byte{nil, make([]byte, 31), make([]byte, 33), make([]byte, 32)} {
		if _, err := ImportPrivateKey(raw); !errors.Is(err, ErrKey) {
			t.Fatal("invalid private key was accepted")
		}
		if _, err := SenderKeyID(raw); !errors.Is(err, ErrKey) {
			t.Fatal("invalid public key was accepted")
		}
	}
	lowOrder := [32]byte{1}
	noncanonical := bytes.Repeat([]byte{0xff}, 32)
	noncanonical[0], noncanonical[31] = 0xed, 0x7f // 2^255-19
	for _, raw := range [][]byte{lowOrder[:], noncanonical} {
		if _, err := SenderKeyID(raw); !errors.Is(err, ErrKey) {
			t.Fatal("invalid X25519 point was accepted")
		}
	}
}

func TestManifestRotationAndRevocation(t *testing.T) {
	f := testFixture(t)
	envelope := f.seal(t)
	_, nextKey := testKey(t, f.now)
	update := func(m Manifest) error {
		data := manifestBytes(t, m)
		return f.trust.Update(f.context.Origin, data, ed25519.Sign(f.root, data), f.now)
	}
	next := f.manifest
	next.Version, next.Keys = "2", []SenderKey{nextKey}
	data := manifestBytes(t, next)
	for _, test := range []struct {
		origin          string
		data, signature []byte
	}{
		{"https://other.example", data, ed25519.Sign(f.root, data)},
		{f.context.Origin, data, make([]byte, ed25519.SignatureSize)},
		{f.context.Origin, append(bytes.Clone(data), '\n'), ed25519.Sign(f.root, append(bytes.Clone(data), '\n'))},
	} {
		if err := f.trust.Update(test.origin, test.data, test.signature, f.now); !errors.Is(err, ErrManifest) {
			t.Fatal("untrusted manifest was accepted")
		}
	}
	wrongApp := next
	wrongApp.ClientID = "different-app"
	if err := update(wrongApp); !errors.Is(err, ErrManifest) {
		t.Fatal("manifest for a different App was accepted")
	}
	if err := update(next); err != nil {
		t.Fatal(err)
	}
	if err := update(f.manifest); !errors.Is(err, ErrManifest) {
		t.Fatal("manifest rollback was accepted")
	}
	conflict := f.manifest
	conflict.Version = next.Version
	if err := update(conflict); !errors.Is(err, ErrManifest) {
		t.Fatal("same-version replacement was accepted")
	}
	if _, err := f.trust.Pin(f.context.Operation, f.now); !errors.Is(err, ErrKey) {
		t.Fatal("retired key was pinned to a new attempt")
	}
	if _, err := Open(f.pin, f.context, f.recipient, envelope, f.now); err != nil {
		t.Fatalf("rotation broke an outstanding pin: %v", err)
	}
	badID := next
	entry := nextKey
	entry.KeyID = f.context.SenderKeyID
	badID.Keys = []SenderKey{entry}
	if _, err := badID.Canonical(); !errors.Is(err, ErrManifest) {
		t.Fatal("reused key ID was accepted for new key bytes")
	}
	revoked := f.manifest
	entry = f.manifest.Keys[0]
	entry.Revoked = true
	revoked.Version, revoked.Keys = "3", []SenderKey{entry}
	if err := update(revoked); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(f.pin, f.context, f.recipient, envelope, f.now); !errors.Is(err, ErrKey) {
		t.Fatal("revoked key was accepted for outstanding recovery")
	}
	next.Version = "4"
	if err := update(next); !errors.Is(err, ErrManifest) {
		t.Fatal("manifest dropped a previous revocation")
	}
}
