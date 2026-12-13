package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeToken struct {
	value string
	err   error
}

func (s fakeToken) Token(context.Context) (string, error) { return s.value, s.err }

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testTransport(t *testing.T, handler http.HandlerFunc) http.RoundTripper {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "api.github.com" {
			t.Errorf("unexpected origin: %s", req.URL)
			return nil, errors.New("unexpected test origin")
		}
		copy := req.Clone(req.Context())
		copy.URL.Scheme, copy.URL.Host = target.Scheme, target.Host
		return server.Client().Transport.RoundTrip(copy)
	})
}

func TestGitHubClientFailures(t *testing.T) {
	for _, test := range []struct {
		name                string
		status              int
		header, value, body string
		want                error
	}{
		{"401", 401, "", "", "secret-marker", ErrCredentials},
		{"429", 429, "", "", "secret-marker", errRateLimit},
		{"403 exhausted", 403, "X-RateLimit-Remaining", "0", "", errRateLimit},
		{"403 retry", 403, "Retry-After", "99", "", errRateLimit},
		{"403 denied", 403, "", "", "", errAccess},
		{"404", 404, "", "", "", errAccess},
		{"redirect", 302, "Location", "https://example.invalid/untrusted", "", errResponse},
		{"malformed", 200, "", "", `[{"secret-marker":`, errResponse},
		{"oversized", 200, "", "", strings.Repeat(" ", maxBodyBytes+1), errResponse},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			transport := testTransport(t, func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if req.Method != "GET" || req.URL.Path != "/repos/owner/repo/issues" || req.URL.Query().Get("state") != "open" ||
					req.URL.Query().Get("page") != "1" || req.URL.Query().Get("per_page") != "30" ||
					req.Header.Get("Accept") != "application/vnd.github+json" || req.Header.Get("X-GitHub-Api-Version") != apiVersion ||
					req.Header.Get("Authorization") != "Bearer test-token" || req.Header.Get("User-Agent") != "Boba" {
					t.Error("unexpected GitHub request")
				}
				if test.header != "" {
					w.Header().Set(test.header, test.value)
				}
				w.WriteHeader(test.status)
				_, _ = fmt.Fprint(w, test.body)
			})
			client := newClient(fakeToken{value: "test-token"}, transport)
			var items []any
			_, err := client.get(context.Background(), "/repos/owner/repo/issues", "open", 1, &items)
			if !errors.Is(err, test.want) || strings.Contains(err.Error(), "secret-marker") || calls.Load() != 1 {
				t.Fatalf("err=%v, calls=%d", err, calls.Load())
			}
		})
	}
}

func TestGitHubClientCredentialAndCancellation(t *testing.T) {
	for _, token := range []fakeToken{{}, {value: "test-token\r\nX-Injected: yes"}, {err: errors.New("secret-marker")}} {
		client := newClient(token, roundTripper(func(*http.Request) (*http.Response, error) {
			t.Fatal("made HTTP request without a valid token")
			return nil, nil
		}))
		var result any
		if _, err := client.get(context.Background(), "/user/installations", "", 1, &result); !errors.Is(err, ErrCredentials) {
			t.Fatalf("unexpected credential error: %v", err)
		}
	}
	started := make(chan struct{})
	transport := testTransport(t, func(w http.ResponseWriter, req *http.Request) {
		close(started)
		<-req.Context().Done()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		var result any
		_, err := newClient(fakeToken{value: "test-token"}, transport).get(ctx, "/user/installations", "", 1, &result)
		finished <- err
	}()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal("request did not reach server")
	}
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("request returned %v", err)
	}
}

func TestGitHubListTools(t *testing.T) {
	var requestCount atomic.Int32
	transport := testTransport(t, func(w http.ResponseWriter, req *http.Request) {
		requestCount.Add(1)
		if req.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing authenticated GitHub request")
		}
		switch req.URL.Path {
		case "/user/installations":
			fmt.Fprint(w, `{"installations":[{"id":123},{"id":456}]}`)
		case "/user/installations/123/repositories":
			fmt.Fprint(w, `{"repositories":[{"full_name":"Owner/Repo","private":true}]}`)
		case "/user/installations/456/repositories":
			fmt.Fprint(w, `{"repositories":[{"full_name":"Other/Project"},{"full_name":"owner/repo"}]}`)
		case "/repos/other/private/issues":
			http.Error(w, "private details", http.StatusForbidden)
		case "/repos/other/private/pulls":
			http.Error(w, "private details", http.StatusNotFound)
		case "/repos/owner/repo/issues", "/repos/owner/repo/pulls":
			if req.URL.Query().Get("state") != "open" {
				t.Error("state filter missing")
			}
			if req.URL.Query().Get("page") == "1" {
				// The origin and query in the link must never be followed.
				w.Header().Set("Link", `<https://example.invalid/elsewhere?page=99>; rel="next"`)
				fmt.Fprint(w, `[{"number":1,"state":"open","title":"a pull request","pull_request":{}},{"number":2,"state":"closed","title":"filtered"}]`)
			} else {
				fmt.Fprint(w, `[{"number":3,"state":"open","title":"issue","body":"hidden","html_url":"https://example.invalid/"},{"number":4,"state":"open","title":"extra"}]`)
			}
		default:
			t.Errorf("unexpected endpoint: %s", req.URL.Path)
			w.WriteHeader(404)
		}
	})
	integration, err := New("default", fakeToken{value: "test-token"}, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer integration.Close()
	tools := integration.Tools()
	for _, test := range []struct {
		index      int
		args, want string
	}{
		{0, `{}`, `{"items":[{"name":"owner/repo","url":"https://github.com/owner/repo"},{"name":"other/project","url":"https://github.com/other/project"}],"incomplete":false}`},
		{0, `{"limit":1}`, `{"items":[{"name":"owner/repo","url":"https://github.com/owner/repo"}],"incomplete":true}`},
		{1, `{"repository":"Owner/Repo","state":"open","limit":1}`, `{"items":[{"number":3,"title":"issue","state":"open","url":"https://github.com/owner/repo/issues/3"}],"incomplete":true}`},
		{2, `{"repository":"Owner/Repo","state":"open","limit":1}`, `{"items":[{"number":1,"title":"a pull request","state":"open","url":"https://github.com/owner/repo/pull/1"}],"incomplete":true}`},
	} {
		result, err := tools[test.index].Execute(context.Background(), json.RawMessage(test.args))
		if err != nil || result != test.want {
			t.Fatalf("result=%s, err=%v", result, err)
		}
	}
	count := requestCount.Load()
	for _, index := range []int{1, 2} {
		result, err := tools[index].Execute(context.Background(), json.RawMessage(`{"repository":"Other/Private","state":"open"}`))
		if result != "" || !errors.Is(err, errAccess) || strings.Contains(err.Error(), "private details") {
			t.Fatalf("inaccessible repository: result=%q err=%v", result, err)
		}
	}
	if requestCount.Load() != count+2 {
		t.Fatal("expected one authenticated request per repository access decision")
	}
	count = requestCount.Load()
	for _, name := range []string{"https://evil.invalid/owner/repo", "owner/..", "owner/r%2fother", " owner/repo", "owner/repo?x=1", "owner/repo/extra"} {
		args, _ := json.Marshal(listArgs{Repository: name, State: "open", Limit: 10})
		if _, err := tools[1].Execute(context.Background(), args); err == nil {
			t.Fatalf("bad repo accepted: %s", name)
		}
	}
	if requestCount.Load() != count {
		t.Fatal("invalid repository identifier reached GitHub")
	}
}

func TestGitHubPaginationBudget(t *testing.T) {
	var pages atomic.Int32
	transport := testTransport(t, func(w http.ResponseWriter, req *http.Request) {
		want := strconv.Itoa(int(pages.Add(1)))
		if req.URL.Query().Get("page") != want {
			t.Errorf("expected page %s", want)
		}
		w.Header().Set("Link", `<https://api.github.com/?page=999>; rel="next"`)
		fmt.Fprint(w, `[]`)
	})
	integration, err := New("default", fakeToken{value: "test-token"}, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer integration.Close()
	result, err := integration.listIssues(context.Background(), listArgs{Repository: "owner/repo", State: "all", Limit: 1}, false)
	if err != nil || !result.Incomplete || pages.Load() != maxPages {
		t.Fatalf("result=%+v err=%v pages=%d", result, err, pages.Load())
	}
}

func TestGitHubRepositoryPaginationSharesBudget(t *testing.T) {
	var requests atomic.Int32
	transport := testTransport(t, func(w http.ResponseWriter, req *http.Request) {
		call := requests.Add(1)
		if call == 1 {
			fmt.Fprint(w, `{"installations":[{"id":1},{"id":2}]}`)
			return
		}
		if req.URL.Path != "/user/installations/1/repositories" ||
			req.URL.Query().Get("page") != strconv.Itoa(int(call-1)) {
			t.Errorf("unexpected repository page: %s", req.URL)
		}
		w.Header().Set("Link", `<https://api.github.com/?page=999>; rel="next"`)
		fmt.Fprint(w, `{"repositories":[{"full_name":"owner/repo"}]}`)
	})
	integration, err := New("default", fakeToken{value: "test-token"}, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer integration.Close()
	result, err := integration.listRepositories(context.Background(), 10)
	if err != nil || !result.Incomplete || len(result.Items) != 1 || requests.Load() != maxPages {
		t.Fatalf("result=%+v err=%v requests=%d", result, err, requests.Load())
	}
}
