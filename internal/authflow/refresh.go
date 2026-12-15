package authflow

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"boba/internal/authbroker"
	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
	"boba/internal/credentials"
)

var ErrRefresh = errors.New("GitHub refresh could not be confirmed; reconnect may be required")

type RefreshCoordinator struct {
	client *Client
	store  *credentials.Store
	margin time.Duration
}

func NewProjectRefreshCoordinator(app string, store *credentials.Store) (*RefreshCoordinator, error) {
	trust, err := ProjectGitHubReleaseTrust(app)
	if err != nil {
		return nil, err
	}
	client, err := NewClient(trust.Origin, nil)
	if err != nil {
		return nil, err
	}
	client, err = client.WithReleaseTrust(trust)
	if err != nil {
		return nil, err
	}
	return NewRefreshCoordinator(client, store, time.Minute)
}

func NewRefreshCoordinator(client *Client, store *credentials.Store, margin time.Duration) (*RefreshCoordinator, error) {
	if client == nil || client.trust == nil || store == nil || margin < 0 || margin > 10*time.Minute {
		return nil, ErrRefresh
	}
	return &RefreshCoordinator{client: client, store: store, margin: margin}, nil
}

// CanRefresh checks local eligibility without contacting the broker.
func (c *RefreshCoordinator) CanRefresh(p credentials.Profile, id credentials.ProfileID) bool {
	return c.client.checkState(p, id) == nil && p.Enrollment.Active &&
		(p.Pending == nil && p.RefreshExpires.After(time.Now()) || p.Pending != nil && p.Pending.RetainUntil != 0)
}

// AccessToken returns credentials only to the GitHub runtime. An enrollment
// without release trust has no refresh authority.
func (c *RefreshCoordinator) AccessToken(ctx context.Context, id credentials.ProfileID, account, connection string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		p, err := c.store.Read(ctx, id)
		if err != nil {
			return "", err
		}
		if p.AccountID != account || p.ConnectionID != connection {
			return "", ErrRefresh
		}
		now := time.Now()
		if p.Pending == nil && p.AccessExpires.After(now.Add(c.margin)) {
			return p.AccessToken, nil
		}
		if c.client.checkState(p, id) != nil || !p.Enrollment.Active {
			return "", ErrRefresh
		}
		if p.Pending == nil {
			if !p.RefreshExpires.After(now) {
				return "", ErrRefresh
			}
			err = c.prepare(ctx, id, p)
		} else if p.Pending.RetainUntil == 0 {
			return "", ErrRefresh
		} else {
			switch p.Pending.Stage {
			case credentials.RefreshPrepared:
				err = c.dispatch(ctx, id, p)
			case credentials.RefreshDispatched:
				err = c.recover(ctx, id, p)
			case credentials.RefreshAwaitingAcknowledgment:
				c.finish(ctx, id, p)
				confirmed, readErr := c.store.Read(ctx, id)
				if readErr == nil && confirmed.ConnectionID == connection && confirmed.AccountID == account &&
					confirmed.AccessExpires.After(time.Now()) {
					return confirmed.AccessToken, nil
				}
				if readErr == nil && confirmed.ConnectionID == connection && confirmed.Pending == nil {
					continue
				}
				return "", ErrRefresh
			default:
				return "", ErrRefresh
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			latest, readErr := c.store.Read(ctx, id)
			if readErr == nil && latest.ConnectionID == connection && (latest.Generation != p.Generation ||
				!sameJournal(latest.Pending, p.Pending)) {
				continue
			}
			return "", ErrRefresh
		}
	}
}

func sameJournal(a, b *credentials.PendingRefresh) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func (c *RefreshCoordinator) prepare(ctx context.Context, id credentials.ProfileID, p credentials.Profile) error {
	view, err := c.client.RefreshManifestTrust(ctx, c.store, id)
	if err != nil {
		return err
	}
	if view.trust.ConnectionID != p.ConnectionID {
		return ErrRefresh
	}
	now := time.Now()
	leaseHorizon := now.Add(time.Duration(authproto.LeaseClaimSeconds+authproto.RefreshDispatchSeconds+authproto.RefreshRecoverySeconds+120) * time.Second).Unix()
	// A prepared operation may sit across a restart before acquiring its
	// lease. This conservative bound never serves as deletion authority.
	retain := now.Add(7 * 24 * time.Hour).Unix()
	for _, sender := range view.manifest.Keys {
		if sender.Revoked || sender.NotBefore > now.Unix() || sender.NotAfter <= leaseHorizon || view.manifest.ExpiresAt <= leaseHorizon {
			continue
		}
		key, err := c.store.NewOperationKey()
		if err != nil {
			return err
		}
		defer key.Discard()
		op, recipient := key.Identity()
		recipientID, err := recovery.SenderKeyID(recipient[:])
		if err != nil {
			return err
		}
		pin := credentials.OperationPin{Trust: view.trust, SenderKeyID: sender.KeyID, SenderPublicKey: sender.PublicKey,
			OperationID: op, Generation: p.Generation, RecipientKeyID: recipientID}
		b := credentials.OperationKeyBinding{Profile: view.trust.Profile, AppID: view.trust.Root.ClientID,
			ConnectionID: p.ConnectionID, OperationID: op, ExpectedGeneration: p.Generation, RecipientPublic: recipient,
			RetainUntil: retain, Pin: pin}
		return c.store.PrepareOperation(ctx, b, key, now.UTC())
	}
	return ErrRefresh
}

type refreshRequest struct {
	client  *Client
	key     credentials.SigningKey
	public  authproto.PublicKey
	scope   authbroker.RefreshScope
	account string
	pin     credentials.OperationPin
}

func (c *RefreshCoordinator) request(ctx context.Context, p credentials.Profile) (refreshRequest, error) {
	key, err := c.store.OpenSigningKey(ctx, p.SigningKey)
	if err != nil {
		return refreshRequest{}, err
	}
	pub, err := key.PublicKey(ctx)
	if err != nil {
		return refreshRequest{}, err
	}
	public, err := authproto.NewPublicKey(pub)
	pin := p.Pending.Pin
	if err != nil || public.ID() != pin.Trust.SigningKeyID {
		return refreshRequest{}, ErrRefresh
	}
	return refreshRequest{client: c.client, key: key, public: public, account: p.AccountID, pin: pin,
		scope: authbroker.RefreshScope{ClientID: pin.Trust.Root.ClientID, ConnectionID: p.ConnectionID,
			OperationID: pin.OperationID, ExpectedGeneration: strconv.FormatUint(pin.Generation, 10), SigningKeyID: public.ID()}}, nil
}

func (r refreshRequest) post(ctx context.Context, path, tag string, input any, nonce authproto.Nonce, limit int) ([]byte, http.Header, []byte, error) {
	body, err := authproto.CanonicalProtocolJSON(input)
	if err != nil || len(body) > 2048 {
		clear(body)
		return nil, nil, nil, ErrRefresh
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.client.origin+path, bytes.NewReader(body))
	if err != nil || authproto.Sign(req, body, r.key, r.public, nonce) != nil {
		clear(body)
		return nil, nil, nil, ErrRefresh
	}
	// Do not let net/http replay the rotate body on a stale connection.
	req.GetBody = nil
	res, err := r.client.http.Do(req)
	if err != nil {
		clear(body)
		return nil, nil, nil, ErrRefresh
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if err != nil || len(data) > limit || res.Uncompressed || len(res.Header.Values("Content-Encoding")) != 0 ||
		!authproto.ExactHeader(res.Header, "Content-Type", "application/json") ||
		!authproto.VerifyLeaseResponse(r.client.trust.public(), res.StatusCode, res.Header, data, body, r.client.origin+path, tag, time.Now().Unix()) {
		clear(body)
		clear(data)
		return nil, nil, nil, ErrRefresh
	}
	return data, res.Header, body, nil
}

func (r refreshRequest) challenge(ctx context.Context, action refreshstore.Action) (authproto.Nonce, error) {
	now := time.Now().Unix()
	client := authproto.Nonce{Value: authproto.Random(), Issued: now, Expires: now + 60}
	scope := authbroker.RefreshChallengeScope{RefreshScope: r.scope, AccountID: r.account, Origin: r.client.origin, Action: action, ClientNonce: client.Value}
	in := authbroker.RefreshChallengeInput{RefreshChallengeScope: scope, Issued: client.Issued, Expires: client.Expires}
	data, _, body, err := r.post(ctx, authbroker.RefreshChallengePath, authproto.RefreshChallengeSignatureTag, in, client, 4096)
	defer clear(body)
	var out authbroker.RefreshChallengeResponse
	if err != nil || authproto.DecodeCanonicalProtocol(data, &out) != nil || out.RefreshChallengeScope != scope ||
		!authproto.Valid(out.Value) || out.Value == client.Value || out.Issued <= 0 || out.Issued > time.Now().Unix()+10 ||
		out.Expires <= time.Now().Unix() || out.Expires <= out.Issued || out.Expires-out.Issued > 60 {
		return authproto.Nonce{}, ErrRefresh
	}
	return out.Nonce, nil
}

func (r refreshRequest) reference(n authproto.Nonce) authbroker.RefreshTerminalInput {
	return authbroker.RefreshTerminalInput{RefreshRequestScope: authbroker.RefreshRequestScope{RefreshScope: r.scope, Nonce: n.Value},
		LeaseID: r.pin.Lease.LeaseID, LeaseDigest: r.pin.LeaseDigest}
}

func (r refreshRequest) matches(b authbroker.RefreshBoundResponse) bool {
	return b.RefreshScope == r.scope && b.LeaseID == r.pin.Lease.LeaseID && b.LeaseDigest == r.pin.LeaseDigest &&
		b.AccountID == r.account && b.Origin == r.client.origin
}

func (c *RefreshCoordinator) dispatch(ctx context.Context, id credentials.ProfileID, p credentials.Profile) error {
	r, err := c.request(ctx, p)
	if err != nil {
		return err
	}
	b := p.Pending.Binding()
	if r.pin.LeaseDigest == "" {
		view, err := c.client.RefreshManifestTrust(ctx, c.store, id)
		if err != nil || view.trust.ConnectionID != r.pin.Trust.ConnectionID ||
			view.trust.SigningKeyID != r.pin.Trust.SigningKeyID || view.trust.Root != r.pin.Trust.Root {
			return ErrRefresh
		}
		for _, sender := range view.manifest.Keys {
			if sender.KeyID == r.pin.SenderKeyID && sender.Revoked {
				return ErrRefresh
			}
		}
		if view.trust.Head != r.pin.Trust.Head {
			if view.trust.Head.Version() <= r.pin.Trust.Head.Version() {
				return ErrRefresh
			}
			// A retired manifest can authenticate only a lease the broker
			// issued earlier. Its store rejects creating a lease on this head.
			old, err := c.client.manifestVersion(ctx, r.pin.Trust.Root, r.pin.Trust.Head, manifestConnection(p),
				time.Unix(r.pin.Trust.AcceptedAt, 0))
			if err != nil {
				return err
			}
			view.manifest = old
		}
		view.trust = r.pin.Trust
		n, err := r.challenge(ctx, refreshstore.LeaseAction)
		if err != nil {
			return err
		}
		t := r.pin.Trust
		in := authbroker.RefreshLeaseInput{RefreshRequestScope: r.reference(n).RefreshRequestScope, AccountID: p.AccountID,
			RecipientPublicKey: base64.RawURLEncoding.EncodeToString(b.RecipientPublic[:]), LeaseProtocol: authproto.LeaseProtocolV2,
			SenderKeyID: r.pin.SenderKeyID, ManifestRootEpoch: t.Root.RootEpoch, ManifestRootKeyID: t.Root.RootKeyID,
			ManifestVersion: t.Head.ManifestVersion, ManifestDigest: t.Head.ManifestDigest}
		raw, h, body, err := r.post(ctx, authbroker.RefreshLeasePath, authproto.LeaseV2SignatureTag, in, n, 2048)
		defer clear(body)
		if err != nil {
			return err
		}
		// A replay can return a now-expired immutable lease. Persist it so
		// the terminal route can close it. The dispatch path checks claim time.
		pin, err := c.client.verifyLeasePin(view, raw, body, h, http.StatusOK, r.pin.OperationID, p.Generation, b.RecipientPublic, true)
		if err != nil || pin.SenderKeyID != r.pin.SenderKeyID {
			return ErrRefresh
		}
		b, err = c.store.BindOperationLease(ctx, b, pin.Lease)
		if err != nil || b.Pin != pin {
			return ErrRefresh
		}
		return c.store.RecordOperationPin(ctx, b, p.Pending.PreparedAt)
	}
	claim, _ := strconv.ParseInt(r.pin.Lease.ClaimBefore, 10, 64)
	if time.Now().Unix() >= claim {
		if c.retire(ctx, id, p, authproto.UnusedClosed) {
			return nil
		}
		return ErrRefresh
	}
	if !p.RefreshExpires.After(time.Now()) {
		return ErrRefresh
	}
	if err := c.client.VerifyOperationManifest(ctx, c.store, p, id, r.pin); err != nil {
		return err
	}
	if _, err := c.store.LoadOperationKey(ctx, b); err != nil {
		return err
	}
	n, err := r.challenge(ctx, refreshstore.RotateAction)
	if err != nil {
		return err
	}
	if err := c.update(ctx, id, p, func(current *credentials.Profile) { current.Pending.Stage = credentials.RefreshDispatched }); err != nil {
		return err
	}
	confirmed, err := c.store.Read(ctx, id)
	if err != nil || confirmed.ConnectionID != p.ConnectionID || confirmed.Generation != p.Generation ||
		confirmed.Pending == nil || confirmed.Pending.Stage != credentials.RefreshDispatched || confirmed.Pending.Binding() != b ||
		confirmed.RefreshToken != p.RefreshToken {
		return ErrRefresh
	}
	t := r.pin.Trust
	in := authbroker.RefreshRotateInput{RefreshTerminalInput: r.reference(n), RecipientPublicKey: base64.RawURLEncoding.EncodeToString(b.RecipientPublic[:]),
		LeaseProtocol: authproto.LeaseProtocolV2, SenderKeyID: r.pin.SenderKeyID, ManifestRootEpoch: t.Root.RootEpoch,
		ManifestRootKeyID: t.Root.RootKeyID, ManifestVersion: t.Head.ManifestVersion, ManifestDigest: t.Head.ManifestDigest, RefreshToken: p.RefreshToken}
	// Even a signed rotate status may omit the lease echo. No rotate response
	// can commit credentials. The next step consults signed recovery only.
	raw, _, body, _ := r.post(ctx, authbroker.RefreshRotatePath, authproto.RefreshRotateSignatureTag, in, n, 4096)
	clear(raw)
	clear(body)
	return nil
}

func (c *RefreshCoordinator) recover(ctx context.Context, id credentials.ProfileID, p credentials.Profile) error {
	r, err := c.request(ctx, p)
	if err != nil {
		return err
	}
	if err := c.client.VerifyOperationManifest(ctx, c.store, p, id, r.pin); err != nil {
		return err
	}
	n, err := r.challenge(ctx, refreshstore.RecoverAction)
	if err != nil {
		return err
	}
	data, _, body, err := r.post(ctx, authbroker.RefreshRecoverPath, authproto.RefreshRecoverSignatureTag, r.reference(n), n, 8192)
	defer clear(body)
	var out authbroker.RefreshRecoveryResponse
	if err != nil || !decodeRefreshRecovery(data, &out) || !r.matches(out.RefreshBoundResponse) {
		return ErrRefresh
	}
	if out.Result == nil {
		switch out.State {
		case refreshstore.Open:
			claim, _ := strconv.ParseInt(r.pin.Lease.ClaimBefore, 10, 64)
			if time.Now().Unix() >= claim && c.retire(ctx, id, p, authproto.UnusedClosed) {
				return nil
			}
		case refreshstore.Rejected, refreshstore.Uncertain, refreshstore.PayloadExpired:
			// Preserve the spent generation and its recovery material.
			return ErrRefresh
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
			return nil
		}
	}
	if out.State != refreshstore.Committed && out.State != refreshstore.Acknowledged {
		return ErrRefresh
	}
	pin := r.pin
	expiry, _ := strconv.ParseInt(pin.Lease.MaxRecoveryExpires, 10, 64)
	contextWire, err := recovery.ParseContext(out.Result.Context)
	operation := recovery.Operation{Connection: manifestConnection(p), OperationID: pin.OperationID,
		SenderKeyID: pin.SenderKeyID, ExpectedGeneration: pin.Generation}
	if err != nil || contextWire.Operation != operation || contextWire.RecoveryExpires > expiry {
		return ErrRefresh
	}
	signedAt, _ := strconv.ParseInt(pin.Lease.IssuedAt, 10, 64)
	var historical *recovery.Trust
	if _, err := c.client.readManifest(ctx, pin.Trust.Root, pin.Trust.Head, operation.Connection, time.Unix(signedAt, 0), &historical); err != nil {
		return err
	}
	hpkePin, err := historical.Pin(operation, time.Unix(signedAt, 0))
	if err != nil {
		return err
	}
	key, err := c.store.LoadOperationKey(ctx, p.Pending.Binding())
	if err != nil {
		return err
	}
	enc, err := base64.RawURLEncoding.Strict().DecodeString(out.Result.EncapsulatedKey)
	ct, ctErr := base64.RawURLEncoding.Strict().DecodeString(out.Result.Ciphertext)
	if err != nil || ctErr != nil || len(enc) != 32 {
		return ErrRefresh
	}
	now := time.Now()
	result, err := recovery.Open(hpkePin, contextWire, key, recovery.Envelope{SenderKeyID: pin.SenderKeyID,
		RecoveryExpires: contextWire.RecoveryExpires, EncapsulatedKey: [32]byte(enc), Ciphertext: ct}, now)
	if err != nil || result.AccessExpires <= now.Unix() || result.RefreshExpires <= result.AccessExpires ||
		result.RefreshToken == p.RefreshToken || result.AccessToken == p.AccessToken {
		return ErrRefresh
	}
	err = c.update(ctx, id, p, func(current *credentials.Profile) {
		current.AccessToken, current.RefreshToken = result.AccessToken, result.RefreshToken
		current.AccessExpires, current.RefreshExpires = time.Unix(result.AccessExpires, 0), time.Unix(result.RefreshExpires, 0)
		current.Generation++
		current.Pending.Stage = credentials.RefreshAwaitingAcknowledgment
		current.Pending.CommitReceipt = result.CommitReceipt
	})
	saved, readErr := c.store.Read(ctx, id)
	if readErr != nil || saved.ConnectionID != p.ConnectionID || saved.AccountID != p.AccountID || saved.Generation != p.Generation+1 ||
		saved.Pending == nil || saved.Pending.Pin != pin || saved.Pending.Stage != credentials.RefreshAwaitingAcknowledgment ||
		saved.Pending.CommitReceipt != result.CommitReceipt || saved.AccessToken != result.AccessToken || saved.RefreshToken != result.RefreshToken ||
		saved.AccessExpires.Unix() != result.AccessExpires || saved.RefreshExpires.Unix() != result.RefreshExpires {
		if err != nil {
			return err
		}
		return ErrRefresh
	}
	return nil
}

// Recovery uses explicit nulls for an absent dispatch deadline or result.
// The general strict decoder rejects nulls. Exact canonical round-tripping
// here still rejects missing, duplicate, unknown, and differently cased keys.
func decodeRefreshRecovery(data []byte, out *authbroker.RefreshRecoveryResponse) bool {
	if err := json.Unmarshal(data, out); err != nil {
		return false
	}
	canonical, err := authproto.CanonicalProtocolJSON(out)
	return err == nil && bytes.Equal(data, canonical)
}

func (c *RefreshCoordinator) update(ctx context.Context, id credentials.ProfileID, expected credentials.Profile, change func(*credentials.Profile)) error {
	return c.store.WithProfile(ctx, id, func(edit *credentials.Edit) error {
		current, err := edit.Current()
		if err != nil {
			return err
		}
		if current.ConnectionID != expected.ConnectionID || current.AccountID != expected.AccountID || current.Generation != expected.Generation ||
			current.SigningKey != expected.SigningKey || current.RefreshToken != expected.RefreshToken ||
			!sameJournal(current.Pending, expected.Pending) || !sameJournal(current.Acknowledged, expected.Acknowledged) {
			return credentials.ErrConnectionMismatch
		}
		change(&current)
		edit.Replace(current)
		return nil
	})
}

func (c *RefreshCoordinator) finish(ctx context.Context, id credentials.ProfileID, p credentials.Profile) {
	r, err := c.request(ctx, p)
	if err != nil {
		return
	}
	n, err := r.challenge(ctx, refreshstore.AckAction)
	if err != nil {
		return
	}
	in := authbroker.RefreshAckInput{RefreshTerminalInput: r.reference(n), Receipt: p.Pending.CommitReceipt}
	data, _, body, err := r.post(ctx, authbroker.RefreshAckPath, authproto.RefreshAckSignatureTag, in, n, 4096)
	defer clear(body)
	var out authbroker.RefreshAckResponse
	if err != nil || authproto.DecodeCanonicalProtocol(data, &out) != nil || !r.matches(out.RefreshBoundResponse) ||
		out.State != refreshstore.Acknowledged {
		return
	}
	if p.Acknowledged != nil {
		if !c.retireArchived(ctx, id, p) {
			return
		}
		p.Acknowledged = nil
	}
	// An ACK lets the broker accept the next generation. The prior recovery
	// key still needs authenticated terminal proof before it can be deleted.
	_ = c.update(ctx, id, p, func(current *credentials.Profile) {
		archived := *current.Pending
		archived.PreparedAt = time.Time{}
		archived.CommitReceipt = ""
		current.Acknowledged = &archived
		current.Pending = nil
	})
}

func (c *RefreshCoordinator) retireArchived(ctx context.Context, id credentials.ProfileID, p credentials.Profile) bool {
	archived := p
	archived.Pending = p.Acknowledged
	if !c.terminal(ctx, archived, authproto.PayloadIneligible) {
		return false
	}
	if err := c.store.DeleteOperationKey(ctx, p.Acknowledged.Binding(), func(current credentials.Profile, err error) bool {
		return err == nil && current.ConnectionID == p.ConnectionID && current.Generation == p.Generation &&
			sameJournal(current.Acknowledged, p.Acknowledged)
	}); err != nil {
		return false
	}
	return c.update(ctx, id, p, func(current *credentials.Profile) { current.Acknowledged = nil }) == nil
}

func (c *RefreshCoordinator) retire(ctx context.Context, id credentials.ProfileID, p credentials.Profile, reason authproto.TerminalReason) bool {
	if !c.terminal(ctx, p, reason) {
		return false
	}
	if err := c.store.DeleteOperationKey(ctx, p.Pending.Binding(), func(current credentials.Profile, err error) bool {
		return err == nil && current.ConnectionID == p.ConnectionID && current.Generation == p.Generation && sameJournal(current.Pending, p.Pending)
	}); err != nil {
		return false
	}
	return c.update(ctx, id, p, func(current *credentials.Profile) { current.Pending = nil }) == nil
}

func (c *RefreshCoordinator) terminal(ctx context.Context, p credentials.Profile, reason authproto.TerminalReason) bool {
	r, err := c.request(ctx, p)
	if err != nil {
		return false
	}
	n, err := r.challenge(ctx, refreshstore.TerminalAction)
	if err != nil {
		return false
	}
	data, _, body, err := r.post(ctx, authbroker.RefreshTerminalPath, authproto.TerminalSignatureTag, r.reference(n), n, 4096)
	defer clear(body)
	var out authproto.TerminalDisposition
	if err != nil || authproto.DecodeCanonicalProtocol(data, &out) != nil || out.Protocol != authproto.TerminalProtocol ||
		out.Lease != r.pin.Lease || out.LeaseDigest != r.pin.LeaseDigest || out.Reason != reason {
		return false
	}
	return true
}
