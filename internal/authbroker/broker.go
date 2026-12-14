// Package authbroker provides the development browser authorization broker.
package authbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"

	"boba/internal/authproto"
)

type Broker struct {
	origin        *url.URL
	store         transactionStore
	now           func() time.Time
	cloudflareDev bool
	github        *githubIssuer
	enrollment    *Enrollment
	refresh       *RefreshLeases
	manifest      *ManifestService
}

func New(origin string) (*Broker, error) {
	return newBroker(origin, false)
}

// NewDevelopmentCloudflareProxy enables the loopback-only Cloudflare header
// policy for the development broker.
func NewDevelopmentCloudflareProxy(origin string) (*Broker, error) {
	return newBroker(origin, true)
}

func newBroker(origin string, cloudflareDev bool) (*Broker, error) {
	base, err := authproto.Origin(origin)
	if err != nil {
		return nil, errors.New("broker requires a canonical HTTPS origin")
	}
	return &Broker{origin: base, store: &memoryStore{items: make(map[string]transaction)}, now: time.Now, cloudflareDev: cloudflareDev}, nil
}

func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	authproto.SecurityHeaders(w.Header())
	callback := r.URL.Path == callbackPath
	checkTarget := authproto.CleanTarget
	if b.cloudflareDev {
		checkTarget = authproto.CleanCloudflareDevTarget
	}
	if r.TLS == nil || !checkTarget(r, b.origin.Host, callback) {
		fail(w, http.StatusBadRequest)
		return
	}
	if callback {
		b.callback(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case b.enrollment != nil && r.URL.Path == authproto.EnrollmentChallengePath:
		b.protocolPOST(w, r, &authproto.EnrollmentChallenge{}, b.enrollment.Challenge)
	case b.enrollment != nil && r.URL.Path == authproto.EnrollmentActivatePath:
		b.protocolPOST(w, r, &authproto.EnrollmentActivation{}, b.enrollment.Activate)
	case b.refresh != nil && r.URL.Path == RefreshLeasePath:
		b.protocolPOST(w, r, &RefreshLeaseInput{}, b.refresh.Issue)
	case b.refresh != nil && r.URL.Path == RefreshChallengePath:
		b.protocolPOST(w, r, &RefreshChallengeInput{}, b.refresh.IssueChallenge)
	case b.refresh != nil && r.URL.Path == RefreshRecoverPath:
		b.protocolPOST(w, r, &RefreshTerminalInput{}, b.refresh.Recover)
	case b.refresh != nil && r.URL.Path == RefreshAckPath:
		b.protocolPOST(w, r, &RefreshAckInput{}, b.refresh.Ack)
	case b.refresh != nil && r.URL.Path == RefreshTerminalPath:
		b.protocolPOST(w, r, &RefreshTerminalInput{}, b.refresh.Terminal)
	case b.refresh != nil && r.URL.Path == RefreshRotatePath:
		b.protocolPOST(w, r, &RefreshRotateInput{}, b.rotate)
	case b.manifest != nil && r.URL.Path == authproto.ManifestHeadPath:
		b.protocolPOST(w, r, &ManifestHeadInput{}, b.manifestHead)
	case b.manifest != nil && strings.HasPrefix(r.URL.Path, authproto.ManifestVersionPath):
		b.manifestVersion(w, r)
	case r.URL.Path == "/v1/github/transactions":
		b.create(w, r)
	case len(parts) == 5 && parts[0] == "v1" && parts[1] == "github" && parts[2] == "transactions" && authproto.Valid(parts[3]):
		switch parts[4] {
		case "challenge":
			b.challenge(w, r, parts[3])
		case "status":
			b.transactionStatus(w, r, parts[3])
		case "redeem":
			b.finish(w, r, parts[3], false)
		case "cancel":
			b.finish(w, r, parts[3], true)
		default:
			fail(w, http.StatusNotFound)
		}
	case len(parts) == 4 && parts[0] == "oauth" && parts[1] == "github" && parts[2] == "start" && authproto.Valid(parts[3]):
		b.start(w, r, parts[3])
	case b.github == nil && len(parts) == 3 && parts[0] == "fake" && parts[1] == "github" && authproto.Valid(parts[2]):
		b.fakeIssuer(w, r, parts[2])
	case b.github != nil && len(parts) == 4 && parts[0] == "oauth" && parts[1] == "github" && parts[2] == "authorize" && authproto.Valid(parts[3]):
		b.realAuthorize(w, r, parts[3])
	default:
		fail(w, http.StatusNotFound)
	}
}

// transactionStatus checks that a waiting CLI can still reach its transaction.
// It issues no nonce and cannot advance or extend an authorization.
func (b *Broker) transactionStatus(w http.ResponseWriter, r *http.Request, id string) {
	var input authproto.TransactionStatus
	if _, ok := decode(w, r, &input); !ok {
		return
	}
	if !b.mutation(w, selector{id: id}, func(tx *transaction) error {
		if tx.Phase == cancelled || tx.Phase == redeemed ||
			(tx.Phase == ticketReady && !b.now().Before(tx.TicketExpires)) ||
			!authproto.Match(tx.RedeemHash, authproto.Commitment(input.Secret)) {
			return errConflict
		}
		return nil
	}) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func fail(w http.ResponseWriter, status int) { http.Error(w, http.StatusText(status), status) }
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func decode(w http.ResponseWriter, r *http.Request, target any) ([]byte, bool) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed)
		return nil, false
	}
	body, err := authproto.JSONBody(r, authproto.MaxJSON)
	if err != nil || authproto.Decode(body, target) != nil {
		fail(w, http.StatusBadRequest)
		return nil, false
	}
	return body, true
}
func (b *Broker) mutation(w http.ResponseWriter, selectTx selector, change func(*transaction) error) bool {
	if err := b.store.update(b.now, selectTx, change); err != nil {
		fail(w, http.StatusConflict)
		return false
	}
	return true
}

func (b *Broker) create(w http.ResponseWriter, r *http.Request) {
	var input authproto.Create
	if _, ok := decode(w, r, &input); !ok {
		return
	}
	if _, err := input.Key.ECDSA(); err != nil || !authproto.ValidPort(input.Port) || !authproto.Valid(input.PathNonce) ||
		!authproto.Valid(input.StartHash) || !authproto.Valid(input.RedeemHash) || !authproto.Valid(input.PKCE) {
		fail(w, http.StatusBadRequest)
		return
	}
	now := b.now()
	tx := transaction{Create: input, ID: authproto.Random(), Launch: authproto.Random(), State: authproto.Random(), Expires: now.Add(authproto.Lifetime)}
	if err := b.store.insert(now, tx); err != nil {
		fail(w, http.StatusServiceUnavailable)
		return
	}
	response := authproto.Created{ID: tx.ID, Launch: tx.Launch}
	if b.github != nil {
		response.Mode = "github"
	}
	writeJSON(w, http.StatusCreated, response)
}

func (b *Broker) challenge(w http.ResponseWriter, r *http.Request, id string) {
	var input authproto.Challenge
	if _, ok := decode(w, r, &input); !ok {
		return
	}
	if input.Operation != "redeem" && input.Operation != "cancel" {
		fail(w, http.StatusBadRequest)
		return
	}
	var issued authproto.Nonce
	if !b.mutation(w, selector{id: id}, func(tx *transaction) error {
		now := b.now()
		if tx.Phase == cancelled || tx.Phase == redeemed || tx.Challenges >= 8 ||
			!authproto.Match(tx.RedeemHash, authproto.Commitment(input.Secret)) {
			return errConflict
		}
		deadline := tx.Expires
		if input.Operation == "redeem" {
			if tx.Phase != ticketReady || !now.Before(tx.TicketExpires) {
				return errConflict
			}
			deadline = tx.TicketExpires
		}
		issued = authproto.Nonce{Value: authproto.Random(), Issued: now.Unix(), Expires: min(deadline.Unix(), now.Add(authproto.NonceLifetime).Unix())}
		if issued.Expires <= issued.Issued {
			return errConflict
		}
		if input.Operation == "redeem" {
			tx.RedeemNonce = issued
		} else {
			tx.CancelNonce = issued
		}
		tx.Challenges++
		return nil
	}) {
		return
	}
	writeJSON(w, http.StatusOK, issued)
}

func (b *Broker) finish(w http.ResponseWriter, r *http.Request, id string, cancel bool) {
	var claim authproto.Redeem
	var body []byte
	var ok bool
	if cancel {
		var input authproto.Cancel
		body, ok = decode(w, r, &input)
		claim.Secret = input.Secret
	} else {
		body, ok = decode(w, r, &claim)
	}
	if !ok {
		return
	}
	result := authproto.Result{Status: "redeemed"}
	var codeBox []byte
	var signingKey authproto.PublicKey
	if !b.mutation(w, selector{id: id}, func(tx *transaction) error {
		now := b.now()
		if tx.Phase == cancelled || tx.Phase == redeemed || !authproto.Match(tx.RedeemHash, authproto.Commitment(claim.Secret)) {
			return errConflict
		}
		nonce := tx.CancelNonce
		if !cancel {
			nonce = tx.RedeemNonce
			if tx.Phase != ticketReady || !now.Before(tx.TicketExpires) ||
				!authproto.Match(tx.TicketHash, authproto.Commitment(claim.Ticket)) ||
				!authproto.Valid(claim.Verifier) || !authproto.Match(tx.PKCE, authproto.PKCE(claim.Verifier)) {
				return errConflict
			}
		}
		if !authproto.Verify(r, body, b.origin.String()+r.URL.Path, tx.Key, nonce, now) {
			return errConflict
		}
		if cancel {
			clear(tx.CodeBox)
			tx.finish(cancelled)
			result.Status = "cancelled"
			return nil
		}
		if tx.Denied {
			result.Status = "denied"
		} else if tx.AuthorizationFailed {
			result.Status = "authorization_error"
		} else if b.github != nil {
			codeBox, signingKey = tx.CodeBox, tx.Key
		}
		tx.finish(redeemed)
		return nil
	}) {
		return
	}
	if len(codeBox) != 0 {
		defer clear(codeBox)
		// The transaction has been consumed before any outbound request.
		ctx, done := context.WithTimeout(r.Context(), 5*time.Second)
		defer done()
		grant, err := b.github.exchange(ctx, id, codeBox, claim.Verifier, b.now())
		grant.KeyID = signingKey.ID()
		switch {
		case errors.Is(err, errGitHubUnavailable):
			result.Status = "exchange_unavailable"
		case errors.Is(err, errGitHubRejected):
			result.Status = "exchange_rejected"
		case err != nil || !grant.Valid(b.now()):
			result.Status = "exchange_invalid_response"
		default:
			result.Status, result.Grant = "connected", &grant
			if b.enrollment != nil {
				if err := b.enrollment.register(ctx, &grant, signingKey); err != nil {
					fail(w, http.StatusServiceUnavailable)
					return
				}
				response, err := b.enrollment.response(ctx, result, body, r.URL.Path, authproto.EnrollmentGrantTag)
				if err != nil {
					fail(w, http.StatusServiceUnavailable)
					return
				}
				defer clear(response.Body)
				for name, values := range response.Header {
					w.Header()[name] = values
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(response.Body)
				return
			}
		}
		if r.Context().Err() != nil {
			return
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func browserCookie(id string) string { return "__Host-boba-" + id }
func browserMatches(r *http.Request, tx *transaction) bool {
	cookies := r.CookiesNamed(browserCookie(tx.ID))
	return len(cookies) == 1 && authproto.Match(tx.BrowserHash, authproto.Commitment(cookies[0].Value))
}
func get(r *http.Request) bool {
	return r.Method == http.MethodGet && r.ContentLength == 0 && len(r.TransferEncoding) == 0
}

func (b *Broker) start(w http.ResponseWriter, r *http.Request, launch string) {
	proof, ok := form(w, r, "proof")
	if !ok {
		return
	}
	cookie := authproto.Random()
	var id string
	if !b.mutation(w, selector{launch: launch}, func(tx *transaction) error {
		if tx.Phase != created || !authproto.ExactHeader(r.Header, "Origin", authproto.Loopback(tx.Port)) ||
			!authproto.Match(tx.StartHash, authproto.Commitment(proof)) {
			return errConflict
		}
		tx.StartHash = ""
		tx.Phase = issuerPending
		tx.BrowserHash = authproto.Commitment(cookie)
		id = tx.ID
		return nil
	}) {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: browserCookie(id), Value: cookie, Path: "/", MaxAge: int(authproto.Lifetime / time.Second), Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	path := "/fake/github/" + id
	if b.github != nil {
		path = "/oauth/github/authorize/" + id
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (b *Broker) realAuthorize(w http.ResponseWriter, r *http.Request, id string) {
	if !get(r) {
		fail(w, http.StatusMethodNotAllowed)
		return
	}
	var destination string
	if !b.mutation(w, selector{id: id}, func(tx *transaction) error {
		if tx.Phase != issuerPending || !browserMatches(r, tx) {
			return errConflict
		}
		tx.Phase = callbackPending
		destination = b.github.authorizationURL(tx.State, tx.PKCE)
		return nil
	}) {
		return
	}
	// End the form navigation before leaving the broker so the loopback
	// page can retain its existing form-action policy.
	nonce := authproto.Random()
	w.Header().Set("Content-Security-Policy", w.Header().Get("Content-Security-Policy")+"; script-src 'nonce-"+nonce+"'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Connect to GitHub</title><a id="authorize" href="%s">Continue to GitHub</a><script nonce="%s">location.replace(document.getElementById("authorize").href);</script>`, html.EscapeString(destination), nonce)
}

func form(w http.ResponseWriter, r *http.Request, key string) (string, bool) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed)
		return "", false
	}
	if !authproto.ExactHeader(r.Header, "Content-Type", "application/x-www-form-urlencoded") ||
		len(r.Header.Values("Content-Encoding")) != 0 {
		fail(w, http.StatusBadRequest)
		return "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128)
	if r.ParseForm() != nil || len(r.PostForm) != 1 || len(r.PostForm[key]) != 1 {
		fail(w, http.StatusBadRequest)
		return "", false
	}
	return r.PostForm.Get(key), true
}

func (b *Broker) fakeIssuer(w http.ResponseWriter, r *http.Request, id string) {
	if get(r) {
		var port int
		if !b.mutation(w, selector{id: id}, func(tx *transaction) error {
			if tx.Phase != issuerPending || !browserMatches(r, tx) {
				return errConflict
			}
			port = tx.Port
			return nil
		}) {
			return
		}
		w.Header().Set("Referrer-Policy", "origin")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self' "+authproto.Loopback(port))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Boba fake issuer</title><h1>Boba development authorization</h1><p>No GitHub account is connected.</p><form method="post"><button name="decision" value="allow">Authorize test handoff</button> <button name="decision" value="deny">Deny</button></form>`)
		return
	}
	decision, ok := form(w, r, "decision")
	if !ok {
		return
	}
	if !authproto.ExactHeader(r.Header, "Origin", b.origin.String()) {
		fail(w, http.StatusForbidden)
		return
	}
	if decision != "allow" && decision != "deny" {
		fail(w, http.StatusBadRequest)
		return
	}
	code := authproto.Random()
	query := make(url.Values)
	if !b.mutation(w, selector{id: id}, func(tx *transaction) error {
		if tx.Phase != issuerPending || !browserMatches(r, tx) {
			return errConflict
		}
		tx.Phase = callbackPending
		tx.Denied = decision == "deny"
		query.Set("state", tx.State)
		if tx.Denied {
			query.Set("error", "access_denied")
		} else {
			tx.CodeHash = authproto.Commitment(code)
			query.Set("code", code)
		}
		return nil
	}) {
		return
	}
	http.Redirect(w, r, callbackPath+"?"+query.Encode(), http.StatusSeeOther)
}

func (b *Broker) callback(w http.ResponseWriter, r *http.Request) {
	if !get(r) {
		fail(w, http.StatusMethodNotAllowed)
		return
	}
	maxQuery := 256
	if b.github != nil {
		maxQuery = 2048
	}
	if len(r.URL.RawQuery) > maxQuery {
		fail(w, http.StatusBadRequest)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	state, code, denial := query.Get("state"), query.Get("code"), query.Get("error")
	if err != nil {
		fail(w, http.StatusBadRequest)
		return
	}
	if b.github != nil && (len(query["iss"]) != 1 || query.Get("iss") != githubIssuerID) {
		http.Error(w, "GitHub callback issuer missing or invalid", http.StatusBadRequest)
		return
	}
	if !validCallback(query, b.github != nil) {
		fail(w, http.StatusBadRequest)
		return
	}
	ticket := authproto.Random()
	var destination, id string
	if !b.mutation(w, selector{state: state}, func(tx *transaction) error {
		if tx.Phase != callbackPending || !browserMatches(r, tx) {
			return errConflict
		}
		if b.github == nil {
			if tx.Denied != (denial == "access_denied") || (!tx.Denied && !authproto.Match(tx.CodeHash, authproto.Commitment(code))) {
				return errConflict
			}
		} else {
			tx.Denied = denial == "access_denied"
			tx.AuthorizationFailed = denial != "" && !tx.Denied
			if denial == "" {
				raw := []byte(code)
				tx.CodeBox = b.github.codes.Seal(nil, nil, raw, []byte(tx.ID))
				clear(raw)
			}
		}
		tx.State, tx.CodeHash, tx.BrowserHash = "", "", ""
		tx.Phase = ticketReady
		tx.TicketHash = authproto.Commitment(ticket)
		tx.TicketExpires = b.now().Add(authproto.TicketLifetime)
		if tx.Expires.Before(tx.TicketExpires) {
			tx.TicketExpires = tx.Expires
		}
		id = tx.ID
		destination = authproto.Loopback(tx.Port) + authproto.LocalPath(tx.PathNonce) + "finish#ticket=" + ticket
		return nil
	}) {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: browserCookie(id), Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, destination, http.StatusSeeOther)
}

func validCallback(query url.Values, real bool) bool {
	if len(query["state"]) != 1 || !authproto.Valid(query.Get("state")) {
		return false
	}
	if !real {
		return len(query) == 2 && ((len(query["code"]) == 1 && authproto.Valid(query.Get("code"))) ||
			(len(query["error"]) == 1 && query.Get("error") == "access_denied"))
	}
	if len(query["iss"]) != 1 || query.Get("iss") != githubIssuerID {
		return false
	}
	if code := query.Get("code"); len(query) == 3 && len(query["code"]) == 1 && len(code) > 0 && len(code) <= 512 {
		return strings.IndexFunc(code, func(r rune) bool { return r < '!' || r > '~' }) == -1
	}
	if len(query["error"]) != 1 || query.Get("error") == "" {
		return false
	}
	for name, values := range query {
		if len(values) != 1 || (name != "state" && name != "iss" && name != "error" && name != "error_description" && name != "error_uri") {
			return false
		}
	}
	return true
}
