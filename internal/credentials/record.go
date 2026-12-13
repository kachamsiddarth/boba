// Package credentials stores local authentication profiles and their signing keys.
package credentials

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const maxBlob = 2560 // CRED_MAX_CREDENTIAL_BLOB_SIZE

var (
	ErrInvalidProfile = errors.New("invalid credential profile")
	ErrCorrupt        = errors.New("invalid stored credential record")
	profilePart       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	registrationPart  = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,192}$`)
	keyPattern        = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// ProfileID separates service registrations and local profiles.
// Service and Name are case-insensitive. Registration is exact.
type ProfileID struct {
	Service      string
	Registration string
	Name         string
}

// ValidProfileName reports whether name is an explicit local profile name.
func ValidProfileName(name string) bool { return profilePart.MatchString(name) }

type KeyRef string

type RefreshStage uint8

const (
	RefreshPrepared RefreshStage = iota + 1
	RefreshDispatched
	RefreshAwaitingAcknowledgment
)

// PendingRefresh is recovery metadata only. Recovery key material belongs
// in its own protected resource.
type PendingRefresh struct {
	OperationID        string
	RecoveryKeyRef     string
	ExpectedGeneration uint64
	Stage              RefreshStage
	PreparedAt         time.Time
}

type Profile struct {
	AccountID      string
	AccountLogin   string
	ConnectionID   string
	Generation     uint64
	SigningKey     KeyRef
	AccessToken    string
	RefreshToken   string
	AccessExpires  time.Time
	RefreshExpires time.Time
	Pending        *PendingRefresh
}

// Profiles can only be serialized by the vault codec.
func (Profile) MarshalJSON() ([]byte, error) {
	return nil, errors.New("credential profiles cannot be serialized as JSON")
}
func (Profile) Format(w fmt.State, _ rune) { io.WriteString(w, "[credential profile redacted]") }
func (Profile) LogValue() slog.Value       { return slog.StringValue("[credential profile redacted]") }

func encodeProfile(p Profile) ([]byte, error) {
	if !validProfile(p) {
		return nil, ErrInvalidProfile
	}
	fields := []string{p.AccountID, p.AccountLogin, p.ConnectionID, string(p.SigningKey), p.AccessToken, p.RefreshToken}
	size := 5 + 8 + 2*12 + 1
	for _, field := range fields {
		size += 2 + len(field)
	}
	if p.Pending != nil {
		size += 2 + len(p.Pending.OperationID) + 2 + len(p.Pending.RecoveryKeyRef) + 8 + 12
	}
	if size > maxBlob {
		return nil, ErrInvalidProfile
	}
	data := make([]byte, 0, size)
	data = append(data, 'B', 'O', 'B', 'A', 1)
	for _, field := range fields {
		data = appendField(data, field)
	}
	data = binary.BigEndian.AppendUint64(data, p.Generation)
	data = appendTime(data, p.AccessExpires)
	data = appendTime(data, p.RefreshExpires)
	if pending := p.Pending; pending != nil {
		data = append(data, byte(pending.Stage))
		data = appendField(data, pending.OperationID)
		data = appendField(data, pending.RecoveryKeyRef)
		data = binary.BigEndian.AppendUint64(data, pending.ExpectedGeneration)
		data = appendTime(data, pending.PreparedAt)
	} else {
		data = append(data, 0)
	}
	return data, nil
}

func decodeProfile(data []byte) (Profile, error) {
	if len(data) > maxBlob || !bytes.HasPrefix(data, []byte{'B', 'O', 'B', 'A', 1}) {
		return Profile{}, ErrCorrupt
	}
	r := recordReader{data: data[5:]}
	p := Profile{
		AccountID: r.field(), AccountLogin: r.field(), ConnectionID: r.field(),
		SigningKey: KeyRef(r.field()), AccessToken: r.field(), RefreshToken: r.field(),
		Generation: r.number(), AccessExpires: r.timestamp(), RefreshExpires: r.timestamp(),
	}
	flag := r.take(1)
	if len(flag) == 1 && flag[0] != 0 {
		p.Pending = &PendingRefresh{
			Stage: RefreshStage(flag[0]), OperationID: r.field(), RecoveryKeyRef: r.field(),
			ExpectedGeneration: r.number(), PreparedAt: r.timestamp(),
		}
	}
	if r.invalid || len(r.data) != 0 || !validProfile(p) {
		return Profile{}, ErrCorrupt
	}
	return p, nil
}

func validProfile(p Profile) bool {
	if !validText(p.AccountID, 128) || !validText(p.AccountLogin, 128) ||
		!validText(p.ConnectionID, 128) || !keyPattern.MatchString(string(p.SigningKey)) ||
		!validToken(p.AccessToken) || !validToken(p.RefreshToken) || !validTime(p.AccessExpires) || !validTime(p.RefreshExpires) {
		return false
	}
	pending := p.Pending
	if pending == nil {
		return true
	}
	if !validText(pending.OperationID, 128) || !validText(pending.RecoveryKeyRef, 128) || !validTime(pending.PreparedAt) {
		return false
	}
	switch pending.Stage {
	case RefreshPrepared, RefreshDispatched:
		return p.Generation == pending.ExpectedGeneration
	case RefreshAwaitingAcknowledgment:
		return p.Generation > 0 && p.Generation-1 == pending.ExpectedGeneration
	default:
		return false
	}
}

func validText(value string, limit int) bool {
	return len(value) <= limit && strings.TrimSpace(value) != "" && utf8.ValidString(value) &&
		strings.IndexFunc(value, unicode.IsControl) < 0
}

func validToken(token string) bool {
	if len(token) == 0 || len(token) > 2048 {
		return false
	}
	for i := range len(token) {
		if token[i] < '!' || token[i] > '~' {
			return false
		}
	}
	return true
}

func validTime(t time.Time) bool { return t.Unix() > 0 && t.Year() <= 9999 }

func appendField(data []byte, field string) []byte {
	data = binary.BigEndian.AppendUint16(data, uint16(len(field)))
	return append(data, field...)
}

func appendTime(data []byte, t time.Time) []byte {
	data = binary.BigEndian.AppendUint64(data, uint64(t.Unix()))
	return binary.BigEndian.AppendUint32(data, uint32(t.Nanosecond()))
}

type recordReader struct {
	data    []byte
	invalid bool
}

func (r *recordReader) take(size int) []byte {
	if len(r.data) < size {
		r.invalid = true
		return nil
	}
	field := r.data[:size]
	r.data = r.data[size:]
	return field
}

func (r *recordReader) field() string {
	if size := r.take(2); size != nil {
		return string(r.take(int(binary.BigEndian.Uint16(size))))
	}
	return ""
}

func (r *recordReader) number() uint64 {
	if data := r.take(8); data != nil {
		return binary.BigEndian.Uint64(data)
	}
	return 0
}

func (r *recordReader) timestamp() time.Time {
	seconds := r.number()
	nanos := r.take(4)
	if nanos == nil || seconds > 253402300799 || binary.BigEndian.Uint32(nanos) >= 1e9 {
		r.invalid = true
		return time.Time{}
	}
	return time.Unix(int64(seconds), int64(binary.BigEndian.Uint32(nanos))).UTC()
}
