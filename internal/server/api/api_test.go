package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"syna/internal/common/protocol"
	servercfg "syna/internal/server/config"
	"syna/internal/server/db"
	"syna/internal/server/hub"
	"syna/internal/server/objectstore"
)

func TestRootRendersWelcomePage(t *testing.T) {
	api, _ := newAPITestHarness(t)
	api.cfg.PublicBaseURL = "https://syna.example.com/"
	if err := api.db.AddTransferredBytes(3_000_000); err != nil {
		t.Fatalf("AddTransferredBytes: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("Content-Type = %q want text/html", got)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Syna",
		"Private, encrypted sync for every Linux device you trust.",
		"curl -fsSL https://raw.githubusercontent.com/trckster/syna/master/scripts/install.sh | sh",
		"syna connect https://syna.example.com",
		`syna add "$HOME/Documents"`,
		`data-copy="syna connect https://syna.example.com"`,
		"/readyz",
		"3.00 MB",
		"transferred to devices",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body does not contain %q", want)
		}
	}
	if strings.Contains(body, "/healthz") {
		t.Fatal("body contains /healthz")
	}
	removedGuidance := strings.Join([]string{"Keep the server", "behind HTTPS"}, " ")
	removedPath := strings.Join([]string{"/var", "lib", "syna"}, "/")
	if strings.Contains(body, removedGuidance) || strings.Contains(body, removedPath) {
		t.Fatal("body contains removed deployment guidance")
	}
}

func TestReadyzDoesNotExposeDatabaseError(t *testing.T) {
	api, _ := newAPITestHarness(t)
	if err := api.db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d want %d body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "sql:") || strings.Contains(body, "database is closed") {
		t.Fatalf("readyz leaked internal database error: %s", body)
	}
	if !strings.Contains(body, "db_unavailable") {
		t.Fatalf("readyz body missing public error code: %s", body)
	}
}

func TestObjectDownloadIncrementsTransferredBytes(t *testing.T) {
	api, token := newAPITestHarness(t)
	body := []byte("encrypted object bytes")
	sum := sha256.Sum256(body)
	objectID := hex.EncodeToString(sum[:])
	if created, err := api.store.Put(api.db.SQL, objectID, "file_chunk", int64(len(body)), int64(len(body)), bytes.NewReader(body)); err != nil {
		t.Fatalf("store.Put: %v", err)
	} else if !created {
		t.Fatal("expected object to be created")
	}
	if err := api.db.AssociateObjectWithWorkspace("workspace-1", objectID); err != nil {
		t.Fatalf("AssociateObjectWithWorkspace: %v", err)
	}

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/v1/objects/"+objectID, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(protocol.VersionHeader, "1")
		rec := httptest.NewRecorder()
		api.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("download %d status = %d want %d body=%s", i, rec.Code, http.StatusOK, rec.Body.String())
		}
		if !bytes.Equal(rec.Body.Bytes(), body) {
			t.Fatalf("download %d body mismatch", i)
		}
	}

	got, err := api.db.TransferredBytes()
	if err != nil {
		t.Fatalf("TransferredBytes: %v", err)
	}
	if want := int64(len(body) * 2); got != want {
		t.Fatalf("transferred bytes = %d want %d", got, want)
	}
}

func TestObjectDownloadRequiresWorkspaceAccess(t *testing.T) {
	api, tokenA := newAPITestHarness(t)
	tokenB := createAPIWorkspaceSession(t, api, "workspace-2", "device-2")
	body := []byte("workspace-a-ciphertext")
	objectID := uploadObjectViaAPI(t, api, tokenA, "file_chunk", body)

	for _, tc := range []struct {
		name  string
		token string
		want  int
	}{
		{name: "missing auth", want: http.StatusUnauthorized},
		{name: "own workspace", token: tokenA, want: http.StatusOK},
		{name: "other workspace", token: tokenB, want: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/objects/"+objectID, nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			req.Header.Set(protocol.VersionHeader, "1")
			rec := httptest.NewRecorder()

			api.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d want %d body=%s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusOK && !bytes.Equal(rec.Body.Bytes(), body) {
				t.Fatalf("download body mismatch")
			}
		})
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/objects/0000000000000000000000000000000000000000000000000000000000000000", nil)
	req.Header.Set("Authorization", "Bearer "+tokenA)
	req.Header.Set(protocol.VersionHeader, "1")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown object status = %d want %d body=%s", rec.Code, http.StatusNotFound, rec.Body.String())
	}
}

func TestRootCatchAllReturnsNotFoundForUnknownPath(t *testing.T) {
	api, _ := newAPITestHarness(t)

	req := httptest.NewRequest(http.MethodGet, "/missing", nil)
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d want %d", rec.Code, http.StatusNotFound)
	}
}

func TestObjectUploadRejectsInvalidHeaders(t *testing.T) {
	api, token := newAPITestHarness(t)

	req := httptest.NewRequest(http.MethodPut, "/v1/objects/object-1", bytes.NewReader([]byte("blob")))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Syna-Protocol", "1")
	req.Header.Set("X-Syna-Plain-Size", "4")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestObjectUploadRejectsOversizedFileChunk(t *testing.T) {
	api, token := newAPITestHarness(t)

	req := httptest.NewRequest(http.MethodPut, "/v1/objects/object-1", bytes.NewReader(bytes.Repeat([]byte("a"), 32)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Syna-Protocol", "1")
	req.Header.Set("X-Syna-Object-Kind", "file_chunk")
	req.Header.Set("X-Syna-Plain-Size", "17")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestObjectUploadRejectsOversizedSnapshot(t *testing.T) {
	api, token := newAPITestHarness(t)

	req := httptest.NewRequest(http.MethodPut, "/v1/objects/object-1", bytes.NewReader(bytes.Repeat([]byte("a"), 32)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Syna-Protocol", "1")
	req.Header.Set("X-Syna-Object-Kind", "snapshot")
	req.Header.Set("X-Syna-Plain-Size", "33")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestAPIRejectsUnauthenticatedAndBadProtocolRequests(t *testing.T) {
	api, token := newAPITestHarness(t)

	cases := []struct {
		name   string
		method string
		path   string
		authz  string
		proto  string
	}{
		{name: "missing auth", method: http.MethodGet, path: "/v1/bootstrap", proto: "1"},
		{name: "bad bearer", method: http.MethodGet, path: "/v1/bootstrap", authz: "Bearer bad-token", proto: "1"},
		{name: "missing protocol", method: http.MethodGet, path: "/v1/bootstrap", authz: "Bearer " + token},
		{name: "events missing auth", method: http.MethodGet, path: "/v1/events?after_seq=0", proto: "1"},
		{name: "snapshot missing auth", method: http.MethodPost, path: "/v1/snapshots", proto: "1"},
		{name: "object missing auth", method: http.MethodGet, path: "/v1/objects/object-1", proto: "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.authz != "" {
				req.Header.Set("Authorization", tc.authz)
			}
			if tc.proto != "" {
				req.Header.Set(protocol.VersionHeader, tc.proto)
			}
			rec := httptest.NewRecorder()
			api.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d want %d", rec.Code, http.StatusUnauthorized)
			}
			if strings.Contains(rec.Body.String(), "sql:") || strings.Contains(rec.Body.String(), "no rows") {
				t.Fatalf("unauthorized response leaked internal auth error: %s", rec.Body.String())
			}
		})
	}
}

func TestAPIAuthorizationBoundaries(t *testing.T) {
	api, token := newAPITestHarness(t)
	objectID := strings.Repeat("0", 64)

	cases := []struct {
		name           string
		method         string
		path           string
		body           []byte
		token          string
		wantStatus     int
		requiresAuth   bool
		protocolHeader bool
	}{
		{name: "root public", method: http.MethodGet, path: "/", wantStatus: http.StatusOK},
		{name: "health public", method: http.MethodGet, path: "/healthz", wantStatus: http.StatusOK},
		{name: "ready public", method: http.MethodGet, path: "/readyz", wantStatus: http.StatusOK},
		{name: "session start public", method: http.MethodPost, path: "/v1/session/start", body: []byte(`{}`), wantStatus: http.StatusBadRequest},
		{name: "session finish public", method: http.MethodPost, path: "/v1/session/finish", body: []byte(`{}`), wantStatus: http.StatusBadRequest},
		{name: "bootstrap requires auth", method: http.MethodGet, path: "/v1/bootstrap", requiresAuth: true},
		{name: "event fetch requires auth", method: http.MethodGet, path: "/v1/events?after_seq=0", requiresAuth: true},
		{name: "event submit requires auth", method: http.MethodPost, path: "/v1/events", body: []byte(`{}`), requiresAuth: true},
		{name: "snapshot submit requires auth", method: http.MethodPost, path: "/v1/snapshots", body: []byte(`{}`), requiresAuth: true},
		{name: "object upload requires auth", method: http.MethodPut, path: "/v1/objects/" + objectID, body: []byte("body"), requiresAuth: true},
		{name: "object download requires auth", method: http.MethodGet, path: "/v1/objects/" + objectID, requiresAuth: true},
		{name: "websocket requires auth", method: http.MethodGet, path: "/v1/ws", requiresAuth: true},
		{name: "bootstrap accepts auth", method: http.MethodGet, path: "/v1/bootstrap", token: token, protocolHeader: true, wantStatus: http.StatusOK},
		{name: "event fetch accepts auth", method: http.MethodGet, path: "/v1/events?after_seq=0", token: token, protocolHeader: true, wantStatus: http.StatusOK},
		{name: "snapshot submit reaches handler with auth", method: http.MethodPost, path: "/v1/snapshots", body: []byte(`{}`), token: token, protocolHeader: true, wantStatus: http.StatusBadRequest},
		{name: "object download reaches handler with auth", method: http.MethodGet, path: "/v1/objects/" + objectID, token: token, protocolHeader: true, wantStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
			if tc.protocolHeader || tc.requiresAuth {
				req.Header.Set(protocol.VersionHeader, "1")
			}
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()

			api.Handler().ServeHTTP(rec, req)
			want := tc.wantStatus
			if tc.requiresAuth {
				want = http.StatusUnauthorized
			}
			if rec.Code != want {
				t.Fatalf("status = %d want %d body=%s", rec.Code, want, rec.Body.String())
			}
		})
	}
}

func TestWebsocketOriginPolicy(t *testing.T) {
	api, _ := newAPITestHarness(t)
	cases := []struct {
		name      string
		publicURL string
		origin    string
		want      bool
	}{
		{name: "unset public url allows browser origin", origin: "https://app.example.com", want: true},
		{name: "empty origin is allowed", publicURL: "https://syna.example.com", want: true},
		{name: "matching origin is allowed", publicURL: "https://syna.example.com/path", origin: "https://syna.example.com", want: true},
		{name: "different host is rejected", publicURL: "https://syna.example.com", origin: "https://evil.example.com", want: false},
		{name: "different scheme is rejected", publicURL: "https://syna.example.com", origin: "http://syna.example.com", want: false},
		{name: "invalid origin is rejected", publicURL: "https://syna.example.com", origin: "://bad", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api.cfg.PublicBaseURL = tc.publicURL
			req := httptest.NewRequest(http.MethodGet, "/v1/ws", nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if got := api.checkWSOrigin(req); got != tc.want {
				t.Fatalf("checkWSOrigin = %v want %v", got, tc.want)
			}
		})
	}
}

func TestAPIRejectsInvalidEventAndObjectRequests(t *testing.T) {
	api, token := newAPITestHarness(t)

	req := httptest.NewRequest(http.MethodPut, "/v1/objects/0000000000000000000000000000000000000000000000000000000000000000", bytes.NewReader([]byte("not matching")))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(protocol.VersionHeader, "1")
	req.Header.Set("X-Syna-Object-Kind", "file_chunk")
	req.Header.Set("X-Syna-Plain-Size", "1")
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong object hash status = %d want %d", rec.Code, http.StatusBadRequest)
	}

	assertEventStatus(t, api, token, protocol.EventSubmitRequest{
		RootID:      "root-1",
		RootKind:    protocol.RootKindDir,
		EventType:   protocol.EventRootAdd,
		PayloadBlob: "descriptor",
		ObjectRefs:  []string{"missing-object"},
	}, http.StatusBadRequest)

	assertEventStatus(t, api, token, protocol.EventSubmitRequest{
		RootID:      "root-1",
		RootKind:    protocol.RootKindDir,
		EventType:   protocol.EventRootAdd,
		PayloadBlob: "descriptor",
	}, http.StatusOK)
	assertEventStatus(t, api, token, protocol.EventSubmitRequest{
		RootID:      "root-1",
		PathID:      "path-1",
		EventType:   protocol.EventFilePut,
		BaseSeq:     ptrInt64(1),
		PayloadBlob: "file-put",
	}, http.StatusConflict)
	assertEventStatus(t, api, token, protocol.EventSubmitRequest{
		RootID:      "unknown-root",
		PathID:      "path-1",
		EventType:   protocol.EventFilePut,
		BaseSeq:     ptrInt64(0),
		PayloadBlob: "file-put",
	}, http.StatusBadRequest)
	assertEventStatus(t, api, token, protocol.EventSubmitRequest{
		RootID:      "root-1",
		EventType:   protocol.EventRootRemove,
		PayloadBlob: "remove",
	}, http.StatusOK)
	assertEventStatus(t, api, token, protocol.EventSubmitRequest{
		RootID:      "root-1",
		PathID:      "path-1",
		EventType:   protocol.EventFilePut,
		BaseSeq:     ptrInt64(0),
		PayloadBlob: "file-put",
	}, http.StatusBadRequest)

	fetch := httptest.NewRequest(http.MethodGet, "/v1/events?after_seq=0", nil)
	fetch.Header.Set("Authorization", "Bearer "+token)
	fetch.Header.Set(protocol.VersionHeader, "1")
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, fetch)
	if rec.Code != http.StatusGone {
		t.Fatalf("fetch before retained floor status = %d want %d", rec.Code, http.StatusGone)
	}
}

func TestEventFetchRejectsMalformedQuery(t *testing.T) {
	api, token := newAPITestHarness(t)
	for _, target := range []string{
		"/v1/events?after_seq=bad",
		"/v1/events?after_seq=-1",
		"/v1/events?limit=bad",
		"/v1/events?limit=0",
	} {
		t.Run(target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set(protocol.VersionHeader, "1")
			rec := httptest.NewRecorder()

			api.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d want %d body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
			}
		})
	}
}

func TestEventSubmitRejectsObjectRefsOutsideWorkspace(t *testing.T) {
	api, tokenA := newAPITestHarness(t)
	tokenB := createAPIWorkspaceSession(t, api, "workspace-2", "device-2")
	objectID := uploadObjectViaAPI(t, api, tokenA, "file_chunk", []byte("workspace-a-event-object"))

	assertEventStatus(t, api, tokenB, protocol.EventSubmitRequest{
		RootID:      "root-b",
		RootKind:    protocol.RootKindDir,
		EventType:   protocol.EventRootAdd,
		PayloadBlob: "descriptor",
		ObjectRefs:  []string{objectID},
	}, http.StatusBadRequest)

	assertEventStatus(t, api, tokenA, protocol.EventSubmitRequest{
		RootID:      "root-a",
		RootKind:    protocol.RootKindDir,
		EventType:   protocol.EventRootAdd,
		PayloadBlob: "descriptor",
		ObjectRefs:  []string{objectID},
	}, http.StatusOK)
}

func TestSnapshotSubmitRejectsObjectsOutsideWorkspace(t *testing.T) {
	api, tokenA := newAPITestHarness(t)
	tokenB := createAPIWorkspaceSession(t, api, "workspace-2", "device-2")
	snapshotA := uploadObjectViaAPI(t, api, tokenA, "snapshot", []byte("workspace-a-snapshot-object"))
	chunkA := uploadObjectViaAPI(t, api, tokenA, "file_chunk", []byte("workspace-a-snapshot-ref"))
	snapshotB := uploadObjectViaAPI(t, api, tokenB, "snapshot", []byte("workspace-b-snapshot-object"))

	assertEventStatus(t, api, tokenB, protocol.EventSubmitRequest{
		RootID:      "root-b",
		RootKind:    protocol.RootKindDir,
		EventType:   protocol.EventRootAdd,
		PayloadBlob: "descriptor",
	}, http.StatusOK)

	assertSnapshotStatus(t, api, tokenB, protocol.SnapshotSubmitRequest{
		RootID:   "root-b",
		BaseSeq:  1,
		ObjectID: snapshotA,
	}, http.StatusBadRequest)

	assertSnapshotStatus(t, api, tokenB, protocol.SnapshotSubmitRequest{
		RootID:     "root-b",
		BaseSeq:    1,
		ObjectID:   snapshotB,
		ObjectRefs: []string{chunkA},
	}, http.StatusBadRequest)
}

func TestBootstrapAndEventFetchUseSessionWorkspace(t *testing.T) {
	api, tokenA := newAPITestHarness(t)
	tokenB := createAPIWorkspaceSession(t, api, "workspace-2", "device-2")

	assertEventStatus(t, api, tokenA, protocol.EventSubmitRequest{
		RootID:      "root-a",
		RootKind:    protocol.RootKindDir,
		EventType:   protocol.EventRootAdd,
		PayloadBlob: "descriptor-a",
	}, http.StatusOK)
	assertEventStatus(t, api, tokenB, protocol.EventSubmitRequest{
		RootID:      "root-b",
		RootKind:    protocol.RootKindDir,
		EventType:   protocol.EventRootAdd,
		PayloadBlob: "descriptor-b",
	}, http.StatusOK)

	bootstrapReq := httptest.NewRequest(http.MethodGet, "/v1/bootstrap", nil)
	bootstrapReq.Header.Set("Authorization", "Bearer "+tokenB)
	bootstrapReq.Header.Set(protocol.VersionHeader, "1")
	bootstrapRec := httptest.NewRecorder()
	api.Handler().ServeHTTP(bootstrapRec, bootstrapReq)
	if bootstrapRec.Code != http.StatusOK {
		t.Fatalf("bootstrap status = %d want %d body=%s", bootstrapRec.Code, http.StatusOK, bootstrapRec.Body.String())
	}
	var bootstrap protocol.BootstrapResponse
	if err := json.Unmarshal(bootstrapRec.Body.Bytes(), &bootstrap); err != nil {
		t.Fatalf("Unmarshal(bootstrap): %v", err)
	}
	if bootstrap.WorkspaceID != "workspace-2" || len(bootstrap.Roots) != 1 || bootstrap.Roots[0].RootID != "root-b" {
		t.Fatalf("bootstrap leaked another workspace or missed own root: %+v", bootstrap)
	}

	eventsReq := httptest.NewRequest(http.MethodGet, "/v1/events?after_seq=0", nil)
	eventsReq.Header.Set("Authorization", "Bearer "+tokenB)
	eventsReq.Header.Set(protocol.VersionHeader, "1")
	eventsRec := httptest.NewRecorder()
	api.Handler().ServeHTTP(eventsRec, eventsReq)
	if eventsRec.Code != http.StatusOK {
		t.Fatalf("events status = %d want %d body=%s", eventsRec.Code, http.StatusOK, eventsRec.Body.String())
	}
	var events protocol.EventFetchResponse
	if err := json.Unmarshal(eventsRec.Body.Bytes(), &events); err != nil {
		t.Fatalf("Unmarshal(events): %v", err)
	}
	if len(events.Events) != 1 || events.Events[0].RootID != "root-b" {
		t.Fatalf("event fetch leaked another workspace or missed own event: %+v", events.Events)
	}
}

func TestWebsocketSubscribeUsesSessionWorkspace(t *testing.T) {
	api, tokenA := newAPITestHarness(t)
	tokenB := createAPIWorkspaceSession(t, api, "workspace-2", "device-2")
	server := httptest.NewServer(api.Handler())
	defer server.Close()

	connB := dialAPIWebsocket(t, server.URL, tokenB)
	defer connB.Close()
	assertEventStatus(t, api, tokenB, protocol.EventSubmitRequest{
		RootID:      "root-b",
		RootKind:    protocol.RootKindDir,
		EventType:   protocol.EventRootAdd,
		PayloadBlob: "descriptor-b",
	}, http.StatusOK)
	var msg protocol.WSMessage
	if err := connB.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if err := connB.ReadJSON(&msg); err != nil {
		t.Fatalf("ReadJSON(own workspace event): %v", err)
	}
	if msg.Event == nil || msg.Event.RootID != "root-b" {
		t.Fatalf("websocket received wrong own-workspace message: %+v", msg)
	}

	connB2 := dialAPIWebsocket(t, server.URL, tokenB)
	defer connB2.Close()
	assertEventStatus(t, api, tokenA, protocol.EventSubmitRequest{
		RootID:      "root-a",
		RootKind:    protocol.RootKindDir,
		EventType:   protocol.EventRootAdd,
		PayloadBlob: "descriptor-a",
	}, http.StatusOK)
	if err := connB2.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if err := connB2.ReadJSON(&msg); err == nil {
		t.Fatalf("workspace-b websocket received workspace-a message: %+v", msg)
	}
}

func TestSessionStartRejectsMalformedWorkspacePublicKey(t *testing.T) {
	api, _ := newAPITestHarness(t)
	nonce := bytes.Repeat([]byte{0x11}, 32)

	body, err := json.Marshal(protocol.SessionStartRequest{
		WorkspaceID:     "workspace-bad-key",
		DeviceID:        "device-1",
		DeviceName:      "device",
		ClientNonce:     base64Raw(nonce),
		CreateIfMissing: true,
		WorkspacePubKey: base64Raw([]byte("short")),
	})
	if err != nil {
		t.Fatalf("Marshal(SessionStartRequest): %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/session/start", bytes.NewReader(body))
	req.Header.Set(protocol.VersionHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d want %d body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if _, err := api.db.WorkspacePubKey("workspace-bad-key"); err == nil {
		t.Fatalf("malformed public key should not create a workspace")
	}
}

func TestSessionFinishWithStoredMalformedPublicKeyDoesNotPanic(t *testing.T) {
	api, _ := newAPITestHarness(t)
	if _, err := api.db.EnsureWorkspace("workspace-short-key", []byte("short")); err != nil {
		t.Fatalf("EnsureWorkspace: %v", err)
	}
	nonce := bytes.Repeat([]byte{0x22}, 32)
	serverNonce := bytes.Repeat([]byte{0x33}, 32)
	if err := api.db.SaveChallenge("workspace-short-key", "device-1", "device", nonce, serverNonce); err != nil {
		t.Fatalf("SaveChallenge: %v", err)
	}

	body, err := json.Marshal(protocol.SessionFinishRequest{
		WorkspaceID: "workspace-short-key",
		DeviceID:    "device-1",
		ClientNonce: base64Raw(nonce),
		ServerNonce: base64Raw(serverNonce),
		Signature:   base64Raw(bytes.Repeat([]byte{0x44}, ed25519.SignatureSize)),
	})
	if err != nil {
		t.Fatalf("Marshal(SessionFinishRequest): %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/session/finish", bytes.NewReader(body))
	req.Header.Set(protocol.VersionHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d want %d body=%s", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
}

func TestSessionHandshakeAcceptsValidWorkspacePublicKey(t *testing.T) {
	api, _ := newAPITestHarness(t)
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	nonce := bytes.Repeat([]byte{0x55}, 32)

	body, err := json.Marshal(protocol.SessionStartRequest{
		WorkspaceID:     "workspace-good-key",
		DeviceID:        "device-1",
		DeviceName:      "device",
		ClientNonce:     base64Raw(nonce),
		CreateIfMissing: true,
		WorkspacePubKey: base64Raw(pub),
	})
	if err != nil {
		t.Fatalf("Marshal(SessionStartRequest): %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/session/start", bytes.NewReader(body))
	req.Header.Set(protocol.VersionHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

func TestSessionStartRejectsNewWorkspaceOverLimit(t *testing.T) {
	api, _ := newAPITestHarness(t)
	api.cfg.MaxWorkspaces = 1
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	nonce := bytes.Repeat([]byte{0x66}, 32)

	body, err := json.Marshal(protocol.SessionStartRequest{
		WorkspaceID:     "workspace-over-limit",
		DeviceID:        "device-1",
		DeviceName:      "device",
		ClientNonce:     base64Raw(nonce),
		CreateIfMissing: true,
		WorkspacePubKey: base64Raw(pub),
	})
	if err != nil {
		t.Fatalf("Marshal(SessionStartRequest): %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/session/start", bytes.NewReader(body))
	req.Header.Set(protocol.VersionHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d want %d body=%s", rec.Code, http.StatusForbidden, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "workspace_limit_reached") {
		t.Fatalf("body does not contain workspace_limit_reached: %s", rec.Body.String())
	}
	if _, err := api.db.WorkspacePubKey("workspace-over-limit"); err == nil {
		t.Fatalf("workspace over the limit should not be created")
	}
}

func TestSessionStartAllowsExistingWorkspaceAtLimit(t *testing.T) {
	api, _ := newAPITestHarness(t)
	api.cfg.MaxWorkspaces = 1
	nonce := bytes.Repeat([]byte{0x77}, 32)

	body, err := json.Marshal(protocol.SessionStartRequest{
		WorkspaceID:     "workspace-1",
		DeviceID:        "device-2",
		DeviceName:      "second-device",
		ClientNonce:     base64Raw(nonce),
		CreateIfMissing: false,
	})
	if err != nil {
		t.Fatalf("Marshal(SessionStartRequest): %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/session/start", bytes.NewReader(body))
	req.Header.Set(protocol.VersionHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

func newAPITestHarness(t *testing.T) (*API, string) {
	t.Helper()

	dataDir := filepath.Join(t.TempDir(), "server")
	if err := servercfg.EnsureDataDirs(dataDir); err != nil {
		t.Fatalf("EnsureDataDirs: %v", err)
	}
	database, err := db.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	if _, err := database.EnsureWorkspace("workspace-1", []byte("pubkey")); err != nil {
		t.Fatalf("EnsureWorkspace: %v", err)
	}
	token, _, _, err := database.CreateSession("workspace-1", "device-1", "device", time.Hour)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	cfg := servercfg.Config{
		DataDir:           dataDir,
		SessionTTL:        time.Hour,
		EventRetention:    24 * time.Hour,
		ZeroRefRetention:  24 * time.Hour,
		MaxEventFetchPage: 1000,
		MaxPlainChunkSize: 16,
		MaxEventBodyBytes: 1 << 20,
		MaxSnapshotBody:   64,
		MaxSnapshotPlain:  32,
		MaxWSClients:      2,
	}
	logger := log.New(io.Discard, "", 0)
	return New(cfg, database, objectstore.New(dataDir), hub.New(cfg.MaxWSClients, logger), logger), token
}

func createAPIWorkspaceSession(t *testing.T, api *API, workspaceID, deviceID string) string {
	t.Helper()
	if _, err := api.db.EnsureWorkspace(workspaceID, []byte("pubkey-"+workspaceID)); err != nil {
		t.Fatalf("EnsureWorkspace(%s): %v", workspaceID, err)
	}
	token, _, _, err := api.db.CreateSession(workspaceID, deviceID, "device", time.Hour)
	if err != nil {
		t.Fatalf("CreateSession(%s): %v", workspaceID, err)
	}
	return token
}

func uploadObjectViaAPI(t *testing.T, api *API, token, kind string, body []byte) string {
	t.Helper()
	sum := sha256.Sum256(body)
	objectID := hex.EncodeToString(sum[:])
	req := httptest.NewRequest(http.MethodPut, "/v1/objects/"+objectID, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(protocol.VersionHeader, "1")
	req.Header.Set("X-Syna-Object-Kind", kind)
	req.Header.Set("X-Syna-Plain-Size", "1")
	rec := httptest.NewRecorder()

	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("upload object status = %d want 201/200 body=%s", rec.Code, rec.Body.String())
	}
	return objectID
}

func dialAPIWebsocket(t *testing.T, serverURL, token string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + "/v1/ws"
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	header.Set(protocol.VersionHeader, "1")
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		if resp != nil {
			t.Fatalf("websocket dial status = %d err=%v", resp.StatusCode, err)
		}
		t.Fatalf("websocket dial: %v", err)
	}
	return conn
}

func assertEventStatus(t *testing.T, api *API, token string, event protocol.EventSubmitRequest, want int) {
	t.Helper()
	body, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("Marshal(event): %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/events", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(protocol.VersionHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("event %+v status = %d want %d body=%s", event, rec.Code, want, rec.Body.String())
	}
}

func assertSnapshotStatus(t *testing.T, api *API, token string, snapshot protocol.SnapshotSubmitRequest, want int) {
	t.Helper()
	body, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("Marshal(snapshot): %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/snapshots", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(protocol.VersionHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("snapshot %+v status = %d want %d body=%s", snapshot, rec.Code, want, rec.Body.String())
	}
}

func ptrInt64(v int64) *int64 {
	return &v
}

func base64Raw(b []byte) string {
	return strings.TrimRight(base64.StdEncoding.EncodeToString(b), "=")
}

func TestSessionBodyLimit(t *testing.T) {
	api, _ := newAPITestHarness(t)
	handler := api.Handler()
	for _, path := range []string{"/v1/session/start", "/v1/session/finish"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				size   int
				status int
				code   string
			}{
				{maxSessionBodyBytes, http.StatusBadRequest, "bad_workspace_id"},
				{maxSessionBodyBytes + 1, http.StatusRequestEntityTooLarge, "body_too_large"},
			} {
				body := "{}" + strings.Repeat(" ", tc.size-2)
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.ContentLength = -1
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.code) {
					t.Errorf("%d bytes: got %d %s, want %d %s", tc.size, rec.Code, rec.Body.String(), tc.status, tc.code)
				}
			}
		})
	}
}
