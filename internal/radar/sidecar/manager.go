package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
)

type RestartPolicy struct {
	MaxRestarts        int
	Backoff, StableFor time.Duration
}

type Config struct {
	Command                                         Command
	StartupTimeout, RequestTimeout, ShutdownTimeout time.Duration
	Restart                                         RestartPolicy
	Logger                                          *slog.Logger
}

// Manager owns one child at a time. Restart is demand-driven: a later request
// may start a replacement, while interrupted calls always return an error.
type Manager struct {
	gate             chan struct{}
	lifetime         context.Context
	stop             context.CancelFunc
	cfg              Config
	child            *process
	attempted        bool
	restarts         int
	readyAt, retryAt time.Time
	shutdownErr      error
	shutdownOnce     sync.Once
	shutdownDone     chan struct{}
}

func New(cfg Config) (*Manager, error) {
	if cfg.Command.executable == "" || cfg.Command.entry == "" {
		return nil, ErrStartup
	}
	for _, duration := range []*time.Duration{&cfg.StartupTimeout, &cfg.RequestTimeout, &cfg.ShutdownTimeout} {
		if *duration == 0 {
			*duration = 5 * time.Second
		}
		if *duration < 0 {
			return nil, errors.New("invalid Radar sidecar timeout")
		}
	}
	if cfg.Restart.MaxRestarts < 0 || cfg.Restart.Backoff < 0 || cfg.Restart.StableFor < 0 {
		return nil, errors.New("invalid Radar sidecar restart policy")
	}
	if cfg.Restart.Backoff == 0 {
		cfg.Restart.Backoff = time.Second
	}
	if cfg.Restart.StableFor == 0 {
		cfg.Restart.StableFor = 30 * time.Second
	}
	lifetime, stop := context.WithCancel(context.Background())
	return &Manager{gate: make(chan struct{}, 1), lifetime: lifetime, stop: stop,
		shutdownDone: make(chan struct{}), cfg: cfg}, nil
}

func (m *Manager) lock(ctx context.Context) error {
	select {
	case m.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) unlock() { <-m.gate }

func (m *Manager) Start(ctx context.Context) error { _, err := m.ready(ctx); return err }

func (m *Manager) ready(ctx context.Context) (*process, error) {
	if m.lifetime.Err() != nil {
		return nil, ErrClosed
	}
	ctx, cancelWait := context.WithCancel(ctx)
	stopWait := context.AfterFunc(m.lifetime, cancelWait)
	defer cancelWait()
	defer stopWait()
	if err := m.lock(ctx); err != nil {
		return nil, err
	}
	defer m.unlock()
	if m.lifetime.Err() != nil {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p := m.child; p != nil {
		select {
		case <-p.done:
			if err := wait(ctx, p.reaped); err != nil {
				return nil, err
			}
			if p.failedAt.Sub(m.readyAt) >= m.cfg.Restart.StableFor {
				m.restarts = 0
			}
			m.retryAt = p.failedAt.Add(m.cfg.Restart.Backoff)
			m.child = nil
		default:
			return p, nil
		}
	}
	if m.attempted {
		if m.restarts >= m.cfg.Restart.MaxRestarts {
			return nil, ErrRestartLimit
		}
		timer := time.NewTimer(time.Until(m.retryAt))
		defer timer.Stop()
		if err := wait(ctx, timer.C); err != nil {
			return nil, err
		}
		m.restarts++
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.attempted = true
	startup, cancel := context.WithTimeout(ctx, m.cfg.StartupTimeout)
	defer cancel()
	p, err := launch(m.cfg.Command, m.cfg.RequestTimeout, m.cfg.Logger)
	if err != nil {
		m.retryAt = time.Now().Add(m.cfg.Restart.Backoff)
		return nil, err
	}
	var result handshakeResult
	err = p.call(startup, handshake, emptyParams, &result)
	if err == nil && (result.Version != version || !validCapabilities(result.Methods, m.cfg.Command.knowledge)) {
		err = ErrProtocol
	}
	if err != nil {
		p.fail(err, true)
		cleanup, cancel := context.WithTimeout(context.Background(), m.cfg.ShutdownTimeout)
		defer cancel()
		if wait(cleanup, p.reaped) != nil {
			// Retain ownership so subsequent calls cannot start an overlapping child.
			m.child = p
			m.readyAt = time.Now()
		}
		m.retryAt = time.Now().Add(m.cfg.Restart.Backoff)
		return nil, errors.Join(ErrStartup, ErrHandshake, err)
	}
	m.child, m.readyAt = p, time.Now()
	return p, nil
}

func validCapabilities(methods []string, knowledge bool) bool {
	expected := []string{handshake, health, ping, shutdown, delay}
	if knowledge {
		expected = append(expected, knowledgeMethods[:]...)
	}
	return len(methods) == len(expected) && slices.Equal(slices.Sorted(slices.Values(methods)), slices.Sorted(slices.Values(expected)))
}

var emptyParams = json.RawMessage("{}")

func (m *Manager) Health(ctx context.Context) error {
	var result healthResult
	return m.Request(ctx, health, nil, &result)
}
func (m *Manager) Ping(ctx context.Context) error {
	var result pingResult
	return m.Request(ctx, ping, nil, &result)
}

// Request accepts only the public Phase 1 methods and typed parameters.
// Phase 1 never marshals caller-supplied strings, file paths or credentials.
func (m *Manager) Request(ctx context.Context, method string, params, result any) error {
	body := emptyParams
	switch method {
	case ping, health:
		if params != nil {
			return ErrMethod
		}
	case delay:
		value, ok := params.(DelayParams)
		if !ok || value.Milliseconds < 0 || value.Milliseconds > 5000 {
			return ErrMethod
		}
		body, _ = json.Marshal(value)
	default:
		return ErrMethod
	}
	p, err := m.ready(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, m.cfg.RequestTimeout)
	defer cancel()
	var raw json.RawMessage
	if err := p.call(ctx, method, body, &raw); err != nil {
		return err
	}
	if !validResult(method, raw) {
		p.fail(ErrProtocol, true)
		return ErrProtocol
	}
	if result != nil {
		return strict(raw, result)
	}
	return nil
}

func validResult(method string, raw json.RawMessage) bool {
	switch method {
	case health:
		var result healthResult
		return strict(raw, &result) == nil && result.Status == "ok"
	case ping:
		var result pingResult
		return strict(raw, &result) == nil && result.Message == "pong"
	case delay:
		var result DelayResult
		return strict(raw, &result) == nil && result.Elapsed
	}
	return false
}

func (m *Manager) Shutdown(ctx context.Context) error {
	m.shutdownOnce.Do(func() {
		// Wake any in-flight start or restart backoff before taking ownership.
		m.stop()
		go func() {
			defer close(m.shutdownDone)
			m.shutdownErr = m.shutdown()
		}()
	})
	if err := wait(ctx, m.shutdownDone); err != nil {
		return err
	}
	return m.shutdownErr
}

func (m *Manager) shutdown() error {
	_ = m.lock(context.Background())
	defer m.unlock()
	if m.child == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.ShutdownTimeout)
	defer cancel()
	p := m.child
	var shutdownErr error
	select {
	case <-p.done:
	default:
		p.mu.Lock()
		p.stopping = true
		p.mu.Unlock()
		var result shutdownResult
		shutdownErr = p.call(ctx, shutdown, emptyParams, &result)
		if shutdownErr == nil && !result.Stopped {
			shutdownErr = ErrProtocol
		}
	}
	if shutdownErr == nil {
		shutdownErr = wait(ctx, p.reaped)
		if shutdownErr == nil && !p.exitOK {
			// A previously crashed child is already cleaned up.
			p.mu.Lock()
			if p.stopping {
				shutdownErr = ErrExited
			}
			p.mu.Unlock()
		}
	}
	if shutdownErr != nil {
		p.fail(shutdownErr, true)
		cleanup, cancel := context.WithTimeout(context.Background(), m.cfg.ShutdownTimeout)
		defer cancel()
		shutdownErr = errors.Join(shutdownErr, wait(cleanup, p.reaped))
	}
	return shutdownErr
}

func wait[T any](ctx context.Context, done <-chan T) error {
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
