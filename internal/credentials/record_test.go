package credentials

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"boba/internal/authproto"
)

func sampleProfile() Profile {
	return Profile{
		AccountID: "123", AccountLogin: "octocat", ConnectionID: "connection-1", Generation: 4,
		SigningKey:  "0123456789abcdef0123456789abcdef",
		AccessToken: "fixture-access-secret", RefreshToken: "fixture-refresh-secret",
		AccessExpires: time.Unix(2_000_000_000, 123).UTC(), RefreshExpires: time.Unix(2_100_000_000, 456).UTC(),
	}
}

func TestCredentialRecord(t *testing.T) {
	for _, stage := range []RefreshStage{0, RefreshPrepared, RefreshDispatched, RefreshAwaitingAcknowledgment} {
		p := sampleProfile()
		if stage != 0 {
			p.Pending = &PendingRefresh{
				OperationID: "operation-1", RecoveryKeyRef: "recovery-key-1",
				Stage: stage, PreparedAt: time.Unix(1_900_000_000, 42).UTC(), ExpectedGeneration: p.Generation,
			}
			if stage == RefreshAwaitingAcknowledgment {
				p.Generation++
			}
		}
		blob, err := encodeProfile(p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeProfile(blob)
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Fatal("credential record did not round trip")
		}
		for size := range len(blob) {
			if _, err := decodeProfile(blob[:size]); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("truncated record accepted at length %d", size)
			}
		}
		for _, malformed := range [][]byte{append(append([]byte(nil), blob...), 1), make([]byte, maxBlob+1)} {
			if _, err := decodeProfile(malformed); !errors.Is(err, ErrCorrupt) {
				t.Fatal("malformed record was accepted")
			}
		}
		blob[4]++
		if _, err := decodeProfile(blob); !errors.Is(err, ErrCorrupt) {
			t.Fatal("unknown record version was accepted")
		}
	}
}

func TestEnrollmentCredentialRecord(t *testing.T) {
	p := sampleProfile()
	p.ConnectionID, p.Generation = authproto.Random(), 0
	p.Enrollment = &Enrollment{AppID: "fixture-app", KeyID: authproto.Random(), EnrollmentGrant: authproto.EnrollmentGrant{
		Origin: "https://broker.example", ID: authproto.Random(), Receipt: authproto.Random(), Expires: 2_000_000_000,
		ProtocolKey: authproto.Random()}}
	for _, active := range []bool{false, true} {
		p.Enrollment.Active = active
		blob, err := encodeProfile(p)
		if err != nil || blob[4] != 2 {
			t.Fatalf("enrollment codec did not write v2: %v", err)
		}
		got, err := decodeProfile(blob)
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Fatal("enrollment record did not round trip")
		}
		for size := range len(blob) {
			if _, err := decodeProfile(blob[:size]); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("accepted truncated v2 at length %d", size)
			}
		}
		blob[len(blob)-1] = 2
		if _, err := decodeProfile(blob); !errors.Is(err, ErrCorrupt) {
			t.Fatal("accepted invalid activation flag")
		}
	}
	var log bytes.Buffer
	slog.New(slog.NewJSONHandler(&log, nil)).Info("record", "profile", p, "grant", p.Enrollment.EnrollmentGrant)
	if strings.Contains(log.String(), p.Enrollment.Receipt) || strings.Contains(log.String(), p.AccessToken) {
		t.Fatal("credential material was logged")
	}
	p.Enrollment.Active = false
	p.Generation = 1
	if _, err := encodeProfile(p); !errors.Is(err, ErrInvalidProfile) {
		t.Fatal("accepted pending enrollment outside generation zero")
	}
	p.Generation = 0
	p.Enrollment.Receipt = ""
	if _, err := encodeProfile(p); !errors.Is(err, ErrInvalidProfile) {
		t.Fatal("accepted a missing activation receipt")
	}
}

func TestCredentialValidationAndRedaction(t *testing.T) {
	for _, change := range []func(*Profile){
		func(p *Profile) { p.AccountID = "" },
		func(p *Profile) { p.SigningKey = "bad-key" },
		func(p *Profile) { p.AccessToken += "\r\n" },
		func(p *Profile) { p.RefreshToken = "" },
		func(p *Profile) { p.AccessExpires = time.Time{} },
		func(p *Profile) {
			p.AccessToken = strings.Repeat("a", 1800)
			p.RefreshToken = strings.Repeat("b", 1800)
		},
		func(p *Profile) {
			p.Pending = &PendingRefresh{OperationID: "op", RecoveryKeyRef: "key", Stage: RefreshDispatched, ExpectedGeneration: 99, PreparedAt: p.AccessExpires}
		},
	} {
		p := sampleProfile()
		change(&p)
		if _, err := encodeProfile(p); !errors.Is(err, ErrInvalidProfile) {
			t.Fatalf("invalid or oversized profile accepted: %v", err)
		}
	}
	p := sampleProfile()
	var log bytes.Buffer
	slog.New(slog.NewJSONHandler(&log, nil)).Info("test", "profile", p, "pointer", &p)
	formatted := fmt.Sprintf("%v %+v %#v %s", p, p, &p, p)
	if _, err := json.Marshal(p); err == nil {
		t.Fatal("profile allowed JSON serialization")
	}
	for _, output := range []string{log.String(), formatted} {
		if !strings.Contains(output, "redacted") || strings.Contains(output, p.AccessToken) || strings.Contains(output, p.RefreshToken) {
			t.Fatal("credential formatting exposed profile data")
		}
	}
}
