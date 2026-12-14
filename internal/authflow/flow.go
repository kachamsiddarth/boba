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
	"boba/internal/credentials"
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
}

// NewClient requires an explicitly selected, TLS-validated broker origin.
// The optional transport is for trusted injection, such as a test CA.
func NewClient(origin string, transport http.RoundTripper) (*Client, error) {
	u, err := authproto.Origin(origin)
	if err != nil {
		return nil, errors.New("provide a canonical HTTPS development broker origin")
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
	ConnectProfile(context.Context, func(credentials.SigningKey) (credentials.ProfileID, credentials.Profile, error)) error
}

// ConnectGitHub reports the account only after its complete profile commits.
func (c *Client) ConnectGitHub(ctx context.Context, store ProfileConnector, profileName, clientID string, launch func(context.Context, string) error) (string, error) {
	id := credentials.ProfileID{Service: "github", Registration: authproto.GitHubRegistration(clientID), Name: profileName}
	var enrolled enrollmentProfiles
	if c.enrollmentHTTP != nil {
		var ok bool
		enrolled, ok = store.(enrollmentProfiles)
		if !ok || !authproto.ValidGitHubClientID(clientID) {
			return "", ErrEnrollment
		}
		login, err := c.ResumeEnrollment(ctx, enrolled, id)
		if !errors.Is(err, credentials.ErrNotFound) {
			return login, err
		}
	}
	var login string
	var expected credentials.Profile
	err := store.ConnectProfile(ctx, func(key credentials.SigningKey) (credentials.ProfileID, credentials.Profile, error) {
		var grant authproto.GitHubGrant
		err := c.handoff(ctx, key, launch, func(value authproto.GitHubGrant) { grant = value })
		if err != nil {
			return credentials.ProfileID{}, credentials.Profile{}, err
		}
		if clientID != "" && grant.ClientID != clientID {
			return credentials.ProfileID{}, credentials.Profile{}, errors.New("the broker used a different GitHub App than the selected application")
		}
		if (grant.Enrollment != nil) != (enrolled != nil) {
			return credentials.ProfileID{}, credentials.Profile{}, ErrEnrollment
		}
		login = grant.Login
		expected = credentials.Profile{
			AccountID: grant.AccountID, AccountLogin: grant.Login, ConnectionID: grant.ConnectionID, Generation: grant.Generation,
			SigningKey:  key.Reference(),
			AccessToken: grant.AccessToken, RefreshToken: grant.RefreshToken, AccessExpires: time.Unix(grant.AccessExpires, 0),
			RefreshExpires: time.Unix(grant.RefreshExpires, 0),
		}
		if grant.Enrollment != nil {
			expected.Enrollment = &credentials.Enrollment{EnrollmentGrant: *grant.Enrollment, AppID: grant.ClientID, KeyID: grant.KeyID}
		}
		id.Registration = authproto.GitHubRegistration(grant.ClientID)
		return id, expected, nil
	})
	if enrolled != nil && expected.Enrollment != nil && (err == nil || errors.Is(err, credentials.ErrVaultUnavailable) || errors.Is(err, credentials.ErrLockUnavailable)) {
		account, reconcileErr := c.resumeEnrollment(ctx, enrolled, id, &expected)
		if err != nil && errors.Is(reconcileErr, credentials.ErrNotFound) {
			return "", err
		}
		return account, reconcileErr
	}
	if err != nil {
		return "", err
	}
	return login, nil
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
			return true
		}
		meta := result.Grant.Enrollment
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
	if path == authproto.EnrollmentChallengePath || path == authproto.EnrollmentActivatePath {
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
	raw, err := io.ReadAll(io.LimitReader(response.Body, authproto.MaxJSON+1))
	defer clear(raw)
	if err != nil || len(raw) > authproto.MaxJSON || authproto.Decode(raw, result) != nil || (verify != nil && !verify(response, raw, data)) {
		return ErrBroker
	}
	return nil
}

func localAddress(origin string) string {
	u, _ := url.Parse(origin)
	return u.Host
}
