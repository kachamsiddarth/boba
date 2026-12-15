package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"boba/internal/authbroker"
	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

type localRefreshConfig struct {
	database, authority        string
	create                     bool
	origin, clientID           string
	rootPublic                 string
	rootEpoch                  string
	rootNotBefore              int64
	manifestFile               string
	manifestSignatureFile      string
	senderKeyFile, senderKeyID string
}

func configureLocalRefresh(ctx context.Context, broker *authbroker.Broker, config localRefreshConfig, fake bool, getenv func(string) string) (*refreshstore.Local, error) {
	if config.database == "" && config.authority == "" && !config.create {
		if config.hasManifestConfig() || config.senderKeyFile != "" || config.senderKeyID != "" {
			return nil, errors.New("development manifest trust requires a refresh store")
		}
		return nil, nil
	}
	if config.database == "" || config.authority == "" || fake {
		return nil, errors.New("development enrollment requires both store paths and the GitHub issuer")
	}
	bootstrap, err := loadDevelopmentManifest(config)
	if err != nil {
		return nil, err
	}
	var sender recovery.PrivateKey
	if config.senderKeyFile != "" || config.senderKeyID != "" {
		if config.senderKeyFile == "" || !authproto.Valid(config.senderKeyID) {
			return nil, errors.New("provide both a development refresh sender key file and sender key ID")
		}
		sender, err = readDevelopmentSenderKey(config.senderKeyFile)
		if err != nil {
			return nil, err
		}
	}
	seed, err := localSecret(getenv("BOBA_AUTH_PROTOCOL_SEED"))
	defer clear(seed[:])
	if err != nil {
		return nil, errors.New("provide a valid BOBA_AUTH_PROTOCOL_SEED")
	}
	fingerprint, err := localSecret(getenv("BOBA_AUTH_REFRESH_FINGERPRINT_KEY"))
	defer clear(fingerprint[:])
	if err != nil || fingerprint == seed {
		return nil, errors.New("provide a distinct valid BOBA_AUTH_REFRESH_FINGERPRINT_KEY")
	}
	open := refreshstore.OpenLocal
	if config.create {
		open = refreshstore.CreateLocal
	}
	store, err := open(ctx, config.database, config.authority)
	if err != nil {
		return nil, errors.New("could not open the development refresh store and independent restore authority")
	}
	signer := ed25519.NewKeyFromSeed(seed[:])
	defer clear(signer)
	if err := broker.EnableRefreshWithManifestHTTP(store, signer, fingerprint, bootstrap); err != nil {
		_ = store.Close()
		return nil, errors.New("could not enable development enrollment, manifest, and refresh routes")
	}
	if config.senderKeyFile != "" {
		if err := broker.EnableGitHubRefresh(ctx, config.senderKeyID, sender); err != nil {
			_ = store.Close()
			return nil, err
		}
	}
	return store, nil
}

var errDevelopmentSenderKey = errors.New("provide a private regular X25519 key file at an absolute path outside the repository")

func readDevelopmentSenderKey(path string) (recovery.PrivateKey, error) {
	var empty recovery.PrivateKey
	if !filepath.IsAbs(path) || insideSourceTree(path) {
		return empty, errDevelopmentSenderKey
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(resolved) || insideSourceTree(resolved) {
		return empty, errDevelopmentSenderKey
	}
	info, err := os.Stat(resolved)
	const encodedLength = 43
	if err != nil || !info.Mode().IsRegular() || info.Size() != encodedLength ||
		(runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return empty, errDevelopmentSenderKey
	}
	data, err := readLimitedLocal(resolved, encodedLength)
	defer clear(data)
	if err != nil || len(data) != encodedLength {
		return empty, errDevelopmentSenderKey
	}
	var raw [32]byte
	defer clear(raw[:])
	n, err := base64.RawURLEncoding.Strict().Decode(raw[:], data)
	if err != nil || n != len(raw) {
		return empty, errDevelopmentSenderKey
	}
	key, err := recovery.ImportPrivateKey(raw[:])
	if err != nil {
		return empty, errDevelopmentSenderKey
	}
	return key, nil
}

func insideSourceTree(path string) bool {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		for _, marker := range []string{".git", "go.mod"} {
			if _, err := os.Lstat(filepath.Join(dir, marker)); !os.IsNotExist(err) {
				return true
			}
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}

func (c localRefreshConfig) hasManifestConfig() bool {
	return c.rootPublic != "" || c.rootEpoch != "" || c.rootNotBefore != 0 || c.manifestFile != "" || c.manifestSignatureFile != ""
}

func loadDevelopmentManifest(config localRefreshConfig) (authbroker.ManifestBootstrap, error) {
	var empty authbroker.ManifestBootstrap
	if config.origin == "" || config.clientID == "" || config.rootPublic == "" || config.rootEpoch == "" ||
		config.rootNotBefore <= 0 || config.manifestFile == "" || config.manifestSignatureFile == "" {
		return empty, errors.New("development refresh requires manifest root, epoch, not-before time, manifest, and signature configuration")
	}
	epoch, err := strconv.ParseUint(config.rootEpoch, 10, 64)
	if err != nil || epoch == 0 || strconv.FormatUint(epoch, 10) != config.rootEpoch {
		return empty, errors.New("development manifest root epoch is invalid")
	}
	root, err := base64.RawURLEncoding.Strict().DecodeString(config.rootPublic)
	if err != nil || len(root) != ed25519.PublicKeySize || bytes.Equal(root, make([]byte, ed25519.PublicKeySize)) {
		clear(root)
		return empty, errors.New("development manifest root public key is invalid")
	}
	defer clear(root)
	body, err := readLimitedLocal(config.manifestFile, authproto.ManifestMaxBytes)
	if err != nil {
		return empty, errors.New("could not read the bounded development sender manifest")
	}
	defer clear(body)
	signatureText, err := readLimitedLocal(config.manifestSignatureFile, 128)
	if err != nil {
		return empty, errors.New("could not read the development manifest signature")
	}
	defer clear(signatureText)
	signature, err := base64.RawURLEncoding.Strict().DecodeString(string(signatureText))
	if err != nil || len(signature) != ed25519.SignatureSize {
		clear(signature)
		return empty, errors.New("development manifest signature is invalid")
	}
	defer clear(signature)
	var manifest recovery.Manifest
	if json.Unmarshal(body, &manifest) != nil {
		return empty, errors.New("development sender manifest is invalid")
	}
	canonical, err := manifest.Canonical()
	if err != nil || !bytes.Equal(canonical, body) || manifest.ClientID != config.clientID || manifest.Origin != config.origin ||
		!ed25519.Verify(ed25519.PublicKey(root), body, signature) {
		return empty, errors.New("development sender manifest failed validation")
	}
	version, err := strconv.ParseUint(manifest.Version, 10, 64)
	if err != nil || version == 0 {
		return empty, errors.New("development sender manifest version is invalid")
	}
	rootKey := ed25519.PublicKey(root)
	trust := authproto.ManifestTrust{Algorithm: "Ed25519", ClientID: config.clientID, NotBefore: config.rootNotBefore,
		Origin: config.origin, Protocol: authproto.ManifestTrustProtocol, RootEpoch: config.rootEpoch,
		RootKeyID: authproto.Ed25519KeyID(rootKey), RootPublicKey: config.rootPublic}
	if !trust.Valid() {
		return empty, errors.New("development manifest trust configuration is invalid")
	}
	digest := sha256.Sum256(canonical)
	snapshot := refreshstore.ManifestSnapshot{Origin: config.origin, ClientID: config.clientID, RootKeyID: trust.RootKeyID,
		RootEpoch: epoch, Version: version, RootPublicKey: append([]byte(nil), root...), Body: canonical,
		Signature: append([]byte(nil), signature...)}
	copy(snapshot.Digest[:], digest[:])
	return authbroker.ManifestBootstrap{Trust: trust, Snapshots: []refreshstore.ManifestSnapshot{snapshot}}, nil
}

func readLimitedLocal(path string, limit int64) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("path must be absolute")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(body)) > limit {
		clear(body)
		return nil, errors.New("file exceeds limit")
	}
	return body, nil
}

func localSecret(value string) ([32]byte, error) {
	var key [32]byte
	if len(value) != 43 {
		return key, errors.New("invalid broker key")
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	defer clear(raw)
	if err != nil || len(raw) != len(key) {
		return key, errors.New("invalid broker key")
	}
	copy(key[:], raw)
	if key == ([32]byte{}) {
		return key, errors.New("invalid broker key")
	}
	return key, nil
}
