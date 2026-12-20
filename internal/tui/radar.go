package tui

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"boba/internal/app"
	"boba/internal/llm"
	"boba/internal/radar/indexing"
	"boba/internal/radar/sidecar"
	tea "charm.land/bubbletea/v2"
)

type Radar interface {
	Discover(context.Context) ([]indexing.Repository, error)
	Register(string) error
	Repositories() []indexing.Repository
	RepositoryStats(context.Context) ([]sidecar.RepositoryStat, error)
	Run(context.Context, func(indexing.Progress)) (indexing.Progress, error)
	WaitIdle(context.Context) error
	Search(context.Context, indexing.SearchRequest) (indexing.SearchResult, error)
	Inspect(context.Context, sidecar.Candidate) (indexing.Match, error)
	Pins(context.Context, int) (sidecar.PinPage, error)
	SetPreference(context.Context, string, sidecar.Candidate) error
}

const radarHelp = "/radar status · /radar repos · /radar register <repository-id>\n" +
	"/radar search <query> · /radar inspect <id> · /radar pins [offset]\n" +
	"/radar pin <id> · /radar unpin <id> · /radar dismiss <id>\n" +
	"/radar refresh · /radar pause · /radar resume · /radar cancel\n" +
	"/radar share   Share pins with the model on the next chat turn\n" +
	"/radar events [repository-id|all] [before-id] · /radar findings [state] [after-id]\n" +
	"/radar finding <id> · /radar resolve <id> · /radar dismiss-finding <id>\n" +
	"/radar monitor <repos|start|stop|status|health|pause|resume|git-on|git-off|execution-on|execution-off>\n" +
	capsuleHelp

type radarState struct {
	service              Radar
	cancel               context.CancelFunc
	job, stopping, state string
	progress             indexing.Progress
	results, pins        map[string]sidecar.Candidate
	shareNext, sharing   bool
}

type radarProgress struct{ progress indexing.Progress }
type radarShareNotice string
type radarEventNotice string
type radarDone struct {
	service      Radar
	text         string
	progress     indexing.Progress
	refs         map[string]sidecar.Candidate
	err          error
	stopErr      error
	statsErr     error
	initializing bool
}

func isRadarCommand(command string) bool {
	args := strings.Fields(command)
	return len(args) != 0 && strings.EqualFold(args[0], "/radar")
}

func (m *model) runRadar(command string) tea.Cmd {
	args := strings.Fields(command)[1:]
	action, argument := "help", ""
	if len(args) > 0 {
		action = strings.ToLower(args[0])
	}
	switch action {
	case "capsules", "capsule":
		return m.runCapsule(args)
	case "events", "findings", "finding", "resolve", "dismiss-finding", "monitor":
		if action == "monitor" {
			args = args[1:]
		} else if action == "dismiss-finding" {
			args[0] = "dismiss"
		} else {
			args[0] = action
		}
		return m.runRadarEvents(args)
	}
	if action == "search" && len(args) > 1 {
		// Preserve the natural-language query after the command token.
		rest := strings.TrimSpace(command)
		rest = strings.TrimSpace(rest[len("/radar"):])
		argument = strings.TrimSpace(rest[len(args[0]):])
	} else if len(args) == 2 {
		argument = args[1]
	}
	offset := 0
	switch action {
	case "help", "status", "repos", "refresh", "pause", "resume", "cancel", "share":
		if len(args) > 1 {
			m.add("Radar", radarHelp)
			return nil
		}
	case "register", "inspect", "pin", "unpin", "dismiss":
		if len(args) != 2 {
			m.add("Radar", radarHelp)
			return nil
		}
	case "search":
		if argument == "" {
			m.add("Radar", "Usage: /radar search <query>")
			return nil
		}
	case "pins":
		var err error
		if len(args) == 2 {
			offset, err = strconv.Atoi(argument)
		}
		if len(args) > 2 || err != nil || offset < 0 || offset >= 1024 {
			m.add("Radar", "Usage: /radar pins [offset]")
			return nil
		}
	default:
		m.add("Radar", radarHelp)
		return nil
	}
	if action == "help" {
		m.add("Radar", radarHelp+"\nRadar is local. Start TUI with --radar-root to opt in.")
		return nil
	}
	if m.settings.OpenRadar == nil {
		m.add("Radar", "Disabled. Start Boba TUI with --radar-root to opt in.")
		return nil
	}
	if m.settings.RadarSetupError != nil {
		m.logRadar("setup", m.settings.RadarSetupError)
		return nil
	}
	radar := &m.radar
	switch action {
	case "share":
		if radar.shareNext {
			radar.shareNext = false
			m.add("Radar", "Sharing canceled. Pins stay local.")
		} else if radar.service == nil || len(radar.service.Repositories()) == 0 {
			m.add("Radar", "Register a repository with /radar repos and /radar register before sharing pins.")
		} else if m.cancelTurn != nil {
			m.add("Radar", "Finish the current chat turn before sharing pins.")
		} else {
			radar.shareNext = true
			m.add("Radar", "Your next chat turn will send fresh saved pins to the configured LLM provider. Tool calls on that turn require approval. Run /radar share again to cancel.")
		}
		return nil
	case "status":
		state := radar.state
		if state == "" {
			state = "idle"
		}
		if radar.stopping != "" {
			state = "stopping"
		}
		count := 0
		service := "configured, starts on demand"
		if radar.service != nil {
			count = len(radar.service.Repositories())
			service = "initialized"
		}
		m.add("Radar", fmt.Sprintf("Service %s · %d registered repositories · %s\n%s", service, count, state, radarSummary(radar.progress)))
		if radar.shareNext {
			m.add("Radar", "Pin sharing is enabled for the next chat turn.")
		}
		return nil
	case "pause", "cancel":
		if radar.job != "index" || radar.stopping != "" {
			m.add("Radar", "No active indexing operation to stop.")
			return nil
		}
		radar.stopping = action
		radar.cancel()
		m.add("Radar", "Stop requested. Waiting for the indexer to finish.")
		return nil
	}
	if radar.sharing {
		m.add("Radar", "Wait for the chat turn that is sharing pins to finish.")
		return nil
	}
	if radar.cancel != nil {
		m.add("Radar", "Wait for the current Radar operation.")
		return nil
	}
	if action == "resume" && radar.state != "paused" {
		m.add("Radar", "Indexing is not paused. Run /radar refresh to start a scan.")
		return nil
	}
	var ref sidecar.Candidate
	switch action {
	case "inspect", "pin", "unpin", "dismiss":
		var ok bool
		ref, ok = radar.reference(argument)
		if !ok {
			m.add("Radar", "Unknown or ambiguous result ID. Run /radar search or /radar pins.")
			return nil
		}
	}
	ctx, cancel := context.WithCancel(m.ctx)
	radar.cancel, radar.job = cancel, action
	if action == "refresh" || action == "resume" {
		radar.job, radar.state, radar.progress = "index", "indexing", indexing.Progress{}
		m.add("Radar", "Indexing requested.")
	}
	service, open := radar.service, m.settings.OpenRadar
	m.worker.Go(func() {
		defer cancel()
		result := radarDone{service: service}
		if result.service == nil {
			result.service, result.err = open(ctx)
			result.initializing = result.err != nil
		}
		if result.err == nil {
			progress := func(p indexing.Progress) {
				select {
				case m.approval.events <- radarProgress{p}:
				default:
				}
			}
			result = radarAction(ctx, result.service, action, argument, offset, ref, progress)
			if (action == "refresh" || action == "resume") &&
				(errors.Is(result.err, context.Canceled) || errors.Is(result.err, context.DeadlineExceeded)) {
				drain, done := context.WithTimeout(m.ctx, 45*time.Second)
				result.stopErr = result.service.WaitIdle(drain)
				done()
			}
		}
		select {
		case m.approval.events <- result:
		case <-m.ctx.Done():
		}
	})
	return nil
}

func (m *model) runRadarEvents(args []string) tea.Cmd {
	if m.settings.RadarEvents == nil {
		m.add("Radar events", "Disabled. Configure radar.events_enabled and checkout roots.")
		return nil
	}
	if len(args) == 0 {
		m.add("Radar events", radarHelp)
		return nil
	}
	// Restrict the shared command surface to local event/monitor operations.
	switch args[0] {
	case "repos", "start", "stop", "status", "health", "pause", "resume", "git-on", "git-off", "execution-on", "execution-off", "events", "findings", "finding", "resolve", "dismiss":
	default:
		m.add("Radar events", radarHelp)
		return nil
	}
	run := m.settings.RadarEvents
	m.worker.Go(func() {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		text, err := run(ctx, args)
		if err != nil {
			text = err.Error()
		}
		select {
		case m.approval.events <- radarEventNotice(text):
		case <-m.ctx.Done():
		}
	})
	return nil
}

func (state *radarState) reference(prefix string) (sidecar.Candidate, bool) {
	prefix = strings.ToLower(prefix)
	if len(prefix) < 12 || len(prefix) > 64 {
		return sidecar.Candidate{}, false
	}
	id := ""
	var found sidecar.Candidate
	for _, refs := range []map[string]sidecar.Candidate{state.results, state.pins} {
		for key, ref := range refs {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			if id != "" && id != key {
				return sidecar.Candidate{}, false
			}
			id, found = key, ref
		}
	}
	return found, id != ""
}

func radarAction(ctx context.Context, service Radar, action, argument string, offset int,
	ref sidecar.Candidate, progress func(indexing.Progress)) (result radarDone) {
	result.service = service
	switch action {
	case "repos":
		found, err := service.Discover(ctx)
		if err != nil {
			result.err = err
			return
		}
		registered := make(map[string]bool)
		for _, repo := range service.Repositories() {
			registered[repo.ID] = true
		}
		stats, statsErr := service.RepositoryStats(ctx)
		result.statsErr = statsErr
		files := make(map[string]int, len(stats))
		for _, stat := range stats {
			files[stat.RepositoryID] = stat.Files
		}
		var text strings.Builder
		fmt.Fprintf(&text, "%d registered · %d discovered\n", len(registered), len(found))
		for _, repo := range found {
			state := "available to register"
			if registered[repo.ID] {
				switch count, exists := files[repo.ID]; {
				case statsErr != nil:
					state = "registered, index status unavailable"
				case exists:
					state = fmt.Sprintf("registered, %d indexed files", count)
				default:
					state = "registered, awaiting indexing"
				}
			}
			fmt.Fprintf(&text, "%s  %s  (%s)\n", repo.ID, repo.Path, state)
			delete(registered, repo.ID)
		}
		for _, repo := range service.Repositories() {
			if registered[repo.ID] {
				fmt.Fprintf(&text, "%s  %s  (registered, not currently discovered)\n", repo.ID, repo.Path)
			}
		}
		text.WriteString("Use /radar register <repository-id>, then /radar refresh.")
		result.text = text.String()
	case "register":
		result.err = service.Register(argument)
		if result.err == nil {
			result.text = "Repository registered. Run /radar refresh to index it."
		}
	case "refresh", "resume":
		var last time.Time
		var previous indexing.Progress
		result.progress, result.err = service.Run(ctx, func(p indexing.Progress) {
			if p.FileChunksTotal != previous.FileChunksTotal || time.Since(last) >= 250*time.Millisecond {
				last = time.Now()
				previous = p
				progress(p)
			}
		})
	case "search":
		matches, err := service.Search(ctx, indexing.SearchRequest{Query: argument, Filter: sidecar.RetrievalFilter{OmitDismissed: true}})
		if err != nil {
			result.err = err
			return
		}
		result.refs = make(map[string]sidecar.Candidate)
		var text strings.Builder
		if len(matches.Matches) == 0 {
			text.WriteString("No current matches. Register and index a repository with /radar repos and /radar refresh.\n")
		}
		for _, match := range matches.Matches {
			result.refs[indexing.ResultID(match.Candidate)] = match.Candidate
			text.WriteString(radarExcerpt(match, false) + "\n")
		}
		fmt.Fprintf(&text, "%d candidates · %d stale · %d over budget", matches.CandidatesExamined, matches.StaleOmitted, matches.BudgetOmitted)
		if matches.CandidateCeilingReached {
			text.WriteString(" · candidate ceiling reached")
		}
		result.text = text.String()
	case "pins":
		page, err := service.Pins(ctx, offset)
		if err != nil {
			result.err = err
			return
		}
		result.refs = make(map[string]sidecar.Candidate)
		var text strings.Builder
		if len(page.References) == 0 {
			text.WriteString("No pins on this page.")
		}
		for _, ref := range page.References {
			id := indexing.ResultID(ref)
			_, err := service.Inspect(ctx, ref)
			if errors.Is(err, indexing.ErrStaleResult) {
				fmt.Fprintf(&text, "%s  Stale pin (%s). Use /radar unpin %s.\n", radarSource(ref), err, id[:12])
			} else if err != nil {
				result.err = err
				return
			} else {
				text.WriteString(radarSource(ref) + " · Fresh, eligible to share\n")
			}
			result.refs[id] = ref
		}
		if page.More {
			fmt.Fprintf(&text, "Run /radar pins %d for more.", offset+8)
		}
		result.text = text.String()
	case "inspect":
		match, err := service.Inspect(ctx, ref)
		result.err = err
		if err == nil {
			result.text = radarExcerpt(match, true)
		}
	case "pin", "unpin", "dismiss":
		result.err = service.SetPreference(ctx, action, ref)
		if result.err == nil {
			result.text = map[string]string{"pin": "Result pinned locally. Use /radar share to include pins with the next prompt.", "unpin": "Pin removed.", "dismiss": "Result dismissed."}[action]
		}
	}
	return
}

func radarSource(ref sidecar.Candidate) string {
	return fmt.Sprintf("%.12s · repo %.12s · %s lines %d–%d", indexing.ResultID(ref), ref.RepositoryID, ref.Path, ref.StartLine, ref.EndLine)
}

func (m *model) continueWithRadar(ctx context.Context, history []llm.Message, message string, radar Radar) (llm.Response, []llm.Message, error) {
	if radar == nil {
		return m.runtime.Continue(ctx, history, message)
	}
	notice := func(text string) {
		select {
		case m.approval.events <- radarShareNotice(text):
		case <-ctx.Done():
		}
	}
	runtime, ok := m.runtime.(interface {
		ContinueWithReference(context.Context, []llm.Message, string, string) (llm.Response, []llm.Message, error)
	})
	if !ok {
		notice("Sharing is unavailable. Sending your message without pins.")
		return m.runtime.Continue(ctx, history, message)
	}
	budget := m.settings.RadarContextBytes
	if budget == 0 {
		budget = app.DefaultRadarContextBytes
	}
	local, cancel := context.WithTimeout(ctx, 5*time.Second)
	reference, report, err := app.PrepareRadarContext(local, radar, budget, m.settings.ExportProviderCredential)
	cancel()
	if ctx.Err() != nil {
		return llm.Response{}, nil, ctx.Err()
	}
	if err != nil {
		notice("Could not verify saved pins locally. Sending your message without pins.")
		return m.runtime.Continue(ctx, history, message)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Pins available %d · eligible %d · selected for provider %d · stale %d · invalid %d · duplicate %d · omitted by budget %d · %d/%d bytes",
		report.Available, report.Eligible, len(report.Injected), report.Stale, report.Invalid, report.Duplicate, report.BudgetOmitted, report.BytesUsed, budget)
	for _, ref := range report.Injected {
		text.WriteString("\nSharing " + radarSource(ref))
	}
	for _, skip := range report.Skipped {
		text.WriteString("\nSkipped " + radarSource(skip.Source) + " (" + skip.Reason + ")")
	}
	notice(text.String())
	return runtime.ContinueWithReference(ctx, history, message, reference)
}

func radarExcerpt(match indexing.Match, full bool) string {
	id := indexing.ResultID(match.Candidate)
	content := match.Content
	repo := match.RepositoryID
	if !full {
		id, repo = id[:12], repo[:12]
		if chars := []rune(content); len(chars) > 120 {
			content = string(chars[:120]) + "…"
		}
	}
	header := fmt.Sprintf("%s · %s · %s lines %d–%d · %s · %.3f", id, repo, match.Path,
		match.StartLine, match.EndLine, match.Language, match.Score)
	if full {
		header += "\nChunk " + match.ChunkID + "\nFingerprint " + match.Fingerprint
	}
	return header + "\n" + content
}

func radarSummary(progress indexing.Progress) string {
	summary := fmt.Sprintf("Repositories %d/%d · files %d discovered, %d indexed, %d unchanged, %d skipped, %d removed, %d failed · current repository %s",
		progress.RepositoriesScanned, progress.Repositories, progress.FilesDiscovered, progress.FilesIndexed,
		progress.Unchanged, progress.Skipped, progress.Removed, progress.Failures, available(progress.RepositoryID))
	if progress.FileChunksTotal > 0 {
		summary += fmt.Sprintf("\nCurrent file: %d/%d chunks embedded", progress.FileChunksDone, progress.FileChunksTotal)
	}
	if progress.ErrorCode != "" {
		summary += "\nLast indexing error: " + progress.ErrorCode
	}
	return summary
}

func (m *model) finishRadar(result radarDone) {
	radar := &m.radar
	job, stopping := radar.job, radar.stopping
	radar.cancel, radar.job, radar.stopping = nil, "", ""
	radar.service = result.service
	if job == "index" {
		radar.progress = result.progress
		switch {
		case result.stopErr != nil:
			radar.state = "stop unconfirmed"
		case result.err == nil:
			radar.state = "complete"
		case errors.Is(result.err, context.Canceled) && stopping == "pause":
			radar.state = "paused"
		case errors.Is(result.err, context.Canceled):
			radar.state = "canceled"
		default:
			radar.state = "failed"
		}
		m.add("Radar", "Indexing "+radar.state+".\n"+radarSummary(result.progress))
	}
	if result.err != nil {
		if job != "index" || !errors.Is(result.err, context.Canceled) {
			if result.initializing {
				job = "initialization"
			}
			m.logRadar(job, result.err)
		}
		return
	}
	if job == "search" {
		radar.results = result.refs
	}
	if job == "pins" {
		radar.pins = result.refs
	}
	if result.text != "" {
		m.add("Radar", result.text)
	}
	if result.statsErr != nil {
		m.logRadar("repository index status", result.statsErr)
	}
}

// Log only the command stage and known, sanitized errors to the TUI transcript.
// Wrapped causes remain available internally and may contain private paths or data.
func (m *model) logRadar(stage string, err error) {
	m.add("Radar diagnostic", stage+": "+radarError(err))
}

func radarError(err error) string {
	var remote *sidecar.RemoteError
	switch {
	case errors.Is(err, sidecar.ErrBundle) && errors.Is(err, sidecar.ErrNodeExecutable):
		return "The bundled Radar Node executable is missing or invalid. From the source checkout, pass --radar-entry .\\radar-sidecar\\dist\\index.js."
	case errors.Is(err, sidecar.ErrBundle):
		return "Bundled Radar files are missing or invalid. From the source checkout, pass --radar-entry .\\radar-sidecar\\dist\\index.js."
	case errors.Is(err, sidecar.ErrNodeNotOnPATH):
		return "Node.js was not found on PATH. Check that node -v works in this terminal."
	case errors.Is(err, sidecar.ErrNodeExecutable):
		return "The resolved Radar Node executable is unavailable or invalid."
	case errors.Is(err, sidecar.ErrEntrypoint):
		return "The compiled Radar entrypoint is missing or invalid. Build radar-sidecar and check --radar-entry."
	case errors.Is(err, sidecar.ErrKnowledgeConfig):
		return "Radar knowledge configuration is invalid. Check the provider, local model directory, and Radar data directory."
	case errors.Is(err, sidecar.ErrKnowledgeDisabled):
		return "Radar knowledge was not enabled for this sidecar."
	case errors.Is(err, app.ErrRadarGitHubRequired):
		return "Radar requires a valid GitHub connection. Check /github status and reconnect if needed."
	case errors.Is(err, indexing.ErrRoot):
		return "Radar root is invalid or unavailable. Pass an existing absolute local directory below the filesystem root."
	case errors.Is(err, indexing.ErrScan):
		return "Radar could not complete the local repository scan. Check filesystem access and retry."
	case errors.Is(err, indexing.ErrLimit):
		return "Radar reached a scan limit. Choose narrower repository roots."
	case errors.Is(err, sidecar.ErrLaunch):
		return "Radar could not launch the Node child process. Check the Node installation and file permissions."
	case errors.Is(err, sidecar.ErrHandshake) && errors.Is(err, sidecar.ErrProtocol):
		return "Radar sidecar handshake rejected. Rebuild the Go application and compiled sidecar from the same checkout."
	case errors.Is(err, sidecar.ErrHandshake):
		return "Radar sidecar did not complete its handshake. Check the compiled entrypoint and Node dependencies."
	case errors.Is(err, sidecar.ErrRestartLimit):
		return "Radar sidecar restart limit reached. Restart the TUI after correcting the startup failure."
	case errors.Is(err, sidecar.ErrExited):
		return "The Radar sidecar exited before completing this request."
	case errors.Is(err, indexing.ErrStaleResult):
		return "This source is stale, excluded, or deleted. Refresh the index and search again."
	case errors.Is(err, indexing.ErrUnreviewed):
		return "Discover and register a repository with /radar repos first."
	case errors.Is(err, indexing.ErrPartial):
		return "Indexing was incomplete. Check status and refresh to continue."
	case errors.Is(err, indexing.ErrSearchInput):
		return "Invalid Radar search or result reference."
	case errors.Is(err, context.Canceled):
		return "Radar operation canceled."
	case errors.Is(err, context.DeadlineExceeded):
		return "Radar operation timed out."
	case errors.As(err, &remote):
		return remote.Error()
	default:
		return "Radar unavailable for this operation."
	}
}
