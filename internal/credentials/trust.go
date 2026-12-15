package credentials

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strconv"
	"strings"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

// ManifestTrustState is local, profile-scoped public trust metadata. Head is
// the highest verified manifest, never merely a pointer received over HTTP.
type ManifestTrustState struct {
	Profile       ProfileID               `json:"profile"`
	AccountID     string                  `json:"account_id"`
	ConnectionID  string                  `json:"connection_id"`
	ProtocolKeyID string                  `json:"protocol_key_id"`
	SigningKeyID  string                  `json:"signing_key_id"`
	Root          authproto.ManifestTrust `json:"root"`
	Head          authproto.ManifestHead  `json:"head"`
	AcceptedAt    int64                   `json:"accepted_at"`
}

func canonicalProfileID(id ProfileID) ProfileID {
	if id.Name == "" {
		id.Name = "default"
	}
	id.Name = strings.ToLower(id.Name)
	id.Service = strings.ToLower(id.Service)
	return id
}

func (t ManifestTrustState) valid() bool {
	id := canonicalProfileID(t.Profile)
	return id == t.Profile && id.Service == "github" && ValidProfileName(id.Name) &&
		id.Registration == authproto.GitHubRegistration(t.Root.ClientID) &&
		authproto.ValidGitHubAccountID(t.AccountID) && authproto.Valid(t.ConnectionID) &&
		authproto.Valid(t.ProtocolKeyID) && authproto.Valid(t.SigningKeyID) && t.Root.Valid() && t.Head.MatchesTrust(t.Root) &&
		t.ProtocolKeyID != t.Root.RootKeyID && t.AcceptedAt >= t.Root.NotBefore && t.AcceptedAt <= 253402300799
}

func (t ManifestTrustState) matches(p Profile, id ProfileID) bool {
	return t.valid() && t.Profile == canonicalProfileID(id) && p.Enrollment != nil &&
		t.AccountID == p.AccountID && t.ConnectionID == p.ConnectionID &&
		t.Root.Origin == p.Enrollment.Origin && t.Root.ClientID == p.Enrollment.AppID &&
		t.ProtocolKeyID == authproto.Ed25519KeyID(p.Enrollment.PublicKey()) && t.SigningKeyID == p.Enrollment.KeyID
}

// Matches checks the complete local identity, including the selected profile.
func (t ManifestTrustState) Matches(p Profile, id ProfileID) bool { return t.matches(p, id) }

func (p OperationPin) Valid(bound bool) bool { return p.valid(bound) }

// OperationPin is immutable after binding a lease. It contains public data
// only and is stored both in the journal and the protected operation record.
type OperationPin struct {
	Trust           ManifestTrustState     `json:"trust"`
	SenderKeyID     string                 `json:"sender_key_id"`
	SenderPublicKey string                 `json:"sender_public_key"`
	OperationID     string                 `json:"operation_id"`
	Generation      uint64                 `json:"generation"`
	RecipientKeyID  string                 `json:"recipient_key_id"`
	Lease           authproto.RefreshLease `json:"lease"`
	LeaseDigest     string                 `json:"lease_digest"`
}

func (p OperationPin) valid(bound bool) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(p.SenderPublicKey)
	id, keyErr := recovery.SenderKeyID(raw)
	if !p.Trust.valid() || err != nil || keyErr != nil || id != p.SenderKeyID ||
		!authproto.Valid(p.OperationID) || !authproto.Valid(p.RecipientKeyID) || p.Generation == ^uint64(0) {
		return false
	}
	if !bound {
		return p.Lease == (authproto.RefreshLease{}) && p.LeaseDigest == ""
	}
	l := p.Lease
	digest, err := l.Digest()
	return err == nil && l.Protocol == authproto.LeaseProtocolV2 && l.Origin == p.Trust.Root.Origin &&
		l.ClientID == p.Trust.Root.ClientID && l.AccountID == p.Trust.AccountID &&
		l.ConnectionID == p.Trust.ConnectionID && l.SigningKeyID == p.Trust.SigningKeyID &&
		l.OperationID == p.OperationID && l.ExpectedGeneration == strconv.FormatUint(p.Generation, 10) &&
		l.RecipientKeyID == p.RecipientKeyID && l.SenderKeyID == p.SenderKeyID &&
		l.ManifestRootKeyID == p.Trust.Root.RootKeyID && l.ManifestRootEpoch == p.Trust.Root.RootEpoch &&
		l.ManifestVersion == p.Trust.Head.ManifestVersion && l.ManifestDigest == p.Trust.Head.ManifestDigest &&
		p.LeaseDigest == base64.RawURLEncoding.EncodeToString(digest[:])
}

func encodeMetadata(v any) string {
	data, err := json.Marshal(v)
	if err != nil || len(data) > maxBlob {
		return ""
	}
	return string(data)
}

func decodeMetadata(data string, out any) bool {
	if len(data) == 0 || len(data) > maxBlob || authproto.Decode([]byte(data), out) != nil {
		return false
	}
	canonical, err := json.Marshal(out)
	return err == nil && string(canonical) == data
}

// The vault has a 2560-byte limit. Encode the operation pin compactly,
// reconstructing only fields that the canonical lease derives from the tuple.
func encodePin(p OperationPin) string {
	bound := p.LeaseDigest != ""
	if !p.valid(bound) {
		return ""
	}
	t := p.Trust
	out := []byte{1}
	out = appendField(out, t.Profile.Name)
	out = appendField(out, t.Root.Origin)
	out = appendField(out, t.Root.ClientID)
	out = appendField(out, t.AccountID)
	for _, value := range []string{t.ConnectionID, t.ProtocolKeyID, t.SigningKeyID, t.Root.RootPublicKey,
		t.Head.ManifestDigest, p.SenderPublicKey, p.OperationID, p.RecipientKeyID} {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
		if err != nil || len(raw) != 32 {
			return ""
		}
		out = append(out, raw...)
	}
	epoch, e1 := strconv.ParseUint(t.Root.RootEpoch, 10, 64)
	version, e2 := strconv.ParseUint(t.Head.ManifestVersion, 10, 64)
	if e1 != nil || e2 != nil {
		return ""
	}
	for _, n := range []uint64{epoch, uint64(t.Root.NotBefore), version, uint64(t.AcceptedAt), p.Generation} {
		out = binary.BigEndian.AppendUint64(out, n)
	}
	if bound {
		id, err := base64.RawURLEncoding.Strict().DecodeString(p.Lease.LeaseID)
		issued, e := strconv.ParseUint(p.Lease.IssuedAt, 10, 64)
		if err != nil || len(id) != 32 || e != nil {
			return ""
		}
		out = append(out, 1)
		out = append(out, id...)
		out = binary.BigEndian.AppendUint64(out, issued)
	} else {
		out = append(out, 0)
	}
	return string(out)
}

func decodePin(data string, out *OperationPin) bool {
	r := recordReader{data: []byte(data)}
	version := r.take(1)
	if len(version) != 1 || version[0] != 1 {
		return false
	}
	name, origin, app, account := r.field(), r.field(), r.field(), r.field()
	values := make([]string, 8)
	for i := range values {
		values[i] = base64.RawURLEncoding.EncodeToString(r.take(32))
	}
	epoch, notBefore, headVersion, accepted, generation := r.number(), r.number(), r.number(), r.number(), r.number()
	flag := r.take(1)
	if len(flag) != 1 || flag[0] > 1 {
		return false
	}
	root := authproto.ManifestTrust{Algorithm: "Ed25519", ClientID: app, Origin: origin,
		NotBefore: int64(notBefore), Protocol: authproto.ManifestTrustProtocol, RootEpoch: strconv.FormatUint(epoch, 10),
		RootPublicKey: values[3]}
	if raw, err := base64.RawURLEncoding.Strict().DecodeString(values[3]); err == nil {
		root.RootKeyID = authproto.Ed25519KeyID(raw)
	}
	head := authproto.ManifestHead{ClientID: app, Origin: origin, RootEpoch: root.RootEpoch, RootKeyID: root.RootKeyID,
		ManifestVersion: strconv.FormatUint(headVersion, 10), ManifestDigest: values[4]}
	t := ManifestTrustState{Profile: ProfileID{Service: "github", Registration: authproto.GitHubRegistration(app), Name: name},
		AccountID: account, ConnectionID: values[0], ProtocolKeyID: values[1], SigningKeyID: values[2],
		Root: root, Head: head, AcceptedAt: int64(accepted)}
	sender, _ := base64.RawURLEncoding.Strict().DecodeString(values[5])
	senderID, _ := recovery.SenderKeyID(sender)
	p := OperationPin{Trust: t, SenderKeyID: senderID, SenderPublicKey: values[5], OperationID: values[6],
		RecipientKeyID: values[7], Generation: generation}
	if flag[0] == 1 {
		leaseID := base64.RawURLEncoding.EncodeToString(r.take(32))
		issued := r.number()
		p.Lease = authproto.NewRefreshLeaseV2(authproto.LeaseTuple{AccountID: account, ClientID: app,
			ConnectionID: t.ConnectionID, ExpectedGeneration: strconv.FormatUint(generation, 10), OperationID: p.OperationID,
			Origin: origin, RecipientKeyID: p.RecipientKeyID, SigningKeyID: t.SigningKeyID, SenderKeyID: senderID,
			ManifestRootEpoch: root.RootEpoch, ManifestRootKeyID: root.RootKeyID,
			ManifestVersion: head.ManifestVersion, ManifestDigest: head.ManifestDigest}, int64(issued))
		p.Lease.LeaseID = leaseID
		digest, err := p.Lease.Digest()
		if err != nil {
			return false
		}
		p.LeaseDigest = base64.RawURLEncoding.EncodeToString(digest[:])
	}
	if r.invalid || len(r.data) != 0 || encodePin(p) != data {
		return false
	}
	*out = p
	return true
}

// AdvanceManifestTrust commits only a verified, monotonic head for the same
// connection. Network verification must complete before acquiring this lock.
func (s *Store) AdvanceManifestTrust(ctx context.Context, id ProfileID, expected ManifestTrustState,
	head authproto.ManifestHead, at int64) error {
	return s.WithProfile(ctx, id, func(edit *Edit) error {
		p, err := edit.Current()
		if err != nil {
			return err
		}
		if p.Trust == nil || !p.Trust.matches(p, id) || !head.MatchesTrust(expected.Root) ||
			p.Trust.Profile != expected.Profile || p.Trust.AccountID != expected.AccountID ||
			p.Trust.ConnectionID != expected.ConnectionID || p.Trust.ProtocolKeyID != expected.ProtocolKeyID ||
			p.Trust.SigningKeyID != expected.SigningKeyID || p.Trust.Root != expected.Root ||
			head.Version() < p.Trust.Head.Version() ||
			(head.Version() == p.Trust.Head.Version() && head != p.Trust.Head) ||
			(head.Version() > p.Trust.Head.Version() && *p.Trust != expected) ||
			at < expected.Root.NotBefore || at > 253402300799 {
			return ErrConnectionMismatch
		}
		if head == p.Trust.Head {
			return nil
		}
		next := *p.Trust
		next.Head, next.AcceptedAt = head, at
		p.Trust = &next
		edit.Replace(p)
		return nil
	})
}
