package process

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	webdav "github.com/UniClipboard/unic-plugin-webdav"
	"github.com/uniclipboard/unic/engine"
	"github.com/uniclipboard/unic/plugin"
)

const subprocessPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aDskAAAAASUVORK5CYII="

// TestMain lets this test binary re-exec itself as the real external plugin
// subprocess over stdin/stdout binary-frame RPC.
func TestMain(m *testing.M) {
	if os.Getenv("UNIC_WEBDAV_HELPER") == "1" {
		if err := plugin.Serve(webdav.New()); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type davServer struct {
	mu    sync.Mutex
	files map[string][]byte
	etags map[string]string
	seq   int
}

func newDAVServer(t *testing.T) (*davServer, *httptest.Server) {
	t.Helper()
	d := &davServer{files: map[string][]byte{}, etags: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "syncuser" || p != "syncpass" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			d.seq++
			etag := `"etag-` + hex.EncodeToString([]byte{byte(d.seq)}) + `"`
			d.files[r.URL.Path] = body
			d.etags[r.URL.Path] = etag
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			data, ok := d.files[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			etag := d.etags[r.URL.Path]
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			_, _ = w.Write(data)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return d, srv
}

func (d *davServer) set(path string, data []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seq++
	d.files[path] = bytes.Clone(data)
	d.etags[path] = `"ext-` + hex.EncodeToString([]byte{byte(d.seq)}) + `"`
}

func (d *davServer) get(path string) ([]byte, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, ok := d.files[path]
	return bytes.Clone(b), ok
}

func helperExecutable(t *testing.T) (string, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return exe, hex.EncodeToString(sum[:])
}

func startWebDAVNode(ctx context.Context, t *testing.T, exe, exeSHA, channelName string, cfg plugin.Config) (*engine.Engine, engine.Channel) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := webdav.New().Spec()
	eng, err := engine.New(ctx, engine.Options{
		DataDir: dir,
		Plugins: []engine.PluginInstance{{
			Process: &engine.PluginProcess{
				Path:   exe,
				SHA256: exeSHA,
				Spec:   spec,
				Args:   []string{"-test.run=^$"},
				Env:    []string{"UNIC_WEBDAV_HELPER=1"},
			},
			Config: cfg,
		}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		_ = eng.Stop(stopCtx)
	})

	ch, err := eng.AddChannel(ctx, engine.AddChannelRequest{
		BackendID:     engine.PluginID(spec.ID),
		RemoteContext: []byte("local:" + channelName),
		ReportedName:  channelName,
	})
	if err != nil {
		t.Fatalf("AddChannel: %v", err)
	}
	return eng, ch
}

// TestSubprocessWebDAVBidirectionalSync runs the real unic.webdav plugin
// subprocess against an in-memory mock WebDAV server over stdin/stdout RPC.
func TestSubprocessWebDAVBidirectionalSync(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	exe, exeSHA := helperExecutable(t)
	dav, srv := newDAVServer(t)

	eng, ch := startWebDAVNode(ctx, t, exe, exeSHA, "my-dav", plugin.Config{
		"endpoint":          srv.URL + "/clip",
		"username":          "syncuser",
		"password":          "syncpass",
		"channel_name":      "my-dav",
		"poll_interval_sec": 1,
	})

	// 1. Outbound text through real Engine -> RPC -> WebDAV.
	res := commitRep(ctx, t, eng, "req-text-1", engine.MimeText, []byte("hello from unic"))
	eventually(t, "outbound text completed", func() bool {
		op, err := eng.GetOperation(ctx, res.OperationID)
		return err == nil && op.Phase == engine.PhaseCompleted && len(op.Targets) == 1 && op.Targets[0].TargetID == ch.ID
	})
	docBytes, ok := dav.get("/clip/SyncClipboard.json")
	if !ok || !strings.Contains(string(docBytes), "hello from unic") {
		t.Fatalf("remote SyncClipboard.json mismatch: ok=%v body=%s", ok, docBytes)
	}

	// 2. Inbound text from WebDAV -> RPC -> Engine history.
	dav.set("/clip/SyncClipboard.json", []byte(`{"type":"Text","text":"from remote webdav","hasData":false}`))
	eventually(t, "inbound text in history", func() bool {
		return historyContainsPart(ctx, eng, engine.MimeText, []byte("from remote webdav"))
	})

	// 3. Outbound PNG image through real Engine -> RPC -> WebDAV.
	pngBytes, err := base64.StdEncoding.DecodeString(subprocessPNG)
	if err != nil {
		t.Fatal(err)
	}
	imgRes := commitRep(ctx, t, eng, "req-img-1", engine.MimePNG, pngBytes)
	eventually(t, "outbound image completed", func() bool {
		op, err := eng.GetOperation(ctx, imgRes.OperationID)
		return err == nil && op.Phase == engine.PhaseCompleted
	})
	imgDocRaw, ok := dav.get("/clip/SyncClipboard.json")
	if !ok {
		t.Fatal("missing SyncClipboard.json after image submit")
	}
	var imgDoc struct {
		Type     string `json:"type"`
		DataName string `json:"dataName"`
	}
	if err := json.Unmarshal(imgDocRaw, &imgDoc); err != nil || imgDoc.Type != "Image" || imgDoc.DataName == "" {
		t.Fatalf("unexpected image document: %s", imgDocRaw)
	}
	uploadedPNG, ok := dav.get("/clip/file/" + imgDoc.DataName)
	if !ok || !bytes.Equal(uploadedPNG, pngBytes) {
		t.Fatalf("uploaded PNG bytes mismatch: ok=%v len=%d", ok, len(uploadedPNG))
	}

	// 4. Pause channel and verify remote updates are NOT admitted.
	if _, err := eng.SetChannelEnabled(ctx, engine.SetChannelEnabledRequest{
		ID:               ch.ID,
		ExpectedRevision: ch.Revision,
		Enabled:          false,
	}); err != nil {
		t.Fatalf("SetChannelEnabled(false): %v", err)
	}
	dav.set("/clip/SyncClipboard.json", []byte(`{"type":"Text","text":"blocked while paused","hasData":false}`))
	time.Sleep(1200 * time.Millisecond)
	if historyContainsPart(ctx, eng, engine.MimeText, []byte("blocked while paused")) {
		t.Fatal("remote content should not be admitted while channel is paused")
	}
}

// TestLiveWebDAVSubprocessE2E exercises two independent Engine instances, each
// running a real unic.webdav subprocess, syncing text and PNG images through a
// real WebDAV server (such as Jianguoyun).
//
// Set UNIC_E2E_WEBDAV_ENDPOINT, UNIC_E2E_WEBDAV_USER, and UNIC_E2E_WEBDAV_PASS
// to enable. Credentials are never logged.
func TestLiveWebDAVSubprocessE2E(t *testing.T) {
	baseEndpoint := strings.TrimSpace(os.Getenv("UNIC_E2E_WEBDAV_ENDPOINT"))
	user := os.Getenv("UNIC_E2E_WEBDAV_USER")
	pass := os.Getenv("UNIC_E2E_WEBDAV_PASS")
	if baseEndpoint == "" {
		t.Skip("set UNIC_E2E_WEBDAV_ENDPOINT (and optional USER/PASS) to run live WebDAV E2E")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	runFolder := "unic-webdav-e2e-" + hex.EncodeToString(sha256.New().Sum([]byte(time.Now().UTC().Format(time.RFC3339Nano)))[:6])
	endpoint := strings.TrimRight(baseEndpoint, "/") + "/" + runFolder + "/"
	liveReq := func(method, targetURL string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, targetURL, http.NoBody)
		if err != nil {
			t.Fatalf("new request %s: %v", method, err)
		}
		if user != "" || pass != "" {
			req.SetBasicAuth(user, pass)
		}
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("live %s failed: %v", method, err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := liveReq("MKCOL", endpoint); code != http.StatusCreated && code != http.StatusOK && code != http.StatusNoContent && code != http.StatusMethodNotAllowed {
		t.Fatalf("MKCOL test directory failed with HTTP %d", code)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		req, err := http.NewRequestWithContext(cleanCtx, http.MethodDelete, endpoint, http.NoBody)
		if err != nil {
			return
		}
		if user != "" || pass != "" {
			req.SetBasicAuth(user, pass)
		}
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}
	})

	exe, exeSHA := helperExecutable(t)
	liveCfg := plugin.Config{
		"endpoint":            endpoint,
		"username":            user,
		"password":            pass,
		"channel_name":        "live-dav",
		"poll_interval_sec":   2,
		"request_timeout_sec": 20,
	}
	nodeA, chA := startWebDAVNode(ctx, t, exe, exeSHA, "live-dav", liveCfg)
	nodeB, chB := startWebDAVNode(ctx, t, exe, exeSHA, "live-dav", liveCfg)

	// 1. Node A -> real WebDAV -> Node B (text).
	t0 := time.Now()
	syntheticText := "unic-live-webdav-text-" + runFolder
	textRes := commitRep(ctx, t, nodeA, "live-text-1", engine.MimeText, []byte(syntheticText))
	eventuallyLive(t, "nodeA text upload completed", func() bool {
		op, err := nodeA.GetOperation(ctx, textRes.OperationID)
		return err == nil && op.Phase == engine.PhaseCompleted && len(op.Targets) == 1 && op.Targets[0].TargetID == chA.ID
	})
	t.Logf("nodeA outbound text upload: %dms", time.Since(t0).Milliseconds())

	eventuallyLive(t, "nodeB received text from real WebDAV", func() bool {
		return historyContainsPart(ctx, nodeB, engine.MimeText, []byte(syntheticText))
	})
	t.Logf("nodeA -> nodeB text end-to-end: %dms", time.Since(t0).Milliseconds())

	// 2. Node B -> real WebDAV -> Node A (PNG image).
	t1 := time.Now()
	pngBytes, err := base64.StdEncoding.DecodeString(subprocessPNG)
	if err != nil {
		t.Fatal(err)
	}
	imgRes := commitRep(ctx, t, nodeB, "live-img-1", engine.MimePNG, pngBytes)
	eventuallyLive(t, "nodeB image upload completed", func() bool {
		op, err := nodeB.GetOperation(ctx, imgRes.OperationID)
		return err == nil && op.Phase == engine.PhaseCompleted && len(op.Targets) == 1 && op.Targets[0].TargetID == chB.ID
	})
	t.Logf("nodeB outbound PNG upload: %dms", time.Since(t1).Milliseconds())

	eventuallyLive(t, "nodeA received PNG from real WebDAV", func() bool {
		return historyContainsPart(ctx, nodeA, engine.MimePNG, pngBytes)
	})
	t.Logf("nodeB -> nodeA PNG end-to-end (active): %dms", time.Since(t1).Milliseconds())

	// 3. Echo suppression check on nodeA.
	time.Sleep(1200 * time.Millisecond)
	pageA, err := nodeA.ListHistory(ctx, engine.ListHistoryRequest{Limit: 10})
	if err != nil {
		t.Fatalf("nodeA ListHistory: %v", err)
	}
	if len(pageA.Items) != 2 {
		t.Fatalf("expected 2 history items on nodeA (no echo duplicates), got %d", len(pageA.Items))
	}
}

func commitRep(ctx context.Context, t *testing.T, eng *engine.Engine, reqID, mimeType string, data []byte) engine.SubmissionResult {
	t.Helper()
	h, err := eng.ImportContent(ctx, engine.ContentInput{
		Representations: []engine.RepresentationInput{{
			MIME:   mimeType,
			Size:   int64(len(data)),
			Reader: bytes.NewReader(data),
		}},
	})
	if err != nil {
		t.Fatalf("ImportContent: %v", err)
	}
	defer func() { _ = eng.ReleaseContent(ctx, h.LeaseID) }()
	res, err := eng.CommitContent(ctx, engine.CommitRequest{
		RequestID: engine.RequestID(reqID),
		LeaseID:   h.LeaseID,
	})
	if err != nil {
		t.Fatalf("CommitContent: %v", err)
	}
	return res
}

func historyContainsPart(ctx context.Context, eng *engine.Engine, mimeType string, want []byte) bool {
	page, err := eng.ListHistory(ctx, engine.ListHistoryRequest{Limit: 20})
	if err != nil {
		return false
	}
	for _, item := range page.Items {
		h, err := eng.RetainHistoryContent(ctx, item.ID)
		if err != nil {
			continue
		}
		for _, p := range h.Content.Parts {
			if p.MIME != mimeType {
				continue
			}
			rc, err := eng.ReadContent(ctx, h.LeaseID, p.ID)
			if err != nil {
				continue
			}
			body, _ := io.ReadAll(rc)
			_ = rc.Close()
			if bytes.Equal(body, want) {
				_ = eng.ReleaseContent(ctx, h.LeaseID)
				return true
			}
		}
		_ = eng.ReleaseContent(ctx, h.LeaseID)
	}
	return false
}

func eventually(t *testing.T, label string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", label)
}

func eventuallyLive(t *testing.T, label string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", label)
}
