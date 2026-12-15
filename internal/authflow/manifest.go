package authflow

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
	"boba/internal/credentials"
)

var ErrManifestTrust = errors.New("GitHub manifest trust could not be verified; preserve the profile and reconnect if the problem persists")

// ReleaseTrust is supplied by a trusted distribution or explicitly by a
// developer. Neither key is learned from the broker's network response.
type ReleaseTrust struct {
	Origin, ClientID, ProtocolKey string
	ManifestRoot                  authproto.ManifestTrust
}

// These public values are provisioned by the release build. Empty values fail
// closed; no key is discovered from an arbitrary broker.
var (
	projectBrokerOrigin  string
	projectAppID         = "Iv23liK1SjCHi6w1hVNV"
	projectProtocolKey   string
	projectRootPublicKey string
	projectRootEpoch     string
	projectRootNotBefore string
)

// ProjectReleaseTrust resolves only the build's pinned origin and App.
func ProjectReleaseTrust(origin, app string) (ReleaseTrust, error) {
	at, err := strconv.ParseInt(projectRootNotBefore, 10, 64)
	if err != nil || origin != projectBrokerOrigin || app != projectAppID {
		return ReleaseTrust{}, ErrManifestTrust
	}
	return DevelopmentReleaseTrust(origin, app, projectProtocolKey, projectRootPublicKey, projectRootEpoch, at)
}

func ProjectGitHubReleaseTrust(app string) (ReleaseTrust, error) {
	return ProjectReleaseTrust(projectBrokerOrigin, app)
}

// DevelopmentReleaseTrust accepts explicitly provisioned public pins. Callers
// must obtain them out of band from the operator of the development broker.
func DevelopmentReleaseTrust(origin, app, protocolKey, rootKey, epoch string, notBefore int64) (ReleaseTrust, error) {
	root, err := base64.RawURLEncoding.Strict().DecodeString(rootKey)
	if err != nil || len(root) != ed25519.PublicKeySize {
		return ReleaseTrust{}, ErrManifestTrust
	}
	t := ReleaseTrust{Origin: origin, ClientID: app, ProtocolKey: protocolKey, ManifestRoot: authproto.ManifestTrust{
		Algorithm: "Ed25519", ClientID: app, NotBefore: notBefore, Origin: origin,
		Protocol: authproto.ManifestTrustProtocol, RootEpoch: epoch,
		RootKeyID: authproto.Ed25519KeyID(root), RootPublicKey: rootKey}}
	if !t.valid(origin, app) {
		return ReleaseTrust{}, ErrManifestTrust
	}
	return t, nil
}

func (t ReleaseTrust) valid(origin, app string) bool {
	public, err := base64.RawURLEncoding.Strict().DecodeString(t.ProtocolKey)
	return err == nil && len(public) == ed25519.PublicKeySize && [32]byte(public) != ([32]byte{}) &&
		t.Origin == origin && t.ClientID == app && t.ManifestRoot.Valid() &&
		t.ManifestRoot.Origin == origin && t.ManifestRoot.ClientID == app &&
		authproto.Ed25519KeyID(public) != t.ManifestRoot.RootKeyID
}

// WithReleaseTrust enables enrollment using independently provisioned public
// keys. The same HTTPS transport is used for the signed enrollment protocol.
func (c *Client) WithReleaseTrust(t ReleaseTrust) (*Client, error) {
	if !t.valid(c.origin, t.ClientID) {
		return nil, ErrManifestTrust
	}
	copy := *c
	copy.trust = &t
	copy.enrollmentHTTP = c.http
	return &copy, nil
}

func (t ReleaseTrust) public() ed25519.PublicKey {
	key, _ := base64.RawURLEncoding.Strict().DecodeString(t.ProtocolKey)
	return ed25519.PublicKey(key)
}

func (c *Client) manifestVersion(ctx context.Context, root authproto.ManifestTrust, head authproto.ManifestHead,
	connection recovery.Connection, at time.Time) (recovery.Manifest, error) {
	return c.readManifest(ctx, root, head, connection, at, nil)
}

func (c *Client) readManifest(ctx context.Context, root authproto.ManifestTrust, head authproto.ManifestHead,
	connection recovery.Connection, at time.Time, verified **recovery.Trust) (recovery.Manifest, error) {
	if !head.MatchesTrust(root) || root.Origin != c.origin || at.Unix() < root.NotBefore {
		return recovery.Manifest{}, ErrManifestTrust
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+authproto.ManifestVersionPath+head.ManifestVersion, nil)
	if err != nil {
		return recovery.Manifest{}, ErrManifestTrust
	}
	res, err := c.http.Do(req)
	if err != nil {
		return recovery.Manifest{}, ErrManifestTrust
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Uncompressed || len(res.Header.Values("Content-Encoding")) != 0 ||
		!authproto.ExactHeader(res.Header, "Content-Type", "application/json") ||
		!authproto.ExactHeader(res.Header, authproto.ManifestRootKeyIDHeader, root.RootKeyID) {
		return recovery.Manifest{}, ErrManifestTrust
	}
	sigs := res.Header.Values(authproto.ManifestSignatureHeader)
	headerSize := 0
	for key, values := range res.Header {
		for _, value := range values {
			headerSize += len(key) + len(value) + 4
		}
	}
	if len(sigs) != 1 || headerSize > 8192 {
		return recovery.Manifest{}, ErrManifestTrust
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(sigs[0])
	if err != nil || len(signature) != ed25519.SignatureSize {
		return recovery.Manifest{}, ErrManifestTrust
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, authproto.ManifestMaxBytes+1))
	if err != nil || len(body) > authproto.ManifestMaxBytes || len(body)+headerSize > authproto.ManifestHTTPMaxBytes ||
		sha256.Sum256(body) != head.DigestBytes() {
		return recovery.Manifest{}, ErrManifestTrust
	}
	public, err := root.RootBytes()
	if err != nil {
		return recovery.Manifest{}, ErrManifestTrust
	}
	trust, err := recovery.NewTrust(connection, public, body, signature, at)
	if err != nil {
		return recovery.Manifest{}, ErrManifestTrust
	}
	var manifest recovery.Manifest
	if json.Unmarshal(body, &manifest) != nil || manifest.Version != head.ManifestVersion {
		return recovery.Manifest{}, ErrManifestTrust
	}
	if verified != nil {
		*verified = trust
	}
	return manifest, nil
}

func (c *Client) checkState(p credentials.Profile, id credentials.ProfileID) error {
	if c.trust == nil || p.Enrollment == nil || !c.trust.valid(c.origin, p.Enrollment.AppID) ||
		p.Trust == nil || !p.Trust.Matches(p, id) || p.Trust.Root != c.trust.ManifestRoot ||
		p.Trust.ProtocolKeyID != authproto.Ed25519KeyID(c.trust.public()) {
		return ErrManifestTrust
	}
	return nil
}

func manifestConnection(p credentials.Profile) recovery.Connection {
	return recovery.Connection{Origin: p.Trust.Root.Origin, ClientID: p.Trust.Root.ClientID,
		AccountID: p.AccountID, ConnectionID: p.ConnectionID, SigningKeyID: p.Trust.SigningKeyID}
}

// freshManifest authenticates the current head using the release-pinned
// protocol key, then verifies the exact root-signed manifest.
func (c *Client) freshManifest(ctx context.Context, store enrollmentProfiles, p credentials.Profile,
	id credentials.ProfileID) (authproto.ManifestHead, recovery.Manifest, error) {
	if c.checkState(p, id) != nil {
		return authproto.ManifestHead{}, recovery.Manifest{}, ErrManifestTrust
	}
	key, err := store.OpenSigningKey(ctx, p.SigningKey)
	if err != nil {
		return authproto.ManifestHead{}, recovery.Manifest{}, err
	}
	head, manifest, err := c.fetchManifest(ctx, p, key)
	if err != nil && p.Pending != nil && p.Pending.Stage == credentials.RefreshDispatched && p.Generation < ^uint64(0) {
		// A durable broker commit advances the broker generation before the
		// client can recover it. Only a request-bound signed head is accepted.
		p.Generation++
		return c.fetchManifest(ctx, p, key)
	}
	return head, manifest, err
}

func (c *Client) fetchManifest(ctx context.Context, p credentials.Profile, key authproto.Signer) (authproto.ManifestHead, recovery.Manifest, error) {
	if p.Trust == nil || c.checkState(p, p.Trust.Profile) != nil {
		return authproto.ManifestHead{}, recovery.Manifest{}, ErrManifestTrust
	}
	pub, err := key.PublicKey(ctx)
	if err != nil {
		return authproto.ManifestHead{}, recovery.Manifest{}, err
	}
	signing, err := authproto.NewPublicKey(pub)
	if err != nil || signing.ID() != p.Trust.SigningKeyID {
		return authproto.ManifestHead{}, recovery.Manifest{}, ErrManifestTrust
	}
	now := time.Now().Unix()
	request := authproto.ManifestHeadRequest{AccountID: p.AccountID, ClientID: p.Trust.Root.ClientID,
		ConnectionID: p.ConnectionID, ExpectedGeneration: strconv.FormatUint(p.Generation, 10),
		Issued: now, Expires: now + 60, Origin: c.origin, RequestNonce: authproto.Random(), SigningKeyID: signing.ID()}
	nonce := authproto.Nonce{Value: request.RequestNonce, Issued: now, Expires: now + 60}
	var response authproto.ManifestHeadResponse
	err = c.postVerified(ctx, c.http, authproto.ManifestHeadPath, request,
		func(r *http.Request, data []byte) error { return authproto.Sign(r, data, key, signing, nonce) }, &response,
		func(r *http.Response, raw, body []byte) bool {
			var decoded authproto.ManifestHeadResponse
			return authproto.DecodeCanonicalProtocol(raw, &decoded) == nil &&
				authproto.VerifyLeaseResponse(c.trust.public(), r.StatusCode, r.Header, raw, body,
					c.origin+authproto.ManifestHeadPath, authproto.ManifestHeadSignatureTag, time.Now().Unix())
		})
	if err != nil || !response.ValidFor(request, time.Now().Unix()) || !response.ManifestHead.MatchesTrust(p.Trust.Root) ||
		response.ManifestVersion == "" || response.Version() < p.Trust.Head.Version() ||
		(response.Version() == p.Trust.Head.Version() && response.ManifestHead != p.Trust.Head) {
		return authproto.ManifestHead{}, recovery.Manifest{}, ErrManifestTrust
	}
	manifest, err := c.manifestVersion(ctx, p.Trust.Root, response.ManifestHead, manifestConnection(p), time.Now())
	if err != nil {
		return authproto.ManifestHead{}, recovery.Manifest{}, err
	}
	if response.Version() > p.Trust.Head.Version() {
		previous, err := c.manifestVersion(ctx, p.Trust.Root, p.Trust.Head, manifestConnection(p), time.Unix(p.Trust.AcceptedAt, 0))
		if err != nil {
			return authproto.ManifestHead{}, recovery.Manifest{}, err
		}
		for _, old := range previous.Keys {
			if !old.Revoked {
				continue
			}
			retained := false
			for _, key := range manifest.Keys {
				if key.KeyID == old.KeyID && key.Revoked {
					retained = true
				}
			}
			if !retained {
				return authproto.ManifestHead{}, recovery.Manifest{}, ErrManifestTrust
			}
		}
	}
	return response.ManifestHead, manifest, nil
}

func hasActiveSender(m recovery.Manifest, now int64) bool {
	for _, key := range m.Keys {
		if !key.Revoked && key.NotBefore <= now && now < key.NotAfter {
			return true
		}
	}
	return false
}

// VerifyOperationManifest checks an existing pin against both its exact
// historical manifest and a fresh current head. It never changes the pin.
func (c *Client) VerifyOperationManifest(ctx context.Context, store trustProfiles, p credentials.Profile,
	id credentials.ProfileID, pin credentials.OperationPin) error {
	if c.checkState(p, id) != nil || p.Pending == nil || p.Pending.Pin != pin || !pin.Valid(true) || pin.Trust.Profile != p.Trust.Profile ||
		pin.Trust.Root != p.Trust.Root || pin.Trust.AccountID != p.AccountID ||
		pin.Trust.ConnectionID != p.ConnectionID || pin.Trust.ProtocolKeyID != p.Trust.ProtocolKeyID ||
		pin.Trust.SigningKeyID != p.Trust.SigningKeyID {
		return ErrManifestTrust
	}
	issued, _ := strconv.ParseInt(pin.Lease.IssuedAt, 10, 64)
	until, _ := strconv.ParseInt(pin.Lease.MaxRecoveryExpires, 10, 64)
	if issued < pin.Trust.Root.NotBefore || until <= issued {
		return ErrManifestTrust
	}
	historical, err := c.manifestVersion(ctx, pin.Trust.Root, pin.Trust.Head, manifestConnection(p), time.Unix(issued, 0))
	if err != nil || historical.ExpiresAt <= until {
		return ErrManifestTrust
	}
	found := false
	for _, key := range historical.Keys {
		if key.KeyID == pin.SenderKeyID && key.PublicKey == pin.SenderPublicKey && !key.Revoked &&
			key.NotBefore <= issued && key.NotAfter > until {
			found = true
		}
	}
	if !found {
		return ErrManifestTrust
	}
	view, err := c.RefreshManifestTrust(ctx, store, id)
	if err != nil || view.trust.ConnectionID != p.ConnectionID || view.trust.AccountID != p.AccountID ||
		view.trust.Head.Version() < pin.Trust.Head.Version() {
		return ErrManifestTrust
	}
	for _, key := range view.manifest.Keys {
		if key.KeyID == pin.SenderKeyID && key.Revoked {
			return ErrManifestTrust
		}
	}
	return store.WithProfile(ctx, id, func(edit *credentials.Edit) error {
		current, err := edit.Current()
		if err != nil || current.ConnectionID != p.ConnectionID || current.Generation != p.Generation ||
			current.Pending == nil || current.Pending.Pin != pin || c.checkState(current, id) != nil {
			return credentials.ErrConnectionMismatch
		}
		return nil
	})
}

type trustProfiles interface {
	enrollmentProfiles
	AdvanceManifestTrust(context.Context, credentials.ProfileID, credentials.ManifestTrustState, authproto.ManifestHead, int64) error
}

// ManifestView is an authenticated snapshot, obtained before requesting a
// lease. Its contents cannot be populated from an untrusted response.
type ManifestView struct {
	client   *Client
	trust    credentials.ManifestTrustState
	manifest recovery.Manifest
}

// RefreshManifestTrust fetches a fresh head outside the profile lock, then
// reconciles the verified head under the existing profile mutex.
func (c *Client) RefreshManifestTrust(ctx context.Context, store trustProfiles, id credentials.ProfileID) (ManifestView, error) {
	var p credentials.Profile
	var readErr error
	if err := store.WithProfile(ctx, id, func(edit *credentials.Edit) error {
		p, readErr = edit.Current()
		return nil
	}); err != nil {
		return ManifestView{}, err
	}
	if readErr != nil {
		return ManifestView{}, readErr
	}
	if c.checkState(p, id) != nil || !p.Enrollment.Active {
		return ManifestView{}, ErrManifestTrust
	}
	head, manifest, err := c.freshManifest(ctx, store, p, id)
	if err != nil {
		return ManifestView{}, err
	}
	advanceErr := store.AdvanceManifestTrust(ctx, id, *p.Trust, head, time.Now().Unix())
	if advanceErr != nil && !errors.Is(advanceErr, credentials.ErrVaultUnavailable) && !errors.Is(advanceErr, credentials.ErrLockUnavailable) {
		return ManifestView{}, advanceErr
	}
	var updated credentials.Profile
	if err := store.WithProfile(ctx, id, func(edit *credentials.Edit) error {
		updated, readErr = edit.Current()
		return nil
	}); err != nil {
		return ManifestView{}, err
	}
	if readErr != nil || c.checkState(updated, id) != nil || updated.Trust.Head != head ||
		updated.ConnectionID != p.ConnectionID || updated.Generation != p.Generation {
		return ManifestView{}, ErrManifestTrust
	}
	return ManifestView{client: c, trust: *updated.Trust, manifest: manifest}, nil
}

// VerifyLeasePin authenticates a lease response against a previously
// verified manifest. It does not dispatch, store tokens, or coordinate refresh.
func (c *Client) VerifyLeasePin(view ManifestView, leaseBody, requestBody []byte, headers http.Header,
	status int, operation string, generation uint64, recipient [32]byte) (credentials.OperationPin, error) {
	return c.verifyLeasePin(view, leaseBody, requestBody, headers, status, operation, generation, recipient, false)
}

func (c *Client) verifyLeasePin(view ManifestView, leaseBody, requestBody []byte, headers http.Header,
	status int, operation string, generation uint64, recipient [32]byte, allowExpired bool) (credentials.OperationPin, error) {
	if view.client != c || c.trust == nil || !authproto.VerifyLeaseResponse(c.trust.public(), status, headers,
		leaseBody, requestBody, c.origin+"/v1/github/refresh/lease", authproto.LeaseV2SignatureTag, time.Now().Unix()) {
		return credentials.OperationPin{}, ErrManifestTrust
	}
	lease, err := authproto.ParseRefreshLease(leaseBody)
	recipientID, keyErr := recovery.SenderKeyID(recipient[:])
	issued, _ := strconv.ParseInt(lease.IssuedAt, 10, 64)
	claim, _ := strconv.ParseInt(lease.ClaimBefore, 10, 64)
	until, _ := strconv.ParseInt(lease.MaxRecoveryExpires, 10, 64)
	if err != nil || keyErr != nil || lease.Protocol != authproto.LeaseProtocolV2 ||
		lease.Origin != c.origin || lease.ClientID != view.trust.Root.ClientID || lease.AccountID != view.trust.AccountID ||
		lease.ConnectionID != view.trust.ConnectionID || lease.SigningKeyID != view.trust.SigningKeyID ||
		lease.OperationID != operation || lease.ExpectedGeneration != strconv.FormatUint(generation, 10) ||
		lease.RecipientKeyID != recipientID || lease.ManifestRootKeyID != view.trust.Root.RootKeyID ||
		lease.ManifestRootEpoch != view.trust.Root.RootEpoch || lease.ManifestVersion != view.trust.Head.ManifestVersion ||
		lease.ManifestDigest != view.trust.Head.ManifestDigest || issued > time.Now().Unix()+10 ||
		(!allowExpired && time.Now().Unix() >= claim) || view.manifest.NotBefore > issued || view.manifest.ExpiresAt <= until {
		return credentials.OperationPin{}, ErrManifestTrust
	}
	for _, key := range view.manifest.Keys {
		if key.KeyID != lease.SenderKeyID || key.Revoked || key.NotBefore > issued || key.NotAfter <= until {
			continue
		}
		digest, err := lease.Digest()
		if err != nil {
			break
		}
		pin := credentials.OperationPin{Trust: view.trust, SenderKeyID: key.KeyID, SenderPublicKey: key.PublicKey,
			OperationID: operation, Generation: generation, RecipientKeyID: recipientID, Lease: lease,
			LeaseDigest: base64.RawURLEncoding.EncodeToString(digest[:])}
		if pin.Valid(true) {
			return pin, nil
		}
	}
	return credentials.OperationPin{}, ErrManifestTrust
}
