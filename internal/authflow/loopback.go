package authflow

import (
	"fmt"
	"html"
	"net"
	"net/http"
	"strings"
	"sync/atomic"

	"boba/internal/authproto"
)

type loopback struct {
	origin, path, cookieName, cookieValue, startURL, startProof string
	started                                                     atomic.Bool
	tickets                                                     chan string
}

func newLoopback(port int, nonce, start, proof string) *loopback {
	return &loopback{origin: authproto.Loopback(port), path: authproto.LocalPath(nonce),
		cookieName: "boba-local-" + nonce, cookieValue: authproto.Random(), startURL: start, startProof: proof, tickets: make(chan string, 1)}
}

const finishScript = `const ticket=location.hash.startsWith("#ticket=")?location.hash.slice(8):"";
history.replaceState(null,"",location.pathname);
fetch("./deliver",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify({ticket})})
.then(r=>{document.body.textContent=r.ok?"Handoff received. Return to Boba.":"Handoff rejected. Return to Boba.";})
.catch(()=>{document.body.textContent="Could not reach Boba. Return to the terminal.";});`

func (l *loopback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	authproto.SecurityHeaders(w.Header())
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || remote != "127.0.0.1" || !authproto.CleanTarget(r, localAddress(l.origin), false) {
		http.Error(w, "Invalid loopback request", http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case l.path + "start", l.path + "finish":
		if r.Method != http.MethodGet || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			http.Error(w, "Invalid loopback method", http.StatusMethodNotAllowed)
			return
		}
		if len(r.Header.Values("Origin")) > 0 && !authproto.ExactHeader(r.Header, "Origin", l.origin) {
			http.Error(w, "Invalid loopback origin", http.StatusForbidden)
			return
		}
		if r.URL.Path == l.path+"start" {
			if !l.started.CompareAndSwap(false, true) {
				http.Error(w, "Browser already started", http.StatusConflict)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: l.cookieName, Value: l.cookieValue, Path: l.path, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(authproto.Lifetime.Seconds())})
			nonce := authproto.Random()
			brokerOrigin, _, _ := strings.Cut(l.startURL, "/oauth/github/start/")
			w.Header().Set("Referrer-Policy", "origin")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action "+brokerOrigin+"; script-src 'nonce-"+nonce+"'")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Boba</title><form method="post" action="%s"><input type="hidden" name="proof" value="%s"><button>Continue</button></form><script nonce="%s">document.forms[0].submit()</script>`, html.EscapeString(l.startURL), html.EscapeString(l.startProof), nonce)
			return
		}
		if !l.browser(r) {
			http.Error(w, "Invalid browser session", http.StatusForbidden)
			return
		}
		nonce := authproto.Random()
		w.Header().Set("Referrer-Policy", "origin")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; connect-src 'self'; script-src 'nonce-"+nonce+"'")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Boba handoff</title><body>Returning to Boba…<script nonce="%s">%s</script></body>`, nonce, finishScript)
	case l.path + "deliver":
		if r.Method != http.MethodPost {
			http.Error(w, "Invalid loopback method", http.StatusMethodNotAllowed)
			return
		}
		if !authproto.ExactHeader(r.Header, "Origin", l.origin) || !l.browser(r) {
			http.Error(w, "Invalid browser session", http.StatusForbidden)
			return
		}
		body, err := authproto.JSONBody(r, 512)
		var input authproto.Deliver
		if err != nil || authproto.Decode(body, &input) != nil || !authproto.Valid(input.Ticket) {
			http.Error(w, "Invalid handoff ticket", http.StatusBadRequest)
			return
		}
		select {
		case l.tickets <- input.Ticket:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "Handoff pending", http.StatusConflict)
		}
	default:
		http.NotFound(w, r)
	}
}

func (l *loopback) browser(r *http.Request) bool {
	cookies := r.CookiesNamed(l.cookieName)
	return l.started.Load() && len(cookies) == 1 && authproto.Match(l.cookieValue, cookies[0].Value)
}
