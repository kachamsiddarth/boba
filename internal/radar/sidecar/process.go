package sidecar

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type outgoing struct {
	id   string
	data []byte
}

type process struct {
	cmd             *exec.Cmd
	in, out, stderr *os.File
	timeout         time.Duration
	send            chan outgoing
	done, reaped    chan struct{}
	mu              sync.Mutex
	next            uint64
	pending         map[string]chan response
	late            [2 * maxPending]string
	lateNext        int
	failure         error
	failedAt        time.Time
	stopping        bool
	exitOK          bool // Published by closing reaped.
}

func launch(command Command, timeout time.Duration, logger *slog.Logger) (*process, error) {
	var pipes [6]*os.File
	defer func() {
		for _, file := range pipes {
			if file != nil {
				_ = file.Close()
			}
		}
	}()
	for i := 0; i < len(pipes); i += 2 {
		var err error
		pipes[i], pipes[i+1], err = os.Pipe()
		if err != nil {
			return nil, errors.Join(ErrStartup, ErrLaunch, err)
		}
	}
	cmd := exec.Command(command.executable, command.args...)
	cmd.Dir = filepath.Dir(command.entry)
	cmd.Env = childEnvironment()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = pipes[0], pipes[3], pipes[5]
	if err := cmd.Start(); err != nil {
		return nil, errors.Join(ErrStartup, ErrLaunch, err)
	}
	p := &process{cmd: cmd, in: pipes[1], out: pipes[2], stderr: pipes[4], timeout: timeout,
		send: make(chan outgoing, 2*maxPending), done: make(chan struct{}), reaped: make(chan struct{}),
		pending: make(map[string]chan response)}
	pipes[1], pipes[2], pipes[4] = nil, nil, nil
	// The parent must close its copies of the child ends before readers start.
	for _, i := range []int{0, 3, 5} {
		_ = pipes[i].Close()
		pipes[i] = nil
	}
	var workers sync.WaitGroup
	workers.Go(p.read)
	workers.Go(p.write)
	workers.Go(func() {
		count, _ := io.Copy(io.Discard, p.stderr)
		_ = p.stderr.Close()
		if count > 0 && logger != nil {
			logger.Debug("Radar sidecar stderr received", "bytes", count)
		}
	})
	go func() {
		p.exitOK = cmd.Wait() == nil
		// Give the reader time to deliver the final response before closing pipes.
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-p.done:
		case <-timer.C:
			p.fail(ErrExited, false)
			_ = p.stderr.Close()
		}
		workers.Wait()
		close(p.reaped)
	}()
	return p, nil
}

func (p *process) fail(err error, kill bool) {
	p.mu.Lock()
	if p.failure == nil {
		p.failure, p.failedAt = err, time.Now()
		clear(p.pending)
		close(p.done)
	}
	p.mu.Unlock()
	if kill {
		_ = p.cmd.Process.Kill()
	}
	_ = p.in.Close()
	_ = p.out.Close()
	if kill {
		_ = p.stderr.Close()
	}
}

func (p *process) read() {
	s := bufio.NewScanner(p.out)
	s.Buffer(make([]byte, 4096), maxFrame+1)
	s.Split(splitFrame)
	for s.Scan() {
		reply, err := parseResponse(s.Bytes())
		if err != nil || !p.deliver(reply) {
			p.fail(ErrProtocol, true)
			return
		}
	}
	p.mu.Lock()
	stopping := p.stopping
	p.mu.Unlock()
	if s.Err() != nil {
		p.fail(ErrProtocol, true)
		return
	}
	p.fail(ErrExited, !stopping)
}

func (p *process) deliver(reply response) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if result, ok := p.pending[reply.ID]; ok {
		delete(p.pending, reply.ID)
		result <- reply
		return true
	}
	for i, id := range p.late {
		if id == reply.ID {
			p.late[i] = ""
			return true
		}
	}
	return false
}

func (p *process) write() {
	for {
		select {
		case <-p.done:
			return
		case frame := <-p.send:
			if frame.id != "" {
				p.mu.Lock()
				_, pending := p.pending[frame.id]
				p.mu.Unlock()
				if !pending {
					continue
				}
			}
			timer := time.AfterFunc(p.timeout, func() { p.fail(ErrExited, true) })
			_, err := p.in.Write(frame.data)
			timer.Stop()
			if err != nil {
				p.fail(ErrExited, true)
				return
			}
		}
	}
}

func (p *process) call(ctx context.Context, method string, params json.RawMessage, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	if p.failure != nil {
		err := p.failure
		p.mu.Unlock()
		return err
	}
	if p.stopping && method != shutdown {
		p.mu.Unlock()
		return ErrClosed
	}
	limit := maxPending
	if method != shutdown {
		limit--
	} // Reserve space so shutdown can drain active work.
	if len(p.pending) >= limit || p.next == ^uint64(0) {
		p.mu.Unlock()
		return ErrBusy
	}
	p.next++
	id := strconv.FormatUint(p.next, 10)
	reply := make(chan response, 1)
	p.pending[id] = reply
	select {
	case p.send <- outgoing{id, encodeRequest(id, method, params)}:
	default:
		delete(p.pending, id)
		p.mu.Unlock()
		return ErrBusy
	}
	p.mu.Unlock()
	decode := func(r response) error {
		if r.Error != nil {
			return &RemoteError{Code: r.Error.Code}
		}
		if result != nil {
			return strict(r.Result, result)
		}
		return nil
	}
	select {
	case r := <-reply:
		return decode(r)
	case <-p.done:
		select {
		case r := <-reply:
			return decode(r)
		default:
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.failure
	case <-ctx.Done():
		p.cancel(id)
		return ctx.Err()
	}
}

func (p *process) cancel(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.pending[id]; !ok {
		return
	}
	delete(p.pending, id)
	p.late[p.lateNext] = id
	p.lateNext = (p.lateNext + 1) % len(p.late)
	params, _ := json.Marshal(cancelParams{id})
	select {
	case p.send <- outgoing{data: encodeRequest("", "$/cancelRequest", params)}:
	default:
	}
}
