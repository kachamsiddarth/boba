package authbroker

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
)

type ManifestHeadInput struct {
	authproto.ManifestHeadRequest
}

func (b *Broker) manifestHead(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	var in ManifestHeadInput
	if len(body) > protocolRequestLimit || authproto.DecodeCanonicalProtocol(body, &in) != nil || !in.Valid() ||
		in.Origin != b.origin.String() || r.URL == nil || r.URL.String() != in.Origin+authproto.ManifestHeadPath &&
		r.URL.String() != authproto.ManifestHeadPath {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	request := in.ManifestHeadRequest
	id := refreshstore.ConnectionID{ClientID: request.ClientID, ID: request.ConnectionID}
	connection, err := b.refresh.store.Connection(r.Context(), id)
	if err != nil || (connection.Status != refreshstore.Active && connection.Status != refreshstore.EnrollmentPending) || connection.Origin != b.origin.String() ||
		connection.AccountID != request.AccountID || connection.Generation != mustGeneration(request.ExpectedGeneration) ||
		!authproto.Match(connection.Key.ID(), request.SigningKeyID) {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	clientNonce := authproto.Nonce{Value: request.RequestNonce, Issued: request.Issued, Expires: request.Expires}
	var issuedAt int64
	err = b.refresh.store.WithLeaseAuthority(r.Context(), func(now int64) error {
		if (connection.Status == refreshstore.EnrollmentPending && (connection.Generation != 0 || now >= connection.EnrollmentExpires)) ||
			now >= clientNonce.Expires || !authproto.VerifyChallengeRequest(r, body, b.origin.String()+authproto.ManifestHeadPath,
			connection.Key, clientNonce, time.Unix(now, 0)) {
			return refreshstore.ErrInvalid
		}
		issuedAt = now
		return nil
	})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	snapshot, err := b.manifest.current(r.Context(), time.Unix(issuedAt, 0))
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	response := authproto.ManifestHeadResponse{ManifestHead: headFor(snapshot), IssuedAt: issuedAt,
		Protocol: authproto.ManifestHeadProtocol, RequestNonce: request.RequestNonce}
	data, err := authproto.CanonicalProtocolJSON(response)
	if err != nil {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	return b.refresh.sign(r.Context(), data, body, authproto.ManifestHeadPath, authproto.ManifestHeadSignatureTag)
}

func mustGeneration(value string) uint64 {
	generation, _ := strconv.ParseUint(value, 10, 64)
	return generation
}

func (b *Broker) manifestVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(w, http.StatusMethodNotAllowed)
		return
	}
	if r.ContentLength > 0 || len(r.TransferEncoding) != 0 || len(r.Header.Values("Content-Encoding")) != 0 {
		fail(w, http.StatusBadRequest)
		return
	}
	path := r.URL.Path
	value := strings.TrimPrefix(path, authproto.ManifestVersionPath)
	version, err := strconv.ParseUint(value, 10, 64)
	if err != nil || version == 0 || strconv.FormatUint(version, 10) != value ||
		path != authproto.ManifestVersionPath+value || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		fail(w, http.StatusBadRequest)
		return
	}
	snapshot, err := b.manifest.version(r.Context(), version)
	if err != nil || len(snapshot.Body) == 0 || len(snapshot.Body) > authproto.ManifestMaxBytes {
		fail(w, http.StatusNotFound)
		return
	}
	encodedSignature := base64.RawURLEncoding.EncodeToString(snapshot.Signature)
	if len(snapshot.Signature) != 64 || !authproto.Match(snapshot.RootKeyID, b.manifest.trust.RootKeyID) ||
		len(snapshot.Body)+len(encodedSignature)+len(snapshot.RootKeyID) > authproto.ManifestHTTPMaxBytes {
		fail(w, http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(authproto.ManifestSignatureHeader, encodedSignature)
	w.Header().Set(authproto.ManifestRootKeyIDHeader, snapshot.RootKeyID)
	w.Header().Set("Content-Length", strconv.Itoa(len(snapshot.Body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(snapshot.Body)
}
