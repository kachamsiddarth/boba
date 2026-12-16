package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"boba/internal/credentials"
)

type deviceTestTransport func(*http.Request) (*http.Response, error)

func (f deviceTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func deviceJSON(status int, value string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(value))}
}

const fakeGrant = `{"access_token":"ghu_new","refresh_token":"ghr_new","expires_in":28800,"refresh_token_expires_in":15897600,"token_type":"bearer"}`

func TestDeviceConnectAndRead(t *testing.T) {
	var polls int
	transport := deviceTestTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "github.com/login/device/code":
			if r.Method != "POST" || r.ParseForm() != nil || r.Form.Get("client_id") != "fixture-app" || len(r.Form) != 1 {
				t.Errorf("wrong device form")
			}
			return deviceJSON(200, `{"device_code":"private-device-code","user_code":"ABCD-EFGH","verification_uri":"https://github.com/login/device","expires_in":60,"interval":5}`), nil
		case "github.com/login/oauth/access_token":
			if r.ParseForm() != nil || len(r.Form) != 3 || r.Form.Get("device_code") != "private-device-code" || r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
				t.Errorf("wrong poll form")
			}
			polls++
			switch polls {
			case 1:
				return deviceJSON(200, `{"error":"authorization_pending"}`), nil
			case 2:
				return deviceJSON(200, `{"error":"slow_down","interval":12}`), nil
			}
			return deviceJSON(200, fakeGrant), nil
		case "api.github.com/user":
			if r.Header.Get("Authorization") != "Bearer ghu_new" {
				t.Error("missing authenticated identity request")
			}
			return deviceJSON(200, `{"login":"sample-user","id":42}`), nil
		case "api.github.com/user/installations":
			if r.URL.Query().Get("page") == "1" {
				response := deviceJSON(200, `{"installations":[{"id":10}]}`)
				response.Header.Set("Link", `<https://untrusted.invalid>; rel="next"`)
				return response, nil
			}
			return deviceJSON(200, `{"installations":[{"id":20}]}`), nil
		case "api.github.com/user/installations/10/repositories":
			return deviceJSON(200, `{"repositories":[{"full_name":"sample-user/one"}]}`), nil
		case "api.github.com/user/installations/20/repositories":
			return deviceJSON(200, `{"repositories":[{"full_name":"sample-user/two"}]}`), nil
		case "api.github.com/repos/sample-user/two":
			return deviceJSON(200, `{"full_name":"sample-user/two"}`), nil
		case "api.github.com/repos/sample-user/two/issues":
			return deviceJSON(200, `[{"number":1,"title":"Issue","state":"open"},{"number":2,"title":"Pull request","state":"open","pull_request":{}}]`), nil
		case "api.github.com/repos/sample-user/two/pulls":
			return deviceJSON(200, `[{"number":2,"title":"Pull request","state":"open"}]`), nil
		default:
			t.Error("unexpected endpoint")
			return nil, errors.New("unexpected")
		}
	})
	p := NewDeviceProfiles("fixture-app", transport)
	p.oauth = newDeviceOAuth("fixture-app", transport)
	p.durable = &memoryDeviceStore{records: map[string]string{}}
	var intervals []time.Duration
	p.oauth.wait = func(ctx context.Context, d time.Duration) error { intervals = append(intervals, d); return ctx.Err() }
	ctx := context.Background()
	login, err := p.Connect(ctx, "default", false, func(uri, code string) {
		if uri != deviceVerification || code != "ABCD-EFGH" {
			t.Error("wrong browser instructions")
		}
	})
	if login != "sample-user" || err != nil || fmt.Sprint(intervals) != "[5s 5s 12s]" {
		t.Fatalf("connect result or schedule mismatch: %v, %v", err, intervals)
	}
	if _, err := p.Source("missing"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatal("missing profile did not fail closed")
	}
	source, err := p.Source("default")
	if err != nil {
		t.Fatal(err)
	}
	service := NewReadService(source, transport)
	defer service.Close()
	names, partial, err := service.Repositories(ctx)
	if partial || err != nil || fmt.Sprint(names) != "[sample-user/one sample-user/two]" {
		t.Fatalf("unexpected repositories: %v %t %v", names, partial, err)
	}
	first, next, err := service.RepositoryPage(ctx, nil)
	if err != nil || next == nil || fmt.Sprint(first) != "[sample-user/one]" {
		t.Fatal("first repository page failed")
	}
	second, next, err := service.RepositoryPage(ctx, next)
	if err != nil || next != nil || fmt.Sprint(second) != "[sample-user/two]" {
		t.Fatal("second repository page failed")
	}
	repo, err := service.Select(ctx, "Sample-User/Two")
	if err != nil || repo != "sample-user/two" {
		t.Fatal("repository selection failed")
	}
	for _, pulls := range []bool{false, true} {
		items, incomplete, err := service.Issues(ctx, repo, pulls)
		if err != nil || incomplete || len(items) != 1 || (items[0].Number == 2) != pulls {
			t.Fatal("issues or pull requests were not separated")
		}
	}
	if err := p.Disconnect(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Token(ctx); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatal("disconnected source still authorized")
	}
}

func TestDeviceRefreshOnce(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprint(ambiguous), func(t *testing.T) {
			var calls int
			transport := deviceTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.ParseForm() != nil || len(r.Form) != 3 || r.Form.Get("refresh_token") != "ghr_old" || r.Form.Get("grant_type") != "refresh_token" {
					t.Error("wrong refresh form")
				}
				if ambiguous {
					return nil, errors.New("private-request-body-marker")
				}
				return deviceJSON(200, fakeGrant), nil
			})
			p := NewDeviceProfiles("fixture-app", nil)
			p.oauth = newDeviceOAuth("fixture-app", transport)
			store := &memoryDeviceStore{records: map[string]string{}}
			p.durable = store
			key, _ := p.key("default")
			now := time.Now().UTC()
			old := deviceRecord{1, "sample-user", "42", deviceGrant{"ghu_old", "ghr_old", now.Add(-time.Hour), now.Add(time.Hour)}}
			if err := saveDevice(store, key, old); err != nil {
				t.Fatal(err)
			}
			source, err := p.Source("default")
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for i := 0; i < 2; i++ {
				wg.Go(func() {
					token, err := source.Token(context.Background())
					if ambiguous {
						if token != "" || !errors.Is(err, errReconnect) {
							t.Error("ambiguous refresh did not fail closed")
						}
					} else if token != "ghu_new" || err != nil {
						t.Error("rotated access not returned")
					}
				})
			}
			wg.Wait()
			if calls != 1 {
				t.Fatalf("refresh requests = %d", calls)
			}
			saved, err := readDevice(store, key)
			if err != nil || ambiguous && saved.Refresh != "" || !ambiguous && saved.Refresh != "ghr_new" {
				t.Fatal("wrong durable refresh state")
			}
		})
	}
}

func TestDevicePollErrors(t *testing.T) {
	for _, tc := range []struct {
		body string
		want error
	}{
		{`{"error":"access_denied"}`, errDeviceDenied},
		{`{"error":"expired_token"}`, errDeviceExpired},
		{`{"error":"device_flow_disabled"}`, errDeviceDisabled},
		{`{"access_token":"private-bad-response"}`, errDeviceReply},
	} {
		oauth := newDeviceOAuth("fixture-app", deviceTestTransport(func(*http.Request) (*http.Response, error) { return deviceJSON(200, tc.body), nil }))
		oauth.wait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		if _, err := oauth.poll(context.Background(), deviceReply{Expires: 30, Interval: 5}); !errors.Is(err, tc.want) {
			t.Fatalf("want %v, got %v", tc.want, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := oauth.poll(ctx, deviceReply{Expires: 30, Interval: 5}); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	}
}
