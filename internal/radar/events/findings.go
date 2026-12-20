package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type Evidence struct {
	Events   []int64  `json:"events"`
	Commits  []string `json:"commits,omitempty"`
	Path     string   `json:"path,omitempty"`
	Strength string   `json:"strength"`
	Reason   string   `json:"reason"`
}

type Finding struct {
	ID, Repo, Kind, State string
	At                    time.Time
	Evidence              Evidence
}

func (s *Store) Correlate(ctx context.Context, repo string) error {
	recent, err := s.Events(ctx, Query{Repo: repo, Limit: 100})
	if err != nil {
		return err
	}
	slices.Reverse(recent)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStore
	}
	defer tx.Rollback()
	insert := func(kind, key, state string, evidence Evidence) (string, error) {
		id := digest(repo + ":" + kind + ":" + key)
		data, err := json.Marshal(evidence)
		if err != nil {
			return "", ErrStore
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO findings(id,repo,at,kind,state,evidence)
 VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, id, repo, s.now().UnixMilli(), kind, state, string(data))
		return id, err
	}
	type associated struct{ failure, commit Event }
	byPath := make(map[string]associated)
	commits := make(map[string]Event)
	dependencies := make(map[string]Event)
	testFailures := make(map[string]associated)
	for _, event := range recent {
		if event.Branch == "" {
			continue
		}
		branchKey := event.Branch + "\x00" + event.Commit
		testKey := event.Branch + "\x00" + event.Data.Command
		switch event.Kind {
		case "GIT_COMMIT":
			commits[branchKey] = event
		case "DEPENDENCY_CHANGED":
			dependencies[event.Branch] = event
		case "TEST_PASSED":
			if strings.Contains(event.Data.Command, redacted) {
				continue
			}
			failed, ok := testFailures[testKey]
			commit, sameBranch := commits[branchKey]
			if !ok || !sameBranch || failed.commit.Commit == commit.Commit ||
				commit.ID <= failed.failure.ID || !within(failed.failure, event, 48*time.Hour) {
				continue
			}
			evidence := Evidence{Events: []int64{failed.commit.ID, failed.failure.ID, commit.ID, event.ID},
				Commits: []string{failed.commit.Commit, commit.Commit}, Strength: "association",
				Reason: "The same test command passed on a later observed commit on this branch."}
			if _, err := insert("TEST_RECOVERED", fmt.Sprint(failed.failure.ID), "RESOLVED", evidence); err != nil {
				return ErrStore
			}
			id := digest(repo + ":COMMIT_TEST_FAILURE:" + fmt.Sprint(failed.failure.ID))
			if _, err := tx.ExecContext(ctx, `UPDATE findings SET state='RESOLVED' WHERE id=? AND state='OPEN'`, id); err != nil {
				return ErrStore
			}
			delete(testFailures, testKey)
		case "TEST_FAILED", "BUILD_FAILED":
			if event.Data.ExitCode == nil || *event.Data.ExitCode <= 0 || event.Commit == "" {
				continue
			}
			dep, ok := dependencies[event.Branch]
			if ok && dep.Commit != "" && within(dep, event, 30*time.Minute) {
				_, err := insert("DEPENDENCY_FAILURE", fmt.Sprint(event.ID), "OPEN", Evidence{
					Events: []int64{dep.ID, event.ID}, Commits: []string{dep.Commit, event.Commit}, Strength: "temporal",
					Reason: "A dependency change was observed on the same branch before this command failed."})
				if err != nil {
					return ErrStore
				}
			}
			commit, ok := commits[branchKey]
			if event.Kind != "TEST_FAILED" || strings.Contains(event.Data.Command, redacted) || !ok || !within(commit, event, 24*time.Hour) {
				continue
			}
			testFailures[testKey] = associated{event, commit}
			_, err := insert("COMMIT_TEST_FAILURE", fmt.Sprint(event.ID), "OPEN", Evidence{
				Events: []int64{commit.ID, event.ID}, Commits: []string{commit.Commit}, Strength: "association",
				Reason: "The failing test command reported the HEAD of this observed commit on the same branch."})
			if err != nil {
				return ErrStore
			}
			for _, path := range commit.Data.Paths {
				key := testKey + "\x00" + path
				prior, ok := byPath[key]
				if ok && prior.failure.Data.Operation != event.Data.Operation && within(prior.failure, event, 48*time.Hour) {
					kind := "REPEATED_FILE_FAILURE"
					if prior.commit.Commit != commit.Commit {
						kind = "REPEATED_FILE_MODIFICATION_FAILURE"
					}
					_, err := insert(kind, fmt.Sprintf("%d:%d:%s", prior.failure.ID, event.ID, path), "OPEN", Evidence{
						Events:  []int64{prior.commit.ID, prior.failure.ID, commit.ID, event.ID},
						Commits: []string{prior.commit.Commit, commit.Commit}, Path: path, Strength: "association",
						Reason: "Separate test runs failed on commits that included this file. The file is associated with the failures."})
					if err != nil {
						return ErrStore
					}
				}
				byPath[key] = associated{event, commit}
			}
		}
	}
	if tx.Commit() != nil {
		return ErrStore
	}
	return nil
}

func within(earlier, later Event, window time.Duration) bool {
	delta := later.At.Sub(earlier.At)
	return earlier.ID < later.ID && delta >= 0 && delta <= window
}

func (s *Store) Findings(ctx context.Context, repo, state, after string, limit int) ([]Finding, error) {
	if limit <= 0 || limit > 100 || state != "" && state != "OPEN" && state != "RESOLVED" && state != "DISMISSED" {
		return nil, errors.New("invalid Radar finding page")
	}
	return s.findings(ctx, `(?='' OR repo=?) AND (?='' OR state=?) AND (?='' OR id>?) ORDER BY id LIMIT ?`,
		repo, repo, state, state, after, after, limit)
}

func (s *Store) Finding(ctx context.Context, id string) (Finding, error) {
	if !validID(id) {
		return Finding{}, errors.New("use a complete Radar finding ID")
	}
	rows, err := s.findings(ctx, "id=?", id)
	if err != nil {
		return Finding{}, err
	}
	if len(rows) != 1 {
		return Finding{}, errors.New("Radar finding not found")
	}
	return rows[0], nil
}

func (s *Store) findings(ctx context.Context, where string, args ...any) ([]Finding, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,repo,at,kind,state,evidence FROM findings WHERE "+where, args...)
	if err != nil {
		return nil, ErrStore
	}
	defer rows.Close()
	result := make([]Finding, 0)
	for rows.Next() {
		var f Finding
		var at int64
		var evidence []byte
		if rows.Scan(&f.ID, &f.Repo, &at, &f.Kind, &f.State, &evidence) != nil || len(evidence) > maxMetadata ||
			json.Unmarshal(evidence, &f.Evidence) != nil {
			return nil, ErrStore
		}
		f.At = time.UnixMilli(at).UTC()
		result = append(result, f)
	}
	if rows.Err() != nil {
		return nil, ErrStore
	}
	return result, nil
}

func validID(id string) bool { return len(id) == 64 && strings.Trim(id, "0123456789abcdef") == "" }

func (s *Store) SetFinding(ctx context.Context, id, state string) error {
	if !validID(id) || state != "RESOLVED" && state != "DISMISSED" {
		return errors.New("invalid Radar finding update")
	}
	result, err := s.db.ExecContext(ctx, "UPDATE findings SET state=? WHERE id=? AND state='OPEN'", state, id)
	if err != nil {
		return ErrStore
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.New("Radar finding is unavailable or already closed")
	}
	return nil
}
