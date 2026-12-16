package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"boba/internal/authproto"
	"boba/internal/credentials"
	githubapi "github.com/google/go-github/v80/github"
	"github.com/zalando/go-keyring"
)

const deviceService = "Boba GitHub Device Flow v1"

var errDeviceVault = errors.New("GitHub OS credential store unavailable; use /github connect --session for temporary access")

type deviceGrant struct {
	Access       string    `json:"access,omitempty"`
	Refresh      string    `json:"refresh,omitempty"`
	AccessUntil  time.Time `json:"access_until"`
	RefreshUntil time.Time `json:"refresh_until"`
}

type deviceRecord struct {
	Version int    `json:"version"`
	Login   string `json:"login"`
	ID      string `json:"account_id"`
	deviceGrant
}

type deviceStore interface {
	Get(string) (string, error)
	Put(string, string) error
	Delete(string) error
	Lock(context.Context, string, func() error) error
}

type keyringStore struct{}

func (keyringStore) Get(key string) (string, error) {
	value, err := keyring.Get(deviceService, key)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", credentials.ErrNotFound
	}
	if err != nil {
		return "", errDeviceVault
	}
	return value, nil
}
func (keyringStore) Put(key, value string) error {
	if len(value) > 2560 || keyring.Set(deviceService, key, value) != nil {
		return errDeviceVault
	}
	return nil
}
func (keyringStore) Delete(key string) error {
	err := keyring.Delete(deviceService, key)
	if errors.Is(err, keyring.ErrNotFound) {
		return credentials.ErrNotFound
	}
	if err != nil {
		return errDeviceVault
	}
	return nil
}
func (keyringStore) Lock(ctx context.Context, key string, run func() error) error {
	return credentials.WithDeviceProfileLock(ctx, key, run)
}

type memoryDeviceStore struct {
	mu      sync.Mutex
	records map[string]string
}

func (m *memoryDeviceStore) Get(key string) (string, error) {
	value, ok := m.records[key]
	if !ok {
		return "", credentials.ErrNotFound
	}
	return value, nil
}
func (m *memoryDeviceStore) Put(key, value string) error { m.records[key] = value; return nil }
func (m *memoryDeviceStore) Delete(key string) error {
	if _, err := m.Get(key); err != nil {
		return err
	}
	delete(m.records, key)
	return nil
}
func (m *memoryDeviceStore) Lock(ctx context.Context, _ string, run func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return run()
}

// DeviceProfiles is a credential provider scoped to one GitHub App.
type DeviceProfiles struct {
	oauth     deviceOAuth
	transport http.RoundTripper
	durable   deviceStore
	session   *memoryDeviceStore
}

func NewDeviceProfiles(clientID string, apiTransport http.RoundTripper) *DeviceProfiles {
	return &DeviceProfiles{newDeviceOAuth(clientID, nil), apiTransport, keyringStore{}, &memoryDeviceStore{records: make(map[string]string)}}
}

func (p *DeviceProfiles) key(profile string) (string, error) {
	if !authproto.ValidGitHubClientID(p.oauth.clientID) {
		return "", errClientID
	}
	if !credentials.ValidProfileName(profile) {
		return "", credentials.ErrInvalidProfile
	}
	hash := sha256.Sum256([]byte(p.oauth.clientID + "\x00" + strings.ToLower(profile)))
	return hex.EncodeToString(hash[:]), nil
}

func readDevice(store deviceStore, key string) (deviceRecord, error) {
	var record deviceRecord
	data, err := store.Get(key)
	if err != nil {
		return record, err
	}
	if len(data) > 2560 || json.Unmarshal([]byte(data), &record) != nil || record.Version != 1 || !authproto.ValidGitHubAccount(record.ID, record.Login) ||
		!validDeviceToken(record.Access, "ghu_") || record.AccessUntil.IsZero() || !record.RefreshUntil.After(record.AccessUntil) ||
		(record.Refresh != "" && !validDeviceToken(record.Refresh, "ghr_")) {
		return deviceRecord{}, credentials.ErrCorrupt
	}
	return record, nil
}

func saveDevice(store deviceStore, key string, record deviceRecord) error {
	data, err := json.Marshal(record)
	defer clear(data)
	if err != nil {
		return errDeviceVault
	}
	if err = store.Put(key, string(data)); err != nil {
		current, readErr := readDevice(store, key)
		if readErr == nil && current == record {
			return nil
		}
		return err
	}
	return nil
}

// Connect displays only the user-facing code. The device code remains private.
func (p *DeviceProfiles) Connect(ctx context.Context, profile string, sessionOnly bool, show func(string, string)) (string, error) {
	key, err := p.key(profile)
	if err != nil {
		return "", err
	}
	store := p.durable
	if sessionOnly {
		if _, err := readDevice(p.durable, key); err == nil {
			return "", errors.New("this profile already has saved credentials; disconnect it or select a different profile")
		} else if !errors.Is(err, credentials.ErrNotFound) && !errors.Is(err, errDeviceVault) {
			return "", err
		}
		store = p.session
	} else {
		err := p.session.Lock(ctx, key, func() error { _, err := readDevice(p.session, key); return err })
		if err == nil {
			return "", errors.New("disconnect the temporary GitHub connection before saving this profile")
		}
		if !errors.Is(err, credentials.ErrNotFound) {
			return "", err
		}
	}
	var original deviceRecord
	var present bool
	if err := store.Lock(ctx, key, func() error {
		var readErr error
		original, readErr = readDevice(store, key)
		present = readErr == nil
		if errors.Is(readErr, credentials.ErrNotFound) {
			return nil
		}
		return readErr
	}); err != nil {
		return "", err
	}
	began := time.Now()
	code, err := p.oauth.start(ctx)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithDeadline(ctx, began.Add(time.Duration(code.Expires)*time.Second))
	defer cancel()
	if show != nil {
		show(code.Verification, code.UserCode)
	}
	grant, err := p.oauth.poll(ctx, code)
	if err != nil {
		return "", err
	}
	client := newClient(fixedToken(grant.Access), p.transport)
	defer client.http.CloseIdleConnections()
	var user githubapi.User
	if _, err := client.get(ctx, "/user", "", 0, &user); err != nil {
		return "", err
	}
	id := strconv.FormatInt(user.GetID(), 10)
	login := user.GetLogin()
	if !authproto.ValidGitHubAccount(id, login) {
		return "", errDeviceReply
	}
	err = store.Lock(ctx, key, func() error {
		previous, readErr := readDevice(store, key)
		if readErr == nil {
			if previous.ID != id {
				return credentials.ErrAccountMismatch
			}
			if !present || previous != original {
				return credentials.ErrUpdateAborted
			}
		} else if !errors.Is(readErr, credentials.ErrNotFound) {
			return readErr
		} else if present {
			return credentials.ErrUpdateAborted
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return saveDevice(store, key, deviceRecord{1, login, id, grant})
	})
	if err != nil {
		return "", err
	}
	return login, nil
}

func (p *DeviceProfiles) lookup(ctx context.Context, key string) (deviceStore, deviceRecord, error) {
	var record deviceRecord
	err := p.session.Lock(ctx, key, func() error { var err error; record, err = readDevice(p.session, key); return err })
	if !errors.Is(err, credentials.ErrNotFound) {
		return p.session, record, err
	}
	record, err = readDevice(p.durable, key)
	return p.durable, record, err
}

type DeviceStatus struct {
	Login, AccountID              string
	AccessUntil, RefreshUntil     time.Time
	RefreshAvailable, SessionOnly bool
}

func (p *DeviceProfiles) Status(ctx context.Context, profile string) (DeviceStatus, error) {
	key, err := p.key(profile)
	if err != nil {
		return DeviceStatus{}, err
	}
	store, record, err := p.lookup(ctx, key)
	if err != nil {
		return DeviceStatus{}, err
	}
	return DeviceStatus{record.Login, record.ID, record.AccessUntil, record.RefreshUntil, record.Refresh != "" && time.Now().Before(record.RefreshUntil), store == p.session}, nil
}

func (p *DeviceProfiles) Disconnect(ctx context.Context, profile string) error {
	key, err := p.key(profile)
	if err != nil {
		return err
	}
	if err := p.session.Lock(ctx, key, func() error { return p.session.Delete(key) }); !errors.Is(err, credentials.ErrNotFound) {
		return err
	}
	return p.durable.Lock(ctx, key, func() error { return p.durable.Delete(key) })
}

func (p *DeviceProfiles) Source(profile string) (TokenSource, error) {
	key, err := p.key(profile)
	if err != nil {
		return nil, err
	}
	store, record, err := p.lookup(context.Background(), key)
	if err != nil {
		return nil, err
	}
	return deviceSource{p, store, key, record.ID}, nil
}

type fixedToken string

func (t fixedToken) Token(context.Context) (string, error) { return string(t), nil }

type deviceSource struct {
	profiles *DeviceProfiles
	store    deviceStore
	key, id  string
}

func (s deviceSource) Token(ctx context.Context) (string, error) {
	var access string
	err := s.store.Lock(ctx, s.key, func() error {
		record, err := readDevice(s.store, s.key)
		if err != nil {
			return err
		}
		if record.ID != s.id {
			return credentials.ErrAccountMismatch
		}
		now := time.Now()
		if now.Before(record.AccessUntil) {
			access = record.Access
			return nil
		}
		if record.Refresh == "" || !now.Before(record.RefreshUntil) {
			return errReconnect
		}
		spent := record
		spent.Refresh = ""
		// Durably remove the rotating token before dispatch. A crash or ambiguous
		// upstream outcome then requires reconnect instead of a second attempt.
		if err := saveDevice(s.store, s.key, spent); err != nil {
			return err
		}
		grant, err := s.profiles.oauth.refresh(ctx, record.Refresh)
		if err != nil || grant.Refresh == record.Refresh || grant.Access == record.Access {
			return errReconnect
		}
		record.deviceGrant = grant
		if err := saveDevice(s.store, s.key, record); err != nil {
			return errReconnect
		}
		access = grant.Access
		return nil
	})
	return access, err
}
