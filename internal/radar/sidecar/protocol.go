// Package sidecar manages Radar's local stdio protocol.
package sidecar

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"unicode/utf8"
)

const (
	version    = 1
	maxFrame   = 16 * 1024
	maxPending = 32
	handshake  = "system.handshake"
	health     = "system.health"
	ping       = "system.ping"
	shutdown   = "system.shutdown"
	delay      = "diagnostic.delay"
)

var (
	ErrProtocol     = errors.New("invalid Radar sidecar protocol stream")
	ErrExited       = errors.New("Radar sidecar process exited")
	ErrClosed       = errors.New("Radar sidecar manager is shut down")
	ErrBusy         = errors.New("too many pending Radar sidecar requests")
	ErrRestartLimit = errors.New("Radar sidecar restart limit reached")
	ErrStartup      = errors.New("Radar sidecar could not start")
	ErrLaunch       = errors.New("Radar child process launch failed")
	ErrHandshake    = errors.New("Radar sidecar handshake failed")
	ErrMethod       = errors.New("unsupported Radar sidecar request method")
	idPattern       = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
)

// RemoteError exposes the peer's error code only. Untrusted text never
// becomes a caller-facing message.
type RemoteError struct{ Code int }

func (e *RemoteError) Error() string {
	if message, ok := knowledgeErrors[e.Code]; ok {
		return message
	}
	return fmt.Sprintf("Radar sidecar rejected request (code %d)", e.Code)
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	Version int             `json:"protocolVersion"`
	ID      string          `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}
type response struct {
	JSONRPC string          `json:"jsonrpc"`
	Version int             `json:"protocolVersion"`
	ID      string          `json:"id"`
	Success *bool           `json:"success"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}
type handshakeResult struct {
	Version int      `json:"protocolVersion"`
	Methods []string `json:"methods"`
}
type healthResult struct {
	Status string `json:"status"`
}
type pingResult struct {
	Message string `json:"message"`
}
type shutdownResult struct {
	Stopped bool `json:"stopped"`
}
type DelayParams struct {
	Milliseconds int `json:"milliseconds"`
}
type DelayResult struct {
	Elapsed bool `json:"elapsed"`
}
type cancelParams struct {
	ID string `json:"id"`
}

func encodeRequest(id, method string, params json.RawMessage) []byte {
	// Every field was constructed from a validated ID, fixed method and typed params.
	data, _ := json.Marshal(request{"2.0", version, id, method, params})
	return append(data, '\n')
}

func strict(data []byte, dst any) error {
	if !utf8.Valid(data) {
		return ErrProtocol
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		return ErrProtocol
	}
	return nil
}

func parseResponse(data []byte) (response, error) {
	var reply response
	err := strict(data, &reply)
	if err != nil || reply.JSONRPC != "2.0" || reply.Version != version ||
		!idPattern.MatchString(reply.ID) || reply.Success == nil {
		return response{}, ErrProtocol
	}
	if *reply.Success {
		if reply.Error != nil || len(reply.Result) == 0 || reply.Result[0] != '{' {
			return response{}, ErrProtocol
		}
	} else if reply.Error == nil || reply.Error.Code >= 0 || reply.Error.Code < -32999 ||
		len(reply.Error.Message) == 0 || len(reply.Error.Message) > 240 || len(reply.Result) != 0 {
		return response{}, ErrProtocol
	}
	return reply, nil
}

func splitFrame(data []byte, eof bool) (int, []byte, error) {
	if at := bytes.IndexByte(data, '\n'); at >= 0 {
		if at > maxFrame {
			return 0, nil, ErrProtocol
		}
		return at + 1, data[:at], nil
	}
	if len(data) > maxFrame || eof && len(data) > 0 {
		return 0, nil, ErrProtocol
	}
	return 0, nil, nil
}
