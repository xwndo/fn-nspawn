package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"fn-nspawn/internal/config"
	"fn-nspawn/internal/nspawn"
)

func newTestServer(t *testing.T, devMode bool) (*Server, string) {
	t.Helper()
	tmp := t.TempDir()
	store, err := config.NewStore(filepath.Join(tmp, "etc"))
	if err != nil {
		t.Fatal(err)
	}
	stdRoot := filepath.Join(tmp, "nspawn")
	if err := store.Save(config.AppConfig{
		StandardBaseRoot: stdRoot,
		BaseRoots:        []string{stdRoot},
	}); err != nil {
		t.Fatal(err)
	}
	mgr := nspawn.NewManager(store, nspawn.NewTaskManager())
	staticFS := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html>ok</html>")},
	}
	return New(store, mgr, staticFS, devMode), stdRoot
}

func TestServerAuthTransportAndPeerCredBoundaries(t *testing.T) {
	srv, _ := newTestServer(t, false)

	// 1. Health endpoint is open even over TCP
	reqHealth := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	reqHealth = reqHealth.WithContext(WithTransportForTest(reqHealth.Context(), "tcp", false))
	recHealth := httptest.NewRecorder()
	srv.ServeHTTP(recHealth, reqHealth)
	if recHealth.Code != http.StatusOK {
		t.Fatalf("expected /api/health 200 over TCP, got %d", recHealth.Code)
	}

	// 2. TCP connection spoofing X-Trim-Isadmin in production mode MUST be rejected
	reqTCP := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	reqTCP.Header.Set("X-Trim-Userid", "1000")
	reqTCP.Header.Set("X-Trim-Isadmin", "true")
	reqTCP = reqTCP.WithContext(WithTransportForTest(reqTCP.Context(), "tcp", true))
	recTCP := httptest.NewRecorder()
	srv.ServeHTTP(recTCP, reqTCP)
	if recTCP.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for TCP header spoofing in prod mode, got %d", recTCP.Code)
	}

	// 3. Unix socket connection from untrusted local user (peerOK=false) MUST be rejected
	reqBadPeer := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	reqBadPeer.Header.Set("X-Trim-Userid", "1000")
	reqBadPeer.Header.Set("X-Trim-Isadmin", "true")
	reqBadPeer = reqBadPeer.WithContext(WithTransportForTest(reqBadPeer.Context(), "unix", false))
	recBadPeer := httptest.NewRecorder()
	srv.ServeHTTP(recBadPeer, reqBadPeer)
	if recBadPeer.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted Unix socket peer, got %d", recBadPeer.Code)
	}

	// 4. Trusted Unix socket peer with non-admin header -> 403
	reqNonAdmin := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	reqNonAdmin.Header.Set("X-Trim-Userid", "1001")
	reqNonAdmin.Header.Set("X-Trim-Isadmin", "false")
	reqNonAdmin = reqNonAdmin.WithContext(WithTransportForTest(reqNonAdmin.Context(), "unix", true))
	recNonAdmin := httptest.NewRecorder()
	srv.ServeHTTP(recNonAdmin, reqNonAdmin)
	if recNonAdmin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin user, got %d", recNonAdmin.Code)
	}

	// 5. Trusted Unix socket peer + admin header -> 200 with ws_token
	reqOK := httptest.NewRequest(http.MethodGet, "/app/fn-nspawn/api/me", nil)
	reqOK.Header.Set("X-Trim-Userid", "1000")
	reqOK.Header.Set("X-Trim-Username", "admin")
	reqOK.Header.Set("X-Trim-Isadmin", "true")
	reqOK = reqOK.WithContext(WithTransportForTest(reqOK.Context(), "unix", true))
	recOK := httptest.NewRecorder()
	srv.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid gateway admin request, got %d: %s", recOK.Code, recOK.Body.String())
	}
	var me map[string]interface{}
	if err := json.Unmarshal(recOK.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me["ws_token"] != srv.WSToken() || srv.WSToken() == "" {
		t.Fatalf("expected non-empty matching ws_token, got %v", me["ws_token"])
	}
}

func TestWebSocketTokenAndImageCacheEndpoints(t *testing.T) {
	srv, stdRoot := newTestServer(t, true)

	// Missing or invalid token on WS endpoints must return 403 before container lookup
	for _, path := range []string{
		"/api/ws/terminal?machine=demo&user=root",
		"/api/ws/terminal?machine=demo&user=root&token=wrong",
		"/api/ws/logs?machine=demo",
		"/api/ws/logs?machine=demo&token=wrong",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s, got %d", path, rec.Code)
		}
	}

	// Online image cache stats & clear API
	cacheFile := filepath.Join(stdRoot, ".image-cache", "tuna", "debian-bookworm.tar.xz")
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cacheFile, []byte("cached-image-payload"), 0644); err != nil {
		t.Fatal(err)
	}

	reqStats := httptest.NewRequest(http.MethodGet, "/api/images/cache", nil)
	recStats := httptest.NewRecorder()
	srv.ServeHTTP(recStats, reqStats)
	if recStats.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /api/images/cache, got %d", recStats.Code)
	}
	var stats nspawn.OnlineImageCacheStats
	if err := json.Unmarshal(recStats.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.FileCount != 1 || stats.TotalBytes != int64(len("cached-image-payload")) {
		t.Fatalf("unexpected cache stats: %+v", stats)
	}

	reqDel := httptest.NewRequest(http.MethodDelete, "/api/images/cache", nil)
	recDel := httptest.NewRecorder()
	srv.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 on DELETE /api/images/cache, got %d", recDel.Code)
	}
	var clearRes nspawn.OnlineImageCacheClearResult
	if err := json.Unmarshal(recDel.Body.Bytes(), &clearRes); err != nil {
		t.Fatal(err)
	}
	if clearRes.RemovedFiles != 1 {
		t.Fatalf("expected 1 removed file, got %+v", clearRes)
	}
}

func TestPeerCredPolicy(t *testing.T) {
	cases := []struct {
		name      string
		uid       uint32
		selfEUID  uint32
		pkgUID    uint32
		hasPkg    bool
		comm      string
		allowUIDs string
		allowComm string
		want      bool
	}{
		{name: "root allowed", uid: 0, selfEUID: 1000, comm: "", want: true},
		{name: "self euid allowed", uid: 1000, selfEUID: 1000, comm: "", want: true},
		{name: "pkg user allowed", uid: 500, selfEUID: 0, pkgUID: 500, hasPkg: true, comm: "fn-nspawn", want: true},
		{name: "nginx under 1000 allowed", uid: 33, selfEUID: 0, comm: "nginx", want: true},
		{name: "trim_http under 1000 allowed", uid: 110, selfEUID: 0, comm: "trim_http", want: true},
		{name: "php-fpm under 1000 denied", uid: 33, selfEUID: 0, comm: "php-fpm", want: false},
		{name: "postgres under 1000 denied", uid: 105, selfEUID: 0, comm: "postgres", want: false},
		{name: "empty comm under 1000 denied", uid: 33, selfEUID: 0, comm: "", want: false},
		{name: "regular user with nginx comm denied", uid: 1000, selfEUID: 0, comm: "nginx", want: false},
		{name: "explicit uid whitelist allowed", uid: 1001, selfEUID: 0, comm: "custom", allowUIDs: "1001, 1002", want: true},
		{name: "explicit comm prefix allowed", uid: 222, selfEUID: 0, comm: "custom-gw-1", allowComm: "other,custom-gw-*", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isPeerAllowedByPolicy(tc.uid, tc.selfEUID, tc.pkgUID, tc.hasPkg, tc.comm, tc.allowUIDs, tc.allowComm)
			if got != tc.want {
				t.Fatalf("isPeerAllowedByPolicy() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWSCheckOriginAndBodyLimit(t *testing.T) {
	srv, _ := newTestServer(t, true)

	cases := []struct {
		name      string
		host      string
		xfHost    string
		origin    string
		proto     string
		unixPeer  bool
		transport string
		want      bool
	}{
		{name: "empty origin allowed", host: "nas.local:5666", origin: "", want: true},
		{name: "same origin allowed", host: "nas.local:5666", origin: "http://nas.local:5666", want: true},
		{name: "default https port normalized", host: "nas.local", origin: "https://nas.local:443", proto: "https", want: true},
		{name: "portless nginx Host matches explicit port Origin", host: "192.168.22.10", origin: "http://192.168.22.10:5666", want: true},
		{name: "X-Forwarded-Host matches Origin when Host rewritten to localhost", host: "localhost", xfHost: "nas.local:5666", origin: "http://nas.local:5666", want: true},
		{name: "trusted Unix gateway allows FN Connect origin", host: "localhost", origin: "https://demo.5ddd.com", proto: "https", transport: "unix", unixPeer: true, want: true},
		{name: "trusted Unix gateway still rejects invalid scheme", host: "localhost", origin: "file://demo.5ddd.com", transport: "unix", unixPeer: true, want: false},
		{name: "cross host denied", host: "nas.local:5666", origin: "http://evil.example", want: false},
		{name: "cross port denied", host: "nas.local:5666", origin: "http://nas.local:9999", want: false},
		{name: "invalid origin scheme denied", host: "nas.local:5666", origin: "file://nas.local:5666", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/ws/logs", nil)
			if tc.transport != "" {
				req = req.WithContext(WithTransportForTest(req.Context(), tc.transport, tc.unixPeer))
			}
			req.Host = tc.host
			if tc.xfHost != "" {
				req.Header.Set("X-Forwarded-Host", tc.xfHost)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			if got := wsUpgrader.CheckOrigin(req); got != tc.want {
				t.Fatalf("CheckOrigin() = %v, want %v", got, tc.want)
			}
		})
	}

	oversized := `{"default_shell":"` + strings.Repeat("a", int(defaultMaxJSONBodyBytes)+64) + `"}`
	req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(oversized))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("oversized JSON body status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}

	// Invalid settings return 400 Bad Request
	reqBadSet := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"standard_base_root":"/etc"}`))
	reqBadSet.Header.Set("Content-Type", "application/json")
	wBadSet := httptest.NewRecorder()
	srv.ServeHTTP(wBadSet, reqBadSet)
	if wBadSet.Code != http.StatusBadRequest {
		t.Fatalf("invalid settings status = %d, want 400", wBadSet.Code)
	}

	// Malformed task detail path returns 400
	reqBadTask := httptest.NewRequest(http.MethodGet, "/api/tasks/a/b", nil)
	wBadTask := httptest.NewRecorder()
	srv.ServeHTTP(wBadTask, reqBadTask)
	if wBadTask.Code != http.StatusBadRequest {
		t.Fatalf("invalid task path status = %d, want 400", wBadTask.Code)
	}

	// WebSocket endpoints validate machine and user before lookup when token is valid
	reqBadMach := httptest.NewRequest(http.MethodGet, "/api/ws/terminal?machine=../etc&user=root&token="+srv.WSToken(), nil)
	wBadMach := httptest.NewRecorder()
	srv.ServeHTTP(wBadMach, reqBadMach)
	if wBadMach.Code != http.StatusBadRequest {
		t.Fatalf("invalid WS machine status = %d, want 400", wBadMach.Code)
	}
	reqLongUser := httptest.NewRequest(http.MethodGet, "/api/ws/terminal?machine=demo&user="+strings.Repeat("a", 40)+"&token="+srv.WSToken(), nil)
	wLongUser := httptest.NewRecorder()
	srv.ServeHTTP(wLongUser, reqLongUser)
	if wLongUser.Code != http.StatusBadRequest {
		t.Fatalf("overlong WS user status = %d, want 400", wLongUser.Code)
	}
	if !isValidServiceParam("nspawn-box.service") || !isValidServiceParam("systemd-nspawn@box.service") ||
		isValidServiceParam("-u") || isValidServiceParam("../evil.service") {
		t.Fatalf("unexpected isValidServiceParam results")
	}
}
