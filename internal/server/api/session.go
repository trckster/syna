package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	commoncrypto "syna/internal/common/crypto"
	"syna/internal/common/protocol"
	"syna/internal/server/db"
)

const (
	sessionNonceSize    = 32
	maxSessionBodyBytes = 16 << 10
)

func decodeSessionRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	// Count the entire body, including trailing bytes after the first JSON value.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSessionBodyBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "session body too large")
		return false
	}
	if err != nil || decodeJSON(bytes.NewReader(body), dst) != nil {
		writeError(w, http.StatusBadRequest, "bad_json", "invalid JSON body")
		return false
	}
	return true
}

func (a *API) handleSessionStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "")
		return
	}
	var req protocol.SessionStartRequest
	if !decodeSessionRequest(w, r, &req) {
		return
	}
	if req.WorkspaceID == "" {
		writeError(w, http.StatusBadRequest, "bad_workspace_id", "workspace_id is required")
		return
	}
	if req.DeviceID == "" {
		writeError(w, http.StatusBadRequest, "bad_device_id", "device_id is required")
		return
	}
	clientNonce, err := parseFixedBase64(req.ClientNonce, sessionNonceSize, "client_nonce")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_client_nonce", "invalid client_nonce")
		return
	}
	var pubKey []byte
	if req.WorkspacePubKey != "" {
		pubKey, err = commoncrypto.ParseBase64Raw(req.WorkspacePubKey)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_workspace_pubkey", "invalid workspace_pubkey")
			return
		}
		if len(pubKey) != ed25519.PublicKeySize {
			writeError(w, http.StatusBadRequest, "bad_workspace_pubkey", fmt.Sprintf("workspace_pubkey must be %d bytes", ed25519.PublicKeySize))
			return
		}
	}
	created := false
	_, err = a.db.WorkspacePubKey(req.WorkspaceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if !req.CreateIfMissing {
				writeError(w, http.StatusNotFound, "workspace_not_found", "")
				return
			}
			if len(pubKey) != ed25519.PublicKeySize {
				writeError(w, http.StatusBadRequest, "bad_workspace_pubkey", "workspace_pubkey is required when creating a workspace")
				return
			}
			created, err = a.db.EnsureWorkspaceWithinLimit(req.WorkspaceID, pubKey, a.cfg.MaxWorkspaces)
			if err != nil {
				if errors.Is(err, db.ErrWorkspaceLimitReached) {
					writeError(w, http.StatusForbidden, "workspace_limit_reached", "workspace limit reached")
					return
				}
				a.writeLoggedError(w, http.StatusBadRequest, "workspace_create_failed", "workspace create failed", err)
				return
			}
		} else {
			a.writeLoggedError(w, http.StatusInternalServerError, "db_error", "database error", err)
			return
		}
	} else {
		created, err = a.db.EnsureWorkspace(req.WorkspaceID, pubKey)
		if err != nil {
			writeError(w, http.StatusBadRequest, "workspace_key_mismatch", "workspace public key mismatch")
			return
		}
	}

	serverNonce := make([]byte, 32)
	if _, err := rand.Read(serverNonce); err != nil {
		a.writeLoggedError(w, http.StatusInternalServerError, "random_failed", "random source failed", err)
		return
	}
	if err := a.db.SaveChallenge(req.WorkspaceID, req.DeviceID, req.DeviceName, clientNonce, serverNonce); err != nil {
		a.writeLoggedError(w, http.StatusInternalServerError, "challenge_save_failed", "challenge save failed", err)
		return
	}
	writeJSON(w, http.StatusOK, protocol.SessionStartResponse{
		WorkspaceExists: true,
		Created:         created,
		ServerNonce:     commoncrypto.Base64Raw(serverNonce),
		ServerTime:      time.Now().UTC(),
		ProtocolVersion: 1,
	})
}

func (a *API) handleSessionFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "")
		return
	}
	var req protocol.SessionFinishRequest
	if !decodeSessionRequest(w, r, &req) {
		return
	}
	if req.WorkspaceID == "" {
		writeError(w, http.StatusBadRequest, "bad_workspace_id", "workspace_id is required")
		return
	}
	if req.DeviceID == "" {
		writeError(w, http.StatusBadRequest, "bad_device_id", "device_id is required")
		return
	}
	clientNonce, err := parseFixedBase64(req.ClientNonce, sessionNonceSize, "client_nonce")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_client_nonce", "invalid client_nonce")
		return
	}
	serverNonce, deviceName, expiresAt, err := a.db.LoadChallenge(req.WorkspaceID, req.DeviceID, clientNonce)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "challenge_not_found", "")
		return
	}
	if time.Now().UTC().After(expiresAt) {
		writeError(w, http.StatusUnauthorized, "challenge_expired", "")
		return
	}
	expectedServerNonce, err := parseFixedBase64(req.ServerNonce, sessionNonceSize, "server_nonce")
	if err != nil || string(expectedServerNonce) != string(serverNonce) {
		writeError(w, http.StatusUnauthorized, "server_nonce_mismatch", "")
		return
	}
	pubKey, err := a.db.WorkspacePubKey(req.WorkspaceID)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "workspace_not_found", "")
		return
	}
	if len(pubKey) != ed25519.PublicKeySize {
		writeError(w, http.StatusUnauthorized, "bad_workspace_pubkey", "")
		return
	}
	signature, err := parseFixedBase64(req.Signature, ed25519.SignatureSize, "signature")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_signature", "invalid signature")
		return
	}
	if !commoncrypto.VerifyTranscript(pubKey, req.WorkspaceID, req.DeviceID, clientNonce, serverNonce, signature) {
		writeError(w, http.StatusUnauthorized, "bad_signature", "")
		return
	}
	_ = a.db.DeleteChallenge(req.WorkspaceID, req.DeviceID, clientNonce)
	token, expires, currentSeq, err := a.db.CreateSession(req.WorkspaceID, req.DeviceID, deviceName, a.cfg.SessionTTL)
	if err != nil {
		a.writeLoggedError(w, http.StatusInternalServerError, "session_create_failed", "session create failed", err)
		return
	}
	writeJSON(w, http.StatusOK, protocol.SessionFinishResponse{
		SessionToken: token,
		ExpiresAt:    expires,
		WorkspaceID:  req.WorkspaceID,
		CurrentSeq:   currentSeq,
	})
}

func parseFixedBase64(value string, size int, label string) ([]byte, error) {
	raw, err := commoncrypto.ParseBase64Raw(value)
	if err != nil {
		return nil, err
	}
	if len(raw) != size {
		return nil, fmt.Errorf("%s must be %d bytes", label, size)
	}
	return raw, nil
}
