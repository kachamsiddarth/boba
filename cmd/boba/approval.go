package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"boba/internal/permissions"
	"golang.org/x/term"
)

const approvalTimeout = 30 * time.Second

type terminalApproval struct {
	out      io.Writer
	timeout  time.Duration
	requests chan chan permissions.Outcome
	stopped  chan struct{}
	mu       sync.Mutex
	disabled bool
}

func approvalForTerminal(in io.Reader, out io.Writer) *terminalApproval {
	input, inputOK := in.(*os.File)
	output, outputOK := out.(*os.File)
	interactive := inputOK && outputOK && term.IsTerminal(int(input.Fd())) && term.IsTerminal(int(output.Fd()))
	return newTerminalApproval(in, out, interactive, approvalTimeout)
}

func newTerminalApproval(in io.Reader, out io.Writer, interactive bool, timeout time.Duration) *terminalApproval {
	handler := &terminalApproval{out: out, timeout: timeout, disabled: !interactive}
	if interactive {
		handler.requests = make(chan chan permissions.Outcome)
		handler.stopped = make(chan struct{})
		go handler.readInput(in)
	}
	return handler
}

func (h *terminalApproval) readInput(in io.Reader) {
	reader := bufio.NewReaderSize(in, 128)
	for {
		select {
		case <-h.stopped:
			return
		case reply := <-h.requests:
			line, err := reader.ReadSlice('\n')
			if err != nil || reader.Buffered() != 0 {
				reply <- permissions.Unavailable
				return
			}
			switch strings.ToLower(strings.TrimSpace(string(line))) {
			case "y", "yes":
				reply <- permissions.Approved
			default:
				reply <- permissions.Rejected
			}
		}
	}
}

func (h *terminalApproval) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.disable()
}

func (h *terminalApproval) disable() {
	if !h.disabled {
		h.disabled = true
		close(h.stopped)
	}
}

func (h *terminalApproval) RequestApproval(ctx context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
	return h.confirm(ctx, approvalPrompt(req))
}

func (h *terminalApproval) confirm(ctx context.Context, prompt string) (permissions.Outcome, error) {
	if !h.mu.TryLock() {
		return permissions.Unavailable, nil
	}
	defer h.mu.Unlock()
	if h.disabled || ctx.Err() != nil {
		return permissions.Unavailable, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	if _, err := io.WriteString(h.out, prompt); err != nil {
		h.disable()
		return permissions.Unavailable, err
	}
	reply := make(chan permissions.Outcome, 1)
	select {
	case h.requests <- reply:
	case <-ctx.Done():
		h.disable()
		return permissions.Unavailable, ctx.Err()
	}
	select {
	case outcome := <-reply:
		if ctx.Err() != nil {
			h.disable()
			return permissions.Unavailable, ctx.Err()
		}
		if outcome == permissions.Unavailable {
			h.disable()
		}
		return outcome, nil
	case <-ctx.Done():
		// Some consoles cannot interrupt a read. The worker can finish once,
		// but its abandoned response cannot be consumed by another operation.
		h.disable()
		return permissions.Unavailable, ctx.Err()
	}
}

func approvalPrompt(req permissions.ApprovalRequest) string {
	var out strings.Builder
	out.WriteString("\nBoba approval required\n")
	fmt.Fprintf(&out, "Tool: %s\nOperation: %s\n", strconv.QuoteToASCII(req.Tool), strconv.QuoteToASCII(req.Preview.Operation))
	for _, detail := range req.Preview.Details {
		fmt.Fprintf(&out, "%s: %s\n", strconv.QuoteToASCII(detail.Label), strconv.QuoteToASCII(detail.Value))
	}
	out.WriteString("Reason: Tool policy requires approval.\nApprove this operation? [y/N]: ")
	return out.String()
}
