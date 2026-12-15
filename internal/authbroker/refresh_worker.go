package authbroker

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

const (
	refreshIssuerTimeout = 10 * time.Second
	refreshIssuerMaxBody = 4096
)

var ErrInvalidRefreshToken = errors.New("GitHub refresh token was rejected; reconnect GitHub")

// RefreshIssuer makes at most one synchronous rotation request, honors ctx,
// and bounds its normalized response. Read-only account verification may
// follow a successful rotation.
type RefreshIssuer interface {
	Refresh(context.Context, string) ([]byte, error)
}

// RefreshSender resolves an operation-specific sender key through the already
// authenticated manifest trust. It must not use a key supplied by the request.
type RefreshSender interface {
	Pin(context.Context, recovery.Operation, time.Time) (recovery.Pin, recovery.PrivateKey, error)
}

type refreshWorkerStore interface {
	Connection(context.Context, refreshstore.ConnectionID) (refreshstore.Connection, error)
	CheckRotate(context.Context, refreshstore.Rotate) error
	Claim(context.Context, refreshstore.Rotate) (refreshstore.Claim, error)
	Dispatch(context.Context, refreshstore.Permit, func(context.Context)) error
	PrepareSeal(context.Context, refreshstore.Permit) (int64, error)
	Commit(context.Context, refreshstore.Permit, refreshstore.SealedResult) error
	CloseDispatch(context.Context, refreshstore.Permit, refreshstore.State) error
}

type RefreshWorker struct {
	store          refreshWorkerStore
	issuer         RefreshIssuer
	sender         RefreshSender
	origin         string
	fingerprintKey [32]byte
	now            func() time.Time
	timeout        time.Duration
}

func NewRefreshWorker(store refreshWorkerStore, issuer RefreshIssuer, sender RefreshSender, origin string, fingerprintKey [32]byte) (*RefreshWorker, error) {
	if store == nil || issuer == nil || sender == nil || fingerprintKey == ([32]byte{}) {
		return nil, authproto.ErrRequest
	}
	canonical, err := authproto.Origin(origin)
	if err != nil || canonical.String() != origin {
		return nil, authproto.ErrRequest
	}
	return &RefreshWorker{store: store, issuer: issuer, sender: sender, origin: origin,
		fingerprintKey: fingerprintKey, now: time.Now, timeout: refreshIssuerTimeout}, nil
}

type refreshIssuerResponse struct {
	AccessToken    string `json:"access_token"`
	RefreshToken   string `json:"refresh_token"`
	AccessExpires  int64  `json:"access_expires"`
	RefreshExpires int64  `json:"refresh_expires"`
	AccountID      string `json:"account_id"`
}

func (refreshIssuerResponse) Format(w fmt.State, _ rune) {
	_, _ = io.WriteString(w, "[GitHub refresh response redacted]")
}
func (refreshIssuerResponse) LogValue() slog.Value {
	return slog.StringValue("[GitHub refresh response redacted]")
}

// run validates the request against the connection and trusted sender before
// claiming the challenge. A permit without a newly-created claim never sends.
func (w *RefreshWorker) run(ctx context.Context, req refreshstore.Rotate, token string) (refreshstore.Operation, error) {
	if ctx == nil || req.Action != refreshstore.RotateAction || req.Fingerprint == (refreshstore.Digest{}) {
		return refreshstore.Operation{}, authproto.ErrRequest
	}
	now := w.now()
	connection, err := w.store.Connection(ctx, req.ConnectionID)
	if err != nil || connection.ClientID != req.ClientID || connection.ID != req.ID || connection.Origin != w.origin ||
		!authproto.ValidGitHubAccountID(connection.AccountID) {
		return refreshstore.Operation{}, refreshstore.ErrConflict
	}
	operation := recovery.Operation{Connection: recovery.Connection{Origin: connection.Origin, ClientID: connection.ClientID,
		AccountID: connection.AccountID, ConnectionID: connection.ID, SigningKeyID: req.KeyID},
		OperationID: req.OperationID, ExpectedGeneration: req.Generation, SenderKeyID: req.SenderKeyID}
	pin, senderKey, err := w.sender.Pin(ctx, operation, now)
	if err != nil {
		return refreshstore.Operation{}, refreshstore.ErrUnavailable
	}
	preflight := recovery.Context{Operation: operation, RecoveryExpires: now.Add(24 * time.Hour).Unix()}
	if err := recovery.ValidatePin(pin, preflight, senderKey, now); err != nil {
		return refreshstore.Operation{}, refreshstore.ErrInvalid
	}
	if err := w.store.CheckRotate(ctx, req); err != nil {
		return refreshstore.Operation{}, err
	}
	claim, err := w.store.Claim(ctx, req)
	if err != nil {
		return refreshstore.Operation{}, err
	}
	if claim.Permit == nil {
		return claim.Operation, nil
	}
	permit := *claim.Permit
	closeUncertain := func() error {
		return w.store.CloseDispatch(context.WithoutCancel(ctx), permit, refreshstore.Uncertain)
	}
	// Reserve the exact recovery deadline before sending the rotating request.
	recoveryExpiry, err := w.store.PrepareSeal(ctx, permit)
	if err != nil {
		if closeUncertain() == nil {
			return refreshstore.Operation{State: refreshstore.Uncertain, DispatchUntil: claim.DispatchUntil}, nil
		}
		return refreshstore.Operation{}, refreshstore.ErrUnavailable
	}
	recoveryContext := recovery.Context{Operation: operation, RecoveryExpires: recoveryExpiry}
	if err := recovery.ValidatePin(pin, recoveryContext, senderKey, w.now()); err != nil {
		if closeUncertain() == nil {
			return refreshstore.Operation{State: refreshstore.Uncertain, DispatchUntil: claim.DispatchUntil}, nil
		}
		return refreshstore.Operation{}, refreshstore.ErrUnavailable
	}

	requestCtx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	var response []byte
	var issuerErr error
	dispatchErr := w.store.Dispatch(requestCtx, permit, func(attempt context.Context) {
		response, issuerErr = w.issuer.Refresh(attempt, token)
	})
	// The store callback must not reenter the store. The secret is passed to
	// the issuer only inside this synchronous dispatch callback.
	if dispatchErr != nil && len(response) == 0 && issuerErr == nil {
		if closeUncertain() == nil {
			return refreshstore.Operation{State: refreshstore.Uncertain, DispatchUntil: claim.DispatchUntil}, nil
		}
		return refreshstore.Operation{}, refreshstore.ErrUnavailable
	}
	defer clear(response)
	if errors.Is(issuerErr, ErrInvalidRefreshToken) {
		if err := w.store.CloseDispatch(context.WithoutCancel(ctx), permit, refreshstore.Rejected); err != nil {
			return refreshstore.Operation{}, refreshstore.ErrUnavailable
		}
		return refreshstore.Operation{State: refreshstore.Rejected, DispatchUntil: claim.DispatchUntil}, nil
	}
	if issuerErr != nil || dispatchErr != nil {
		if closeUncertain() == nil {
			return refreshstore.Operation{State: refreshstore.Uncertain, DispatchUntil: claim.DispatchUntil}, nil
		}
		return refreshstore.Operation{}, refreshstore.ErrUnavailable
	}
	if len(response) == 0 || len(response) > refreshIssuerMaxBody {
		if closeUncertain() == nil {
			return refreshstore.Operation{State: refreshstore.Uncertain, DispatchUntil: claim.DispatchUntil}, nil
		}
		return refreshstore.Operation{}, refreshstore.ErrUnavailable
	}
	var credentials refreshIssuerResponse
	if authproto.Decode(response, &credentials) != nil || !credentials.valid(connection.AccountID, w.now()) {
		if closeUncertain() == nil {
			return refreshstore.Operation{State: refreshstore.Uncertain, DispatchUntil: claim.DispatchUntil}, nil
		}
		return refreshstore.Operation{}, refreshstore.ErrUnavailable
	}
	receipt := authproto.Random()
	result := recovery.Result{AccessToken: credentials.AccessToken, RefreshToken: credentials.RefreshToken,
		AccessExpires: credentials.AccessExpires, RefreshExpires: credentials.RefreshExpires,
		AccountID: credentials.AccountID, CommitReceipt: receipt}
	envelope, err := recovery.Seal(pin, recoveryContext, senderKey, req.Recipient[:], result, w.now())
	if err != nil {
		if closeUncertain() == nil {
			return refreshstore.Operation{State: refreshstore.Uncertain, DispatchUntil: claim.DispatchUntil}, nil
		}
		return refreshstore.Operation{}, refreshstore.ErrUnavailable
	}
	newFingerprint := fingerprintRefreshToken(w.fingerprintKey, req.ClientID, credentials.RefreshToken)
	sealed := refreshstore.SealedResult{Fingerprint: newFingerprint, Receipt: sha256.Sum256([]byte(receipt)),
		RefreshExpires: credentials.RefreshExpires, RecoveryExpires: recoveryExpiry,
		EncapsulatedKey: envelope.EncapsulatedKey, Ciphertext: envelope.Ciphertext}
	if err := w.store.Commit(ctx, permit, sealed); err != nil {
		if closeUncertain() == nil {
			return refreshstore.Operation{State: refreshstore.Uncertain, DispatchUntil: claim.DispatchUntil}, nil
		}
		return refreshstore.Operation{}, refreshstore.ErrUnavailable
	}
	return refreshstore.Operation{State: refreshstore.Committed, DispatchUntil: claim.DispatchUntil, RecoveryExpires: recoveryExpiry}, nil
}

func (r refreshIssuerResponse) valid(accountID string, now time.Time) bool {
	const lastVaultSecond = int64(253402300799)
	return r.AccountID == accountID && authproto.ValidGitHubAccountID(r.AccountID) &&
		r.AccessToken != "" && r.RefreshToken != "" && authproto.ValidGitHubToken(r.AccessToken) &&
		authproto.ValidGitHubToken(r.RefreshToken) && r.AccessToken != r.RefreshToken &&
		r.AccessExpires > now.Unix() && r.AccessExpires <= lastVaultSecond &&
		r.RefreshExpires > r.AccessExpires && r.RefreshExpires <= lastVaultSecond
}

func fingerprintRefreshToken(key [32]byte, clientID, token string) refreshstore.Digest {
	h := hmac.New(sha256.New, key[:])
	_, _ = h.Write([]byte("boba-github-refresh-fingerprint-v1\x00" + clientID + "\x00" + token))
	var digest refreshstore.Digest
	copy(digest[:], h.Sum(nil))
	return digest
}

func (b *Broker) EnableRefreshWorkerForTesting(issuer RefreshIssuer, sender RefreshSender) error {
	return b.attachRefreshWorker(issuer, sender)
}

func (b *Broker) attachRefreshWorker(issuer RefreshIssuer, sender RefreshSender) error {
	if b.refresh == nil || b.refresh.worker != nil {
		return authproto.ErrRequest
	}
	worker, err := NewRefreshWorker(b.refresh.store, issuer, sender, b.refresh.origin, b.refresh.fingerprintKey)
	if err != nil {
		return err
	}
	b.refresh.worker = worker
	return nil
}

func (s *RefreshLeases) rotateWithWorker(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	rotate, err := s.rotateProof(r, body)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	var in RefreshRotateInput
	if authproto.Decode(body, &in) != nil || in.RefreshToken == "" {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	status, err := s.worker.run(r.Context(), rotate, in.RefreshToken)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	connection, err := s.store.Connection(r.Context(), rotate.ConnectionID)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	bound := RefreshTerminalInput{RefreshRequestScope: RefreshRequestScope{RefreshScope: RefreshScope{
		ClientID: rotate.ClientID, ConnectionID: rotate.ID, OperationID: rotate.OperationID,
		ExpectedGeneration: formatGeneration(rotate.Generation), SigningKeyID: rotate.KeyID,
	}, Nonce: rotate.Nonce.Value}}
	response := RefreshOperationStatus{RefreshBoundResponse: bound.bound(connection), State: status.State}
	if status.DispatchUntil != 0 {
		response.DispatchUntil = &status.DispatchUntil
	}
	data, err := authproto.CanonicalProtocolJSON(response)
	if err != nil {
		return SignedRefreshResponse{}, refreshstore.ErrUnavailable
	}
	return s.sign(r.Context(), data, body, RefreshRotatePath, authproto.RefreshRotateSignatureTag)
}

func (b *Broker) rotate(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	if b.refresh.worker == nil {
		return b.rotateUnavailable(r, body)
	}
	return b.refresh.rotateWithWorker(r, body)
}

func formatGeneration(generation uint64) string { return strconv.FormatUint(generation, 10) }
