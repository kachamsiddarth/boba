// Package authflow drives the local half of a development browser handoff.
package authflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"boba/internal/authproto"
)

var (
	ErrBroker                 = errors.New("development authentication broker unavailable or returned an invalid response")
	ErrBrowser                = errors.New("could not open the default browser; run connect again")
	ErrLoopback               = errors.New("could not start a supported IPv4 loopback listener")
	ErrDenied                 = errors.New("browser authorization was denied")
	ErrBrokerDisconnected     = errors.New("authorization broker stopped responding; check that the broker and tunnel are still running")
	ErrTransactionUnavailable = errors.New("authorization transaction expired or is no longer available; start a new connection")
	errConflict               = errors.New("broker rejected the handoff")
)

type Client struct {
	origin         string
	http           *http.Client
	enrollmentHTTP *http.Client
	trust          *ReleaseTrust
}

// NewClient requires an explicitly selected, TLS-validated broker origin.
// The optional transport is for trusted injection, such as a test CA.
func NewClient(origin string, transport http.RoundTripper) (*Client, error) {
	u, err := authproto.Origin(origin)
	if err != nil {
		return nil, errors.New("provide a canonical HTTPS development broker origin")
	}
	if transport == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, ErrBroker
		}
		t := base.Clone()
		t.DisableCompression = true
		t.MaxResponseHeaderBytes = 8192
		transport = t
	}
	return &Client{origin: u.String(), http: &http.Client{Transport: transport, Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Connect must be called after explicit terminal consent. It returns no tokens
// and creates no credential record.
func (c *Client) Connect(ctx context.Context, signer authproto.Signer, launch func(context.Context, string) error) error {
	return c.handoff(ctx, signer, launch, nil)
}

type ProfileConnector interface {
	stagedProfiles
}

// ConnectGitHub reports the account only after its complete profile commits.
func (c *Client) ConnectGitHub(ctx context.Context, store ProfileConnector, profileName, clientID string, launch func(context.Context, string) error, replace ...bool) (string, error) {
	if c.trust == nil || store == nil || len(replace) > 1 {
		return "", ErrManifestTrust
	}
	return c.connectTrusted(ctx, store, profileName, clientID, launch, len(replace) == 1 && replace[0])
}

func (c *Client) handoff(ctx context.Context, signer authproto.Signer, launch func(context.Context, string) error, accept func(authproto.GitHubGrant)) error {
	ctx, cancel := context.WithTimeout(ctx, authproto.Lifetime)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	listener, err := listen()
	if err != nil {
		return err
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	pathNonce, startProof, verifier, secret := authproto.Random(), authproto.Random(), authproto.Random(), authproto.Random()
	public, err := signer.PublicKey(ctx)
	if err != nil {
		return err
	}
	key, err := authproto.NewPublicKey(public)
	if err != nil {
		return err
	}
	var tx authproto.Created
	err = c.post(ctx, "/v1/github/transactions", authproto.Create{
		Port: port, PathNonce: pathNonce, StartHash: authproto.Commitment(startProof),
		RedeemHash: authproto.Commitment(secret), PKCE: authproto.PKCE(verifier), Key: key,
	}, nil, &tx)
	if err != nil {
		return err
	}
	if !authproto.Valid(tx.ID) || !authproto.Valid(tx.Launch) {
		return ErrBroker
	}
	completed := false
	defer func() {
		if !completed {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer stop()
			_, _ = c.signedOperation(cleanup, tx.ID, "cancel", secret, authproto.Cancel{Secret: secret}, signer, key)
		}
	}()
	local := newLoopback(port, pathNonce, c.origin+authproto.StartPath(tx.Launch), startProof)
	if (accept == nil && tx.Mode != "") || (accept != nil && tx.Mode != "github") {
		return errors.New("broker mode does not match the requested GitHub connection mode")
	}
	server := &http.Server{Handler: local, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 4 * time.Second, WriteTimeout: 4 * time.Second,
		IdleTimeout: 4 * time.Second, MaxHeaderBytes: 4096}
	defer server.Close()
	stopServer := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stopServer()
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := launch(ctx, local.origin+local.path+"start"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrBrowser
	}
	brokerFailure := c.watchTransaction(ctx, tx.ID, secret, 2*time.Second)
	for attempts := 0; attempts < 4; attempts++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-brokerFailure:
			return err
		case <-stopped:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrLoopback
		case ticket := <-local.tickets:
			outcome, err := c.signedOperation(ctx, tx.ID, "redeem", secret, authproto.Redeem{Ticket: ticket, Verifier: verifier, Secret: secret}, signer, key)
			if errors.Is(err, errConflict) {
				continue
			}
			if err != nil {
				return err
			}
			completed = true
			switch outcome.Status {
			case "denied":
				return ErrDenied
			case "redeemed":
				if accept == nil && outcome.Grant == nil {
					return nil
				}
			case "connected":
				if accept != nil && outcome.Grant != nil && outcome.Grant.Valid(time.Now()) &&
					authproto.Match(tx.ID, outcome.Grant.ConnectionID) && authproto.Match(key.ID(), outcome.Grant.KeyID) {
					accept(*outcome.Grant)
					return nil
				}
			case "authorization_error":
				return errors.New("GitHub could not authorize the app; start a new connection")
			case "exchange_rejected":
				return errors.New("GitHub rejected the authorization exchange; start a new connection")
			case "exchange_unavailable":
				return errors.New("GitHub authorization service unavailable; start a new connection")
			case "exchange_invalid_response":
				return errors.New("GitHub credentials or account could not be verified; start a new connection")
			}
			return ErrBroker
		}
	}
	return errConflict
}

func (c *Client) watchTransaction(ctx context.Context, id, secret string, interval time.Duration) <-chan error {
	failure := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		lost := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				probe, cancel := context.WithTimeout(ctx, 2*time.Second)
				err := c.post(probe, authproto.Transaction(id)+"/status", authproto.TransactionStatus{Secret: secret}, nil, nil)
				cancel()
				if ctx.Err() != nil {
					return
				}
				if errors.Is(err, errConflict) {
					failure <- ErrTransactionUnavailable
					return
				}
				if err != nil && lost {
					failure <- ErrBrokerDisconnected
					return
				}
				lost = err != nil
			}
		}
	}()
	return failure
}

func listen() (net.Listener, error) {
	for range 3 {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, ErrLoopback
		}
		if authproto.ValidPort(listener.Addr().(*net.TCPAddr).Port) {
			return listener, nil
		}
		listener.Close()
	}
	return nil, ErrLoopback
}

func (c *Client) signedOperation(ctx context.Context, id, operation, secret string, input any, signer authproto.Signer, key authproto.PublicKey) (authproto.Result, error) {
	path := authproto.Transaction(id)
	var nonce authproto.Nonce
	if err := c.post(ctx, path+"/challenge", authproto.Challenge{Operation: operation, Secret: secret}, nil, &nonce); err != nil {
		return authproto.Result{}, err
	}
	var result authproto.Result
	err := c.postVerified(ctx, c.http, path+"/"+operation, input, func(r *http.Request, data []byte) error {
		return authproto.Sign(r, data, signer, key, nonce)
	}, &result, func(r *http.Response, raw, request []byte) bool {
		if result.Grant == nil || result.Grant.Enrollment == nil {
			return c.trust == nil || result.Status != "connected"
		}
		meta := result.Grant.Enrollment
		if c.trust != nil && (!c.trust.valid(c.origin, result.Grant.ClientID) ||
			meta.ProtocolKey != c.trust.ProtocolKey || meta.ManifestTrust == nil ||
			*meta.ManifestTrust != c.trust.ManifestRoot || meta.ManifestHead == nil) {
			return false
		}
		return operation == "redeem" && meta.Valid() && meta.Origin == c.origin && time.Now().Unix() < meta.Expires &&
			authproto.VerifyLeaseResponse(meta.PublicKey(), r.StatusCode, r.Header, raw, request,
				c.origin+path+"/"+operation, authproto.EnrollmentGrantTag, time.Now().Unix())
	})
	return result, err
}

func (c *Client) post(ctx context.Context, path string, input any, sign func(*http.Request, []byte) error, result any) error {
	return c.postVerified(ctx, c.http, path, input, sign, result, nil)
}

func (c *Client) postVerified(ctx context.Context, client *http.Client, path string, input any, sign func(*http.Request, []byte) error,
	result any, verify func(*http.Response, []byte, []byte) bool) error {
	encode := json.Marshal
	if path == authproto.EnrollmentChallengePath || path == authproto.EnrollmentActivatePath || path == authproto.ManifestHeadPath {
		encode = authproto.CanonicalProtocolJSON
	}
	data, err := encode(input)
	if err != nil {
		return ErrBroker
	}
	defer clear(data)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+path, bytes.NewReader(data))
	if err != nil {
		return ErrBroker
	}
	req.Header.Set("Content-Type", "application/json")
	if sign != nil {
		if err := sign(req, data); err != nil {
			return errors.New("could not sign the authentication request")
		}
	}
	// There are no application retries and no cross-origin redirects.
	response, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrBroker
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusConflict {
		return errConflict
	}
	if result == nil {
		if response.StatusCode == http.StatusNoContent {
			return nil
		}
		return ErrBroker
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return ErrBroker
	}
	if !authproto.ExactHeader(response.Header, "Content-Type", "application/json") {
		return ErrBroker
	}
	if c.trust != nil && (response.Uncompressed || len(response.Header.Values("Content-Encoding")) != 0) {
		return ErrBroker
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, authproto.MaxJSON+1))
	defer clear(raw)
	decode := authproto.Decode
	if path == authproto.EnrollmentChallengePath || path == authproto.EnrollmentActivatePath || path == authproto.ManifestHeadPath {
		decode = authproto.DecodeCanonicalProtocol
	}
	if err != nil || len(raw) > authproto.MaxJSON || decode(raw, result) != nil || (verify != nil && !verify(response, raw, data)) {
		return ErrBroker
	}
	return nil
}

func localAddress(origin string) string {
	u, _ := url.Parse(origin)
	return u.Host
}
