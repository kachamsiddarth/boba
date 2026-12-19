package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"boba/internal/app"
	"boba/internal/llm"
	"boba/internal/radar/indexing"
	"boba/internal/radar/sidecar"
	"boba/internal/tools"
)

type testRadar struct {
	radarResult                indexing.SearchResult
	query                      string
	registered                 []indexing.Repository
	searchErr, inspectErr      error
	preference                 string
	mayFinish, mayDrain        chan struct{}
	drainStarted               chan struct{}
	searchReady, searchRelease chan struct{}
	discoveryEmpty             bool
}

func (r *testRadar) Discover(context.Context) ([]indexing.Repository, error) {
	if r.discoveryEmpty {
		return nil, nil
	}
	return []indexing.Repository{{ID: "repo", Path: "selected/repo"}}, nil
}
func (r *testRadar) Register(id string) error {
	if id != "repo" {
		return indexing.ErrUnreviewed
	}
	r.registered = []indexing.Repository{{ID: id, Path: "selected/repo"}}
	return nil
}
func (r *testRadar) Repositories() []indexing.Repository { return r.registered }
func (r *testRadar) RepositoryStats(context.Context) ([]sidecar.RepositoryStat, error) {
	return []sidecar.RepositoryStat{{RepositoryID: "repo", Files: 2}}, nil
}
func (r *testRadar) Run(ctx context.Context, notify func(indexing.Progress)) (indexing.Progress, error) {
	progress := indexing.Progress{State: "running", RepositoryID: "repo", FilesIndexed: 2}
	notify(progress)
	<-ctx.Done()
	<-r.mayFinish
	progress.State = "canceled"
	return progress, ctx.Err()
}
func (r *testRadar) WaitIdle(ctx context.Context) error {
	if r.drainStarted != nil {
		r.drainStarted <- struct{}{}
	}
	select {
	case <-r.mayDrain:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (r *testRadar) Search(ctx context.Context, request indexing.SearchRequest) (indexing.SearchResult, error) {
	r.query = request.Query
	if r.searchReady != nil {
		close(r.searchReady)
		select {
		case <-r.searchRelease:
		case <-ctx.Done():
			return indexing.SearchResult{}, ctx.Err()
		}
	}
	if !request.Filter.OmitDismissed {
		return indexing.SearchResult{}, errors.New("missing dismissal filter")
	}
	return r.radarResult, r.searchErr
}
func (r *testRadar) Inspect(context.Context, sidecar.Candidate) (indexing.Match, error) {
	if r.inspectErr != nil {
		return indexing.Match{}, r.inspectErr
	}
	return r.radarResult.Matches[0], nil
}
func (r *testRadar) Pins(context.Context, int) (sidecar.PinPage, error) {
	return sidecar.PinPage{References: []sidecar.Candidate{r.radarResult.Matches[0].Candidate}}, nil
}
func (r *testRadar) SetPreference(_ context.Context, action string, _ sidecar.Candidate) error {
	r.preference = action
	return nil
}

func radarEvent(t *testing.T, m *model) {
	t.Helper()
	select {
	case event := <-m.approval.events:
		m.Update(event)
	case <-time.After(3 * time.Second):
		t.Fatal("Radar worker did not respond")
	}
}

func TestRadarEventsAreIndependentOfVectorSidecar(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{RadarEvents: func(_ context.Context, args []string) (string, error) {
		if strings.Join(args, " ") != "status" {
			return "", errors.New("unexpected event action")
		}
		return "fixture heartbeat", nil
	}}, NewApproval(time.Second), nil)
	submit(m, "/radar monitor status")
	radarEvent(t, m)
	m.worker.Wait()
	if text := m.entries[len(m.entries)-1].text; text != "fixture heartbeat" {
		t.Fatal(text)
	}
	submit(m, "/radar repos")
	if text := m.entries[len(m.entries)-1].text; !strings.Contains(text, "Disabled") {
		t.Fatal(text)
	}
}

type sharingRuntime struct{ references []string }

func (r *sharingRuntime) Continue(ctx context.Context, history []llm.Message, message string) (llm.Response, []llm.Message, error) {
	return r.ContinueWithReference(ctx, history, message, "")
}

func (r *sharingRuntime) ContinueWithReference(_ context.Context, _ []llm.Message, message, reference string) (llm.Response, []llm.Message, error) {
	r.references = append(r.references, reference)
	answer := llm.Message{Role: llm.RoleAssistant, Content: "Done"}
	return llm.Response{Message: answer}, []llm.Message{{Role: llm.RoleUser, Content: message}, answer}, nil
}

func (*sharingRuntime) ToolAvailability() ([]tools.ToolAvailability, error) { return nil, nil }

func TestRadarSharesOnlyOneExplicitTurn(t *testing.T) {
	ref := sidecar.Candidate{Path: "notes.md", StartLine: 1, EndLine: 1}
	backend := &testRadar{registered: []indexing.Repository{{ID: "repo"}},
		radarResult: indexing.SearchResult{Matches: []indexing.Match{{Candidate: ref, Content: "private fixture excerpt"}}}}
	runtime := &sharingRuntime{}
	m := newModel(t.Context(), runtime, Settings{OpenRadar: func(context.Context) (Radar, error) {
		return backend, nil
	}}, NewApproval(time.Second), nil)
	m.radar.service = backend
	submit(m, "before sharing")
	radarEvent(t, m)
	submit(m, "/radar share")
	if !m.radar.shareNext || !strings.Contains(m.entries[len(m.entries)-1].text, "configured LLM provider") {
		t.Fatal("sharing was not armed with a privacy notice")
	}
	submit(m, "selected prompt")
	radarEvent(t, m) // Privacy-safe selection summary, then completed turn.
	if text := m.entries[len(m.entries)-1].text; !strings.Contains(text, "selected for provider 1") ||
		!strings.Contains(text, "notes.md") || strings.Contains(text, "private fixture excerpt") {
		t.Fatalf("invalid sharing notice: %s", text)
	}
	radarEvent(t, m)
	submit(m, "/radar share")
	submit(m, "/clear")
	submit(m, "new conversation")
	radarEvent(t, m)
	m.worker.Wait()
	if len(runtime.references) != 3 || runtime.references[0] != "" || runtime.references[2] != "" ||
		!strings.Contains(runtime.references[1], "private fixture excerpt") {
		t.Fatal("pin sharing escaped the selected turn")
	}
}

func TestRadarCommandsAndFreshness(t *testing.T) {
	ref := sidecar.Candidate{
		CandidateKey: sidecar.CandidateKey{RepositoryID: strings.Repeat("a", 64), ChunkID: strings.Repeat("b", 64), Fingerprint: strings.Repeat("c", 64)},
		Path:         "core.go", Language: "go", StartLine: 3, EndLine: 4, Score: 0.8125,
	}
	backend := &testRadar{}
	m := newModel(t.Context(), nil, Settings{OpenRadar: func(context.Context) (Radar, error) { return backend, nil }}, NewApproval(time.Second), nil)
	send := func(command, want string) {
		t.Helper()
		submit(m, command)
		radarEvent(t, m)
		if !strings.Contains(m.entries[len(m.entries)-1].text, want) {
			t.Fatalf("%q: %+v", want, m.entries)
		}
	}
	send("/radar repos", "0 registered")
	send("/radar register repo", "Repository registered")
	send("/radar repos", "2 indexed files")
	send("/radar search no match", "No current matches")
	backend.radarResult.Matches = []indexing.Match{{Candidate: ref, Content: "func demo() {}"}}
	send("/RaDaR search named  function", "core.go lines 3–4")
	if backend.query != "named  function" || len(m.history) != 0 {
		t.Fatal("Radar command reached chat or changed query")
	}
	id := indexing.ResultID(ref)[:12]
	send("/radar inspect "+id, "Fingerprint "+ref.Fingerprint)
	send("/radar pin "+id, "Result pinned")
	if backend.preference != "pin" {
		t.Fatal("pin not dispatched")
	}
	backend.inspectErr = indexing.ErrStaleResult
	send("/radar pins", "Stale pin")
	send("/radar inspect "+id, "stale, excluded, or deleted")
	send("/radar unpin "+id, "Pin removed")
	backend.inspectErr = nil
	send("/radar dismiss "+id, "Result dismissed")
	backend.searchErr = &sidecar.RemoteError{Code: -32112}
	send("/radar search test", "Ollama could not run the model")
	m.worker.Wait()
}

func TestRadarPauseWaitsForStoppedSidecarAndResumeCanCancel(t *testing.T) {
	backend := &testRadar{mayFinish: make(chan struct{}), mayDrain: make(chan struct{}), drainStarted: make(chan struct{}, 2)}
	m := newModel(t.Context(), nil, Settings{OpenRadar: func(context.Context) (Radar, error) { return backend, nil }}, NewApproval(time.Second), nil)
	submit(m, "/radar refresh")
	radarEvent(t, m)
	if m.radar.progress.FilesIndexed != 2 {
		t.Fatal("progress message not applied")
	}
	submit(m, "/radar status")
	if !strings.Contains(m.entries[len(m.entries)-1].text, "2 indexed") {
		t.Fatal("status blocked by indexing")
	}
	submit(m, "/radar pause")
	close(backend.mayFinish)
	select {
	case <-backend.drainStarted:
	case <-time.After(time.Second):
		t.Fatal("pause did not wait for the sidecar")
	}
	select {
	case event := <-m.approval.events:
		t.Fatalf("unexpected completion during sidecar drain: %T", event)
	default:
	}
	submit(m, "/radar resume")
	if m.radar.state == "paused" || m.radar.stopping != "pause" {
		t.Fatal("pause acknowledged too soon")
	}
	close(backend.mayDrain)
	radarEvent(t, m)
	if m.radar.state != "paused" {
		t.Fatalf("state %s", m.radar.state)
	}
	submit(m, "/radar resume")
	radarEvent(t, m)
	submit(m, "/radar cancel")
	radarEvent(t, m)
	if m.radar.state != "canceled" || m.radar.cancel != nil {
		t.Fatalf("state %s", m.radar.state)
	}
	m.worker.Wait()
}

func TestRadarUnavailableAndDisabled(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	submit(m, "/radar status")
	if !strings.Contains(m.entries[len(m.entries)-1].text, "Disabled") {
		t.Fatal("Radar should be opt-in")
	}
	m.settings.OpenRadar = func(context.Context) (Radar, error) { return nil, errors.New("private internal detail") }
	submit(m, "/radar repos")
	radarEvent(t, m)
	if last := m.entries[len(m.entries)-1].text; !strings.Contains(last, "unavailable") || strings.Contains(last, "private") {
		t.Fatal(last)
	}
}

func TestRadarSetupDiagnosticExplainsMissingBundle(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{
		OpenRadar: func(context.Context) (Radar, error) {
			t.Fatal("known setup failure should not start a worker")
			return nil, nil
		},
		RadarSetupError: errors.Join(sidecar.ErrBundle, sidecar.ErrNodeExecutable, errors.New("private underlying diagnostic")),
	}, NewApproval(time.Second), nil)
	for _, command := range []string{"/radar status", "/radar repos"} {
		submit(m, command)
		last := m.entries[len(m.entries)-1]
		if last.label != "Radar diagnostic" || !strings.Contains(last.text, "bundled Radar Node executable") ||
			!strings.Contains(last.text, `--radar-entry .\radar-sidecar\dist\index.js`) ||
			strings.Contains(last.text, "private") || strings.Contains(last.text, "GitHub") {
			t.Fatalf("%s: %+v", command, last)
		}
	}
}

func TestRadarDiagnosticsDistinguishIndependentFailures(t *testing.T) {
	private := errors.New("private diagnostic detail")
	for _, test := range []struct {
		err  error
		want string
	}{
		{errors.Join(app.ErrRadarGitHubRequired, private), "/github status"},
		{errors.Join(indexing.ErrRoot, private), "absolute local directory"},
		{errors.Join(sidecar.ErrHandshake, sidecar.ErrProtocol, private), "same checkout"},
		{errors.Join(sidecar.ErrLaunch, private), "launch the Node child process"},
	} {
		if text := radarError(test.err); !strings.Contains(text, test.want) || strings.Contains(text, "private") {
			t.Errorf("unexpected diagnostic: %s", text)
		}
	}
}

func TestRadarEmptyRepositoriesAndResponsiveSearch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	backend := &testRadar{discoveryEmpty: true, searchReady: make(chan struct{}), searchRelease: make(chan struct{})}
	m := newModel(ctx, nil, Settings{OpenRadar: func(context.Context) (Radar, error) { return backend, nil }}, NewApproval(time.Second), nil)
	submit(m, "/radar repos")
	radarEvent(t, m)
	if got := m.entries[len(m.entries)-1].text; !strings.Contains(got, "0 registered · 0 discovered") {
		t.Fatal(got)
	}
	submit(m, "/radar search local query")
	select {
	case <-backend.searchReady:
	case <-time.After(time.Second):
		t.Fatal("Search did not start")
	}
	submit(m, "/radar help")
	if got := m.entries[len(m.entries)-1].text; !strings.Contains(got, "/radar inspect") {
		t.Fatal(got)
	}
	close(backend.searchRelease)
	radarEvent(t, m)
	m.worker.Wait()
}
