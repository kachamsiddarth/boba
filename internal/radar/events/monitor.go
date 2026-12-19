package events

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"boba/internal/config"
)

const heartbeatInterval = time.Second

type Health struct {
	Running, Paused, Git, Execution, Stopping bool
	Heartbeat                                 time.Time
	Unavailable                               int
	LastCycleCompletedAt                      *time.Time
	LastCycleDiagnostics                      []CollectionDiagnostic
}

// CollectionDiagnostic is a bounded, safe classification. A retention
// failure has an empty RepositoryID because retention covers the entire store.
type CollectionDiagnostic struct {
	RepositoryID string
	Stage        string
	Code         string
	Timestamp    time.Time
}

type cycleReport struct {
	CompletedAt *time.Time
	Diagnostics []CollectionDiagnostic
}

func (s *Store) Health(ctx context.Context) (Health, error) {
	var h Health
	h.LastCycleDiagnostics = make([]CollectionDiagnostic, 0)
	var heartbeat int64
	var encoded []byte
	err := s.db.QueryRowContext(ctx, `SELECT heartbeat,stop,paused,git,execution,unavailable,last_cycle FROM monitor WHERE singleton=1`).
		Scan(&heartbeat, &h.Stopping, &h.Paused, &h.Git, &h.Execution, &h.Unavailable, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return h, nil
	}
	if err != nil {
		return h, ErrStore
	}
	var cycle cycleReport
	if len(encoded) > 8192 || json.Unmarshal(encoded, &cycle) != nil {
		return h, ErrStore
	}
	h.LastCycleCompletedAt = cycle.CompletedAt
	if cycle.Diagnostics != nil {
		h.LastCycleDiagnostics = cycle.Diagnostics
	}
	h.Heartbeat = time.UnixMilli(heartbeat).UTC()
	age := s.now().Sub(h.Heartbeat)
	h.Running = age >= 0 && age < 10*time.Second
	return h, nil
}

func (s *Store) Control(ctx context.Context, action string) error {
	var statement string
	switch action {
	case "stop":
		statement = "stop=1"
	case "pause":
		statement = "paused=1"
	case "resume":
		statement = "paused=0"
	case "git-on":
		statement = "git=1"
	case "git-off":
		statement = "git=0"
	case "execution-on":
		statement = "execution=1"
	case "execution-off":
		statement = "execution=0"
	default:
		return errors.New("invalid Radar monitoring action")
	}
	result, err := s.db.ExecContext(ctx, "UPDATE monitor SET "+statement+" WHERE singleton=1 AND stop=0 AND heartbeat>=?",
		s.now().Add(-10*time.Second).UnixMilli())
	if err != nil {
		return ErrStore
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		return errors.New("Radar monitor is not running")
	}
	return nil
}

// Serve holds an exclusive SQLite write reservation in a separate lock
// database. The OS releases it when the process exits, including crashes.
// The event database is the mailbox and never grants ownership by heartbeat.
func (s *Store) Serve(ctx context.Context, cfg config.Radar) error {
	lock, err := openDB(s.path+".lock", false)
	if err != nil {
		return err
	}
	defer lock.Close()
	held, err := lock.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("Radar monitor already owns the local event store or its lock is unavailable")
	}
	defer held.Rollback()
	id := rand.Text()
	_, err = s.db.ExecContext(ctx, `INSERT INTO monitor(singleton,instance,heartbeat,stop,paused,git,execution,unavailable,last_cycle)
 VALUES(1,?,?,0,0,?,?,0,'{}')
 ON CONFLICT(singleton) DO UPDATE SET instance=excluded.instance,heartbeat=excluded.heartbeat,stop=0,paused=0,
 git=excluded.git,execution=excluded.execution,unavailable=0,last_cycle='{}'`, id, s.now().UnixMilli(), cfg.GitCollector, cfg.ExecutionCollector)
	if err != nil {
		return ErrStore
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = s.db.ExecContext(cleanup, "DELETE FROM monitor WHERE instance=?", id)
	}()
	// Snapshot configured roots once. The collection handle revalidates the path every cycle.
	repos := Repositories(cfg)
	clock := time.NewTicker(heartbeatInterval)
	defer clock.Stop()
	var job context.CancelFunc
	var result <-chan cycleReport
	runningGit := false
	defer func() {
		if job != nil {
			job()
			<-result
		}
	}()
	var next time.Time
	unavailable := 0
	lastCycle := "{}"
	for {
		status, err := s.Health(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if status.Stopping {
			return nil
		}
		if (status.Paused || (runningGit && !status.Git)) && job != nil {
			job()
		}
		if result == nil && !status.Paused && !time.Now().Before(next) {
			runningGit = status.Git
			job, result = s.startCycle(ctx, repos, time.Duration(cfg.RetentionDays)*24*time.Hour, runningGit)
		}
		if _, err := s.db.ExecContext(ctx, "UPDATE monitor SET heartbeat=?, unavailable=?, last_cycle=? WHERE instance=?", s.now().UnixMilli(), unavailable, lastCycle, id); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return ErrStore
		}
		select {
		case <-ctx.Done():
			return nil
		case <-clock.C:
		case report := <-result:
			job()
			job, result = nil, nil
			next = time.Now().Add(cfg.Interval())
			if report.CompletedAt != nil {
				encoded, err := json.Marshal(report)
				if err != nil {
					return ErrStore
				}
				unavailable, lastCycle = len(report.Diagnostics), string(encoded)
			}
		}
	}
}

func (s *Store) startCycle(ctx context.Context, repos []Repository, retention time.Duration, collectGit bool) (context.CancelFunc, <-chan cycleReport) {
	scan, stop := context.WithCancel(ctx)
	done := make(chan cycleReport, 1)
	go func() {
		defer stop()
		report := cycleReport{Diagnostics: make([]CollectionDiagnostic, 0)}
		add := func(repo, stage, code string) {
			report.Diagnostics = append(report.Diagnostics, CollectionDiagnostic{
				RepositoryID: repo, Stage: stage, Code: code, Timestamp: s.now().UTC(),
			})
		}
		for _, repo := range repos {
			if scan.Err() != nil {
				break
			}
			check, cancel := context.WithTimeout(scan, 12*time.Second)
			if collectGit {
				if err := s.Collect(check, repo); err != nil {
					var issue collectionFailure
					if errors.As(err, &issue) {
						add(repo.ID, issue.stage, issue.code)
					} else {
						add(repo.ID, "collection", "collection_failed")
					}
				}
			}
			if check.Err() == nil && s.Correlate(check, repo.ID) != nil {
				add(repo.ID, "correlation", "correlation_failed")
			}
			cancel()
		}
		if scan.Err() == nil && s.prune(scan, retention) != nil {
			add("", "retention_cleanup", "retention_cleanup_failed")
		}
		if scan.Err() == nil {
			at := s.now().UTC()
			report.CompletedAt = &at
		}
		done <- report
	}()
	return stop, done
}

func (s *Store) ExecutionEnabled(ctx context.Context, configured bool) (bool, error) {
	h, err := s.Health(ctx)
	if err != nil {
		return false, err
	}
	if h.Running {
		return h.Execution && !h.Paused && !h.Stopping, nil
	}
	return configured, nil
}
