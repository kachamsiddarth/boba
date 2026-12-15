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

	"boba/internal/authproto"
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
	Service      string `json:"service"`
	Registration string `json:"registration"`
	Name         string `json:"name"`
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
	Pin                OperationPin
	RecipientPublic    [32]byte
	RetainUntil        int64
	CommitReceipt      string
}

func (PendingRefresh) Format(w fmt.State, _ rune) {
	_, _ = io.WriteString(w, "[refresh journal redacted]")
}

func (PendingRefresh) LogValue() slog.Value { return slog.StringValue("[refresh journal redacted]") }

func (PendingRefresh) MarshalJSON() ([]byte, error) { return nil, ErrInvalidProfile }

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
	Enrollment     *Enrollment
	Trust          *ManifestTrustState
	Acknowledged   *PendingRefresh
}

type Enrollment struct {
	authproto.EnrollmentGrant
	AppID  string
	KeyID  string
	Active bool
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
	var enrollmentFields []string
	if e := p.Enrollment; e != nil {
		enrollmentFields = []string{e.AppID, e.KeyID, e.Origin, e.ID, e.Receipt, e.ProtocolKey}
		size += 9
		for _, field := range enrollmentFields {
			size += 2 + len(field)
		}
	}
	var trustData, pinData string
	if p.Trust != nil {
		trustData = encodeMetadata(p.Trust)
		if trustData == "" {
			return nil, ErrInvalidProfile
		}
	}
	if p.Pending != nil && p.Pending.Pin != (OperationPin{}) {
		pinData = encodePin(p.Pending.Pin)
		if pinData == "" {
			return nil, ErrInvalidProfile
		}
	}
	version3 := trustData != "" || pinData != ""
	if version3 {
		size += 4 + len(trustData) + len(pinData)
	}
	if size > maxBlob {
		return nil, ErrInvalidProfile
	}
	data := make([]byte, 0, size)
	data = append(data, 'B', 'O', 'B', 'A', 1)
	if p.Enrollment != nil {
		data[4] = 2
	}
	if version3 {
		data[4] = 3
	}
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
	if e := p.Enrollment; e != nil {
		for _, field := range enrollmentFields {
			data = appendField(data, field)
		}
		data = binary.BigEndian.AppendUint64(data, uint64(e.Expires))
		if e.Active {
			data = append(data, 1)
		} else {
			data = append(data, 0)
		}
	}
	if version3 {
		data = appendField(data, trustData)
		data = appendField(data, pinData)
		if p.Pending != nil && p.Pending.RetainUntil != 0 {
			data = append(data, p.Pending.RecipientPublic[:]...)
			data = binary.BigEndian.AppendUint64(data, uint64(p.Pending.RetainUntil))
			data = appendField(data, p.Pending.CommitReceipt)
		}
		if p.Acknowledged != nil {
			archive := p.Acknowledged
			data = appendField(data, encodePin(archive.Pin))
			data = append(data, archive.RecipientPublic[:]...)
			data = binary.BigEndian.AppendUint64(data, uint64(archive.RetainUntil))
		}
	}
	if len(data) > maxBlob {
		clear(data)
		return nil, ErrInvalidProfile
	}
	return data, nil
}

func decodeProfile(data []byte) (Profile, error) {
	if len(data) < 5 || len(data) > maxBlob || !bytes.HasPrefix(data, []byte("BOBA")) || (data[4] != 1 && data[4] != 2 && data[4] != 3) {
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
	if data[4] >= 2 {
		e := Enrollment{AppID: r.field(), KeyID: r.field()}
		e.EnrollmentGrant = authproto.EnrollmentGrant{Origin: r.field(), ID: r.field(), Receipt: r.field(),
			ProtocolKey: r.field(), Expires: int64(r.number())}
		active := r.take(1)
		if len(active) != 1 || active[0] > 1 {
			return Profile{}, ErrCorrupt
		}
		e.Active = active[0] == 1
		p.Enrollment = &e
	}
	if data[4] == 3 {
		trust, pin := r.field(), r.field()
		if trust != "" {
			p.Trust = new(ManifestTrustState)
			if !decodeMetadata(trust, p.Trust) {
				return Profile{}, ErrCorrupt
			}
		}
		if pin != "" {
			if p.Pending == nil || !decodePin(pin, &p.Pending.Pin) {
				return Profile{}, ErrCorrupt
			}
			if len(r.data) != 0 {
				copy(p.Pending.RecipientPublic[:], r.take(32))
				p.Pending.RetainUntil = int64(r.number())
				p.Pending.CommitReceipt = r.field()
				if p.Pending.RetainUntil == 0 {
					return Profile{}, ErrCorrupt
				}
			}
		}
		if trust == "" && pin == "" {
			return Profile{}, ErrCorrupt
		}
		if len(r.data) != 0 {
			a := &PendingRefresh{Stage: RefreshAwaitingAcknowledgment}
			if !decodePin(r.field(), &a.Pin) {
				return Profile{}, ErrCorrupt
			}
			copy(a.RecipientPublic[:], r.take(32))
			a.RetainUntil = int64(r.number())
			a.OperationID, a.ExpectedGeneration = a.Pin.OperationID, a.Pin.Generation
			a.RecoveryKeyRef = a.Binding().target()
			p.Acknowledged = a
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
	if e := p.Enrollment; e != nil && (!e.Valid() || !authproto.ValidGitHubClientID(e.AppID) || !authproto.Valid(e.KeyID) ||
		!authproto.ValidGitHubAccount(p.AccountID, p.AccountLogin) || !authproto.Valid(p.ConnectionID) ||
		!authproto.ValidGitHubToken(p.AccessToken) || !authproto.ValidGitHubToken(p.RefreshToken) ||
		p.AccessToken == p.RefreshToken || (!e.Active && (p.Generation != 0 || p.Pending != nil))) {
		return false
	}
	if p.Trust != nil && !p.Trust.matches(p, p.Trust.Profile) {
		return false
	}
	if a := p.Acknowledged; a != nil {
		b := a.Binding()
		if _, err := b.canonical(); err != nil || p.Trust == nil || !a.Pin.valid(true) || !a.Pin.Trust.matches(p, p.Trust.Profile) ||
			a.Pin.Trust.Root != p.Trust.Root || a.Pin.Trust.Head.Version() > p.Trust.Head.Version() ||
			a.ExpectedGeneration >= p.Generation || a.OperationID != a.Pin.OperationID || a.RecoveryKeyRef != b.target() ||
			a.Stage != RefreshAwaitingAcknowledgment || !a.PreparedAt.IsZero() || a.CommitReceipt != "" ||
			(p.Pending != nil && p.Pending.RetainUntil == 0) {
			return false
		}
	}
	pending := p.Pending
	if pending == nil {
		return true
	}
	if !validText(pending.OperationID, 128) || !validText(pending.RecoveryKeyRef, 128) || !validTime(pending.PreparedAt) {
		return false
	}
	if pending.Pin != (OperationPin{}) && (p.Trust == nil || !pending.Pin.valid(pending.Pin.LeaseDigest != "") ||
		pending.Pin.Trust.Profile != p.Trust.Profile || pending.Pin.Trust.ConnectionID != p.ConnectionID ||
		pending.Pin.Trust.AccountID != p.AccountID || pending.Pin.Trust.Root != p.Trust.Root ||
		pending.Pin.Trust.ProtocolKeyID != p.Trust.ProtocolKeyID || pending.Pin.Trust.SigningKeyID != p.Trust.SigningKeyID ||
		pending.Pin.Trust.Head.Version() > p.Trust.Head.Version() ||
		(pending.Pin.Trust.Head.Version() == p.Trust.Head.Version() && pending.Pin.Trust.Head != p.Trust.Head) ||
		pending.Pin.OperationID != pending.OperationID || pending.Pin.Generation != pending.ExpectedGeneration) {
		return false
	}
	if pending.RetainUntil != 0 {
		if _, err := pending.Binding().canonical(); err != nil || pending.Pin == (OperationPin{}) ||
			pending.RecoveryKeyRef != pending.Binding().target() ||
			(pending.Stage != RefreshPrepared && pending.Pin.LeaseDigest == "") ||
			(pending.Stage == RefreshAwaitingAcknowledgment && !authproto.Valid(pending.CommitReceipt)) ||
			(pending.Stage != RefreshAwaitingAcknowledgment && pending.CommitReceipt != "") {
			return false
		}
	} else if pending.CommitReceipt != "" || pending.RecipientPublic != ([32]byte{}) ||
		(pending.Pin != (OperationPin{}) && pending.Pin.LeaseDigest == "") {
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
