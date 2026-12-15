package authflow

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/authbroker"
	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/credentials"
)

func TestRefreshRecoveryResponseCanonicalNulls(t *testing.T) {
	data, err := authproto.CanonicalProtocolJSON(authbroker.RefreshRecoveryResponse{
		RefreshOperationStatus: authbroker.RefreshOperationStatus{State: refreshstore.Open},
	})
	if err != nil {
		t.Fatal(err)
	}
	var out authbroker.RefreshRecoveryResponse
	if !decodeRefreshRecovery(data, &out) || out.State != refreshstore.Open || out.Result != nil || out.DispatchUntil != nil {
		t.Fatal("valid open response with null fields was rejected")
	}
	for _, malformed := range []string{
		strings.Replace(string(data), `"result":null,`, "", 1),
		strings.Replace(string(data), `"result":null`, `"result":null,"result":null`, 1),
		strings.Replace(string(data), `"result":null`, `"Result":null`, 1),
		strings.Replace(string(data), `"result":null`, `"result":null,"unknown":null`, 1),
		" " + string(data),
	} {
		if decodeRefreshRecovery([]byte(malformed), &out) {
			t.Fatal("accepted a noncanonical recovery response")
		}
	}
}

const refreshProcessEnv = "BOBA_TEST_REFRESH_PROCESS"

type refreshProcessInput struct {
	Profile             credentials.ProfileID
	Account, Connection string
	Trust               ReleaseTrust
	Certificate         []byte
	Expected            [32]byte
}

type processRefreshProbe struct {
	head, rotate                            atomic.Int32
	bothHeads, rotating, recovered, release chan struct{}
	recoverOnce                             sync.Once
}

func (p *processRefreshProbe) serve(broker http.Handler, w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case authproto.ManifestHeadPath:
		switch p.head.Add(1) {
		case 1:
			select {
			case <-p.bothHeads:
			case <-r.Context().Done():
				return
			}
		case 2:
			close(p.bothHeads)
		}
	case authbroker.RefreshRotatePath:
		if p.rotate.Add(1) == 1 {
			close(p.rotating)
		}
		select {
		case <-p.release:
		case <-r.Context().Done():
			return
		}
	case authbroker.RefreshRecoverPath:
		select {
		case <-p.rotating:
			broker.ServeHTTP(w, r)
			p.recoverOnce.Do(func() { close(p.recovered) })
			return
		default:
		}
	}
	broker.ServeHTTP(w, r)
}

func verifySeparateRefreshProcesses(t *testing.T, client *Client, browser *http.Client, server *httptest.Server,
	store *credentials.Store, dbPath, app string, rotations *atomic.Int32, probeRef *atomic.Pointer[processRefreshProbe]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	id := credentials.ProfileID{Service: "github", Registration: authproto.GitHubRegistration(app), Name: authproto.Random()}
	t.Cleanup(func() {
		defer store.Delete(context.Background(), id)
		if row, err := store.Read(context.Background(), id); err == nil {
			for _, journal := range []*credentials.PendingRefresh{row.Pending, row.Acknowledged} {
				if journal != nil {
					if err := store.DeleteOperationKey(context.Background(), journal.Binding(), func(credentials.Profile, error) bool { return true }); err != nil {
						t.Error("remove disposable recovery key", err)
					}
				}
			}
		}
	})
	if _, err := client.ConnectGitHub(ctx, store, id.Name, app, func(ctx context.Context, target string) error {
		return simulateBrowser(ctx, browser, target, "mock-github")
	}); err != nil {
		t.Fatal(err)
	}
	var original credentials.Profile
	if err := store.WithProfile(ctx, id, func(edit *credentials.Edit) error {
		row, err := edit.Current()
		if err != nil {
			return err
		}
		row.AccessExpires = time.Now().Add(-time.Minute)
		original = row
		edit.Replace(row)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := rotations.Load()
	params := refreshProcessInput{Profile: id, Account: original.AccountID, Connection: original.ConnectionID,
		Trust: *client.trust, Certificate: server.Certificate().Raw,
		Expected: sha256.Sum256([]byte(fmt.Sprintf("ghu_rotated_%d", before+1)))}
	data, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	probe := &processRefreshProbe{bothHeads: make(chan struct{}), rotating: make(chan struct{}),
		recovered: make(chan struct{}), release: make(chan struct{})}
	probeRef.Store(probe)
	defer probeRef.Store(nil)
	var release sync.Once
	defer release.Do(func() { close(probe.release) })

	runPair := func() ([]int, <-chan error) {
		t.Helper()
		result := make(chan error, 2)
		var pids []int
		for range 2 {
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsRefreshCoordinatorChild$", "-test.v")
			child.Env = append(os.Environ(), refreshProcessEnv+"="+string(data))
			var output strings.Builder
			child.Stdout, child.Stderr = &output, &output
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			pids = append(pids, child.Process.Pid)
			go func() {
				if err := child.Wait(); err != nil {
					result <- fmt.Errorf("child PID %d: %w\n%s", child.Process.Pid, err, output.String())
					return
				}
				result <- nil
			}()
		}
		if pids[0] == pids[1] || pids[0] == os.Getpid() || pids[1] == os.Getpid() {
			t.Fatal("expected two separate child processes")
		}
		return pids, result
	}
	pids, results := runPair()
	select {
	case <-probe.recovered:
	case err := <-results:
		t.Fatalf("child exited before the concurrent recovery checkpoint: %v", err)
	case <-ctx.Done():
		t.Fatal("second process did not reach recovery while rotate was blocked")
	}
	inFlight, err := store.Read(ctx, id)
	if err != nil || inFlight.Pending == nil || inFlight.Pending.Stage != credentials.RefreshDispatched ||
		inFlight.Generation != original.Generation || rotations.Load() != before || probe.rotate.Load() != 1 {
		t.Fatal("unexpected state before releasing rotate", err)
	}
	binding := inFlight.Pending.Binding()
	if _, err := store.LoadOperationKey(ctx, binding); err != nil {
		t.Fatal("in-flight recovery key is unavailable", err)
	}
	release.Do(func() { close(probe.release) })
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	saved, err := store.Read(ctx, id)
	if err != nil || saved.Generation != original.Generation+1 || !saved.AccessExpires.After(time.Now()) ||
		saved.Acknowledged == nil || saved.Acknowledged.Binding() != binding || sha256.Sum256([]byte(saved.AccessToken)) != params.Expected {
		t.Fatal("children did not converge on the same durable credential and recovery binding", err)
	}
	if _, err := store.LoadOperationKey(ctx, binding); err != nil {
		t.Fatal("ACK removed or replaced the recovery key", err)
	}
	restartPIDs, restarted := runPair()
	for range 2 {
		if err := <-restarted; err != nil {
			t.Fatal(err)
		}
	}
	final, err := store.Read(ctx, id)
	if err != nil || final.Generation != saved.Generation || final.Acknowledged == nil || final.Acknowledged.Binding() != binding ||
		probe.rotate.Load() != 1 || rotations.Load() != before+1 {
		t.Fatal("restart changed the operation or repeated dispatch", err)
	}
	if _, err := store.LoadOperationKey(ctx, binding); err != nil {
		t.Fatal("restart changed the recovery key", err)
	}
	dbURL := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(dbPath), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", dbURL.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var leases, operations int
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM leases WHERE app=? AND connection=?),
		(SELECT COUNT(*) FROM operations WHERE app=? AND connection=?)`,
		app, original.ConnectionID, app, original.ConnectionID).Scan(&leases, &operations); err != nil {
		t.Fatal("read durable broker counts", err)
	}
	if leases != 1 || operations != 1 {
		t.Fatalf("durable broker counts: leases=%d operations=%d", leases, operations)
	}
	t.Logf("PIDs %v and restart PIDs %v returned the same committed token; leases=%d operations=%d upstream=%d",
		pids, restartPIDs, leases, operations, rotations.Load()-before)
}

func TestWindowsRefreshCoordinatorChild(t *testing.T) {
	data := os.Getenv(refreshProcessEnv)
	if data == "" {
		t.Skip("subprocess helper")
	}
	var params refreshProcessInput
	if err := json.Unmarshal([]byte(data), &params); err != nil {
		t.Fatal("invalid fixture")
	}
	cert, err := x509.ParseCertificate(params.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	var trace []string
	client, err := NewClient(params.Trust.Origin, mockGitHubTransport(func(req *http.Request) (*http.Response, error) {
		res, err := transport.RoundTrip(req)
		if err != nil {
			trace = append(trace, req.URL.Path+" transport error")
		} else {
			trace = append(trace, fmt.Sprintf("%s %d", req.URL.Path, res.StatusCode))
		}
		return res, err
	}))
	if err != nil {
		t.Fatal(err)
	}
	client, err = client.WithReleaseTrust(params.Trust)
	if err != nil {
		t.Fatal(err)
	}
	store, err := credentials.OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := NewRefreshCoordinator(client, store, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	token, err := coordinator.AccessToken(ctx, params.Profile, params.Account, params.Connection)
	if err != nil || sha256.Sum256([]byte(token)) != params.Expected {
		t.Fatal("child did not receive the expected valid token", err, trace)
	}
}
