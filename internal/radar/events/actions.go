package events

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"boba/internal/config"
)

// Action serves the local CLI and TUI with the same bounded query contract.
func Action(ctx context.Context, cfg config.Radar, args []string) (string, error) {
	if !cfg.EventsEnabled {
		return "", errors.New("Radar event collection is disabled in configuration")
	}
	path, err := DefaultPath()
	if err != nil {
		return "", err
	}
	store, err := Open(ctx, path)
	if err != nil {
		return "", err
	}
	defer store.Close()
	return store.action(ctx, cfg, args)
}

func (s *Store) action(ctx context.Context, cfg config.Radar, args []string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("choose a Radar event command")
	}
	format := func(value any) (string, error) {
		b, err := json.MarshalIndent(value, "", "  ")
		return string(b), err
	}
	switch args[0] {
	case "repos":
		if len(args) != 1 {
			break
		}
		return format(Repositories(cfg))
	case "status", "health":
		if len(args) != 1 {
			break
		}
		h, err := s.Health(ctx)
		if err != nil {
			return "", err
		}
		return format(h)
	case "events":
		if len(args) > 3 {
			break
		}
		q := Query{Limit: 12}
		if len(args) > 1 && args[1] != "all" {
			if !validID(args[1]) {
				break
			}
			q.Repo = args[1]
		}
		if len(args) == 3 {
			before, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil || before < 1 {
				break
			}
			q.Before = before
		}
		page, err := s.Events(ctx, q)
		if err != nil {
			return "", err
		}
		return format(page)
	case "trace":
		if len(args) < 2 || len(args) > 3 {
			return "", errors.New("usage: radar trace <execution-id|latest> [after-id]")
		}
		var after int64
		if len(args) == 3 {
			var err error
			after, err = strconv.ParseInt(args[2], 10, 64)
			if err != nil || after < 1 {
				return "", errors.New("invalid trace cursor")
			}
		}
		page, err := s.Trace(ctx, args[1], after, 50)
		if err != nil {
			return "", err
		}
		return format(page)
	case "findings":
		if len(args) > 3 {
			break
		}
		state, after := "OPEN", ""
		if len(args) > 1 {
			state = strings.ToUpper(args[1])
			if state == "ALL" {
				state = ""
			}
		}
		if len(args) == 3 {
			if !validID(args[2]) {
				break
			}
			after = args[2]
		}
		list, err := s.Findings(ctx, "", state, after, 12)
		if err != nil {
			return "", err
		}
		return format(list)
	case "finding":
		if len(args) != 2 {
			break
		}
		f, err := s.Finding(ctx, args[1])
		if err != nil {
			return "", err
		}
		var evidence []Event
		for _, id := range f.Evidence.Events {
			if id < 1 || id == 1<<63-1 {
				return "", ErrStore
			}
			page, err := s.Events(ctx, Query{Before: id + 1, Limit: 1})
			if err != nil {
				return "", err
			}
			if len(page) == 1 && page[0].ID == id {
				evidence = append(evidence, page[0])
			}
		}
		return format(struct {
			Finding Finding
			Events  []Event
		}{f, evidence})
	case "resolve", "dismiss":
		if len(args) != 2 {
			break
		}
		state := "RESOLVED"
		if args[0] == "dismiss" {
			state = "DISMISSED"
		}
		if err := s.SetFinding(ctx, args[1], state); err != nil {
			return "", err
		}
		return "Finding " + strings.ToLower(state) + ".", nil
	case "stop", "pause", "resume", "git-on", "git-off", "execution-on", "execution-off":
		if len(args) != 1 {
			break
		}
		if err := s.Control(ctx, args[0]); err != nil {
			return "", err
		}
		return "Radar monitor control requested.", nil
	}
	return "", errors.New("invalid Radar event command or arguments")
}
