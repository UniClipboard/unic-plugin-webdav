package webdav

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uniclipboard/unic/plugin"
	"github.com/uniclipboard/unic/plugin/settings"
)

// tinyPNG is a valid 1x1 transparent PNG.
const tinyPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aDskAAAAASUVORK5CYII="

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(tinyPNGBase64)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// mockDAV is a thread-safe in-memory WebDAV server supporting Basic Auth,
// MKCOL, PUT, GET, and ETag / If-None-Match.
type mockDAV struct {
	mu       sync.Mutex
	user     string
	pass     string
	dirs     map[string]bool
	files    map[string][]byte
	etags    map[string]string
	seq      int
	putCount int
}

func newMockDAV(t *testing.T, user, pass string) (*mockDAV, *httptest.Server) {
	t.Helper()
	m := &mockDAV{
		user:  user,
		pass:  pass,
		dirs:  map[string]bool{"/": true},
		files: map[string][]byte{},
		etags: map[string]string{},
	}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return m, srv
}

func (m *mockDAV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if m.user != "" || m.pass != "" {
		u, p, ok := r.BasicAuth()
		if !ok || u != m.user || p != m.pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="webdav"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	switch r.Method {
	case "MKCOL":
		dir := strings.TrimSuffix(r.URL.Path, "/")
		if m.dirs[dir] {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		m.dirs[dir] = true
		w.WriteHeader(http.StatusCreated)
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		m.seq++
		etag := `"v` + hex.EncodeToString([]byte{byte(m.seq)}) + `"`
		m.files[r.URL.Path] = body
		m.etags[r.URL.Path] = etag
		m.putCount++
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		data, ok := m.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		etag := m.etags[r.URL.Path]
		if inm := r.Header.Get("If-None-Match"); inm != "" && inm == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (m *mockDAV) setFile(path string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	m.files[path] = bytes.Clone(data)
	m.etags[path] = `"ext-` + hex.EncodeToString([]byte{byte(m.seq)}) + `"`
}

func (m *mockDAV) getFile(path string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[path]
	return bytes.Clone(b), ok
}

func TestSchemaMatchesGeneratorAndManifest(t *testing.T) {
	generated, err := settings.Generate[Config]()
	if err != nil {
		t.Fatalf("generate schema: %v", err)
	}
	if !bytes.Equal(bytes.TrimSpace(schemaJSON), bytes.TrimSpace(generated)) {
		t.Fatal("settings.schema.json is out of sync with Config; run go generate ./...")
	}
	specTOML, err := os.ReadFile("spec.toml")
	if err != nil {
		t.Fatalf("read spec.toml: %v", err)
	}
	p := &Plugin{}
	wantHash := p.Spec().SettingsSHA256
	if !strings.Contains(string(specTOML), `settings_sha256 = "`+wantHash+`"`) {
		t.Fatalf("spec.toml settings_sha256 does not match embedded schema hash %s", wantHash)
	}
}

func TestInitValidation(t *testing.T) {
	p := &Plugin{}
	ctx := context.Background()

	cases := []struct {
		name string
		cfg  plugin.Config
		want error
	}{
		{"nil config", nil, plugin.ErrInvalidConfig},
		{"missing endpoint", plugin.Config{}, plugin.ErrInvalidConfig},
		{"unknown key", plugin.Config{"endpoint": "https://dav.example.com/clip", "extra": true}, plugin.ErrInvalidConfig},
		{"non-loopback http blocked by default", plugin.Config{"endpoint": "http://dav.example.com/clip"}, plugin.ErrInvalidConfig},
		{"non-loopback http allowed explicitly", plugin.Config{"endpoint": "http://dav.example.com/clip", "allow_insecure_http": true}, nil},
		{"loopback http allowed", plugin.Config{"endpoint": "http://127.0.0.1:8080/dav"}, nil},
		{"https valid with defaults", plugin.Config{"endpoint": "https://dav.example.com/clip", "username": "alice", "password": "secret"}, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := p.Init(ctx, nil, tc.cfg)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Init() = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestParseSyncDocument(t *testing.T) {
	t.Run("v3 text", func(t *testing.T) {
		doc, err := parseSyncDocument([]byte(`{"type":"Text","text":"hello","hasData":false}`))
		if err != nil || doc.kind != docTypeText || doc.text != "hello" || doc.dataName != "" {
			t.Fatalf("unexpected doc=%+v err=%v", doc, err)
		}
	})
	t.Run("v2 legacy text", func(t *testing.T) {
		doc, err := parseSyncDocument([]byte(`{"Type":"Text","Clipboard":"legacy","File":""}`))
		if err != nil || doc.kind != docTypeText || doc.text != "legacy" {
			t.Fatalf("unexpected doc=%+v err=%v", doc, err)
		}
	})
	t.Run("v3 image", func(t *testing.T) {
		sum := sha256.Sum256([]byte("img"))
		raw, _ := json.Marshal(syncDocument{
			Type:             docTypeImage,
			Text:             "a.png",
			HasData:          true,
			DataName:         "a.png",
			TransferDataHash: strings.ToUpper(hex.EncodeToString(sum[:])),
		})
		doc, err := parseSyncDocument(raw)
		if err != nil || doc.kind != docTypeImage || doc.dataName != "a.png" {
			t.Fatalf("unexpected doc=%+v err=%v", doc, err)
		}
		if err := verifyOptionalSHA256([]byte("img"), doc.dataHash); err != nil {
			t.Fatalf("expected valid hash: %v", err)
		}
		if err := verifyOptionalSHA256([]byte("tampered"), doc.dataHash); !errors.Is(err, errHashMismatch) {
			t.Fatalf("expected hash mismatch, got %v", err)
		}
	})
	t.Run("rejects path traversal", func(t *testing.T) {
		if _, err := parseSyncDocument([]byte(`{"type":"Image","hasData":true,"dataName":"../secret.png"}`)); !errors.Is(err, errInvalidDoc) {
			t.Fatalf("expected errInvalidDoc, got %v", err)
		}
	})
	t.Run("rejects unsupported group", func(t *testing.T) {
		if _, err := parseSyncDocument([]byte(`{"type":"Group","hasData":true,"dataName":"g.zip"}`)); !errors.Is(err, errUnsupportedDoc) {
			t.Fatalf("expected errUnsupportedDoc, got %v", err)
		}
	})
}

type fakeReceiver struct {
	mu       sync.Mutex
	channels map[string]string // remoteContext -> channelID
	allowed  bool
	got      []plugin.Received
}

func (f *fakeReceiver) ResolveChannel(_ context.Context, remoteContext []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.channels[string(remoteContext)], nil
}

func (f *fakeReceiver) AuthorizeChannel(_ context.Context, _, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.allowed, nil
}

func (f *fakeReceiver) Receive(_ context.Context, _ string, r plugin.Received) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, r)
	return nil
}

func (f *fakeReceiver) received() []plugin.Received {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]plugin.Received, len(f.got))
	copy(out, f.got)
	return out
}

type fakeSyncHost struct {
	mu      sync.Mutex
	reports map[string]plugin.SyncState
}

func (h *fakeSyncHost) Register(targets []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reports == nil {
		h.reports = map[string]plugin.SyncState{}
	}
	for _, t := range targets {
		h.reports[t] = plugin.SyncQueued
	}
	return nil
}

func (h *fakeSyncHost) Report(target string, state plugin.SyncState, _ error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reports[target] = state
}

func (h *fakeSyncHost) state(target string) plugin.SyncState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reports[target]
}

func TestInProcessBidirectionalAndEchoSuppression(t *testing.T) {
	dav, srv := newMockDAV(t, "alice", "s3cr3t")
	p := &Plugin{testPollInterval: 20 * time.Millisecond}
	ctx := context.Background()
	if err := p.Init(ctx, nil, plugin.Config{
		"endpoint": srv.URL + "/dav",
		"username": "alice",
		"password": "s3cr3t",
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	rcv := &fakeReceiver{
		channels: map[string]string{"local:webdav": "ch-1"},
		allowed:  true,
	}
	p.SetReceiver(rcv)
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })

	// 1. Outbound text upload.
	host := &fakeSyncHost{}
	queued, err := p.Submit(ctx, plugin.SyncView{
		ID:      "tx-1",
		Targets: []string{"ch-1"},
		Parts: []plugin.SyncPart{{
			MIME: mimeTextPlain,
			Size: 11,
			Open: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader("hello world")), nil
			},
		}},
	}, host)
	if err != nil || !queued {
		t.Fatalf("Submit: queued=%v err=%v", queued, err)
	}
	waitFor(t, "outbound text sent", func() bool { return host.state("ch-1") == plugin.SyncSent })

	rawDoc, ok := dav.getFile("/dav/SyncClipboard.json")
	if !ok || !strings.Contains(string(rawDoc), `"hello world"`) {
		t.Fatalf("unexpected remote doc: ok=%v body=%s", ok, rawDoc)
	}

	// 2. Echo suppression: polling must NOT echo back our own upload.
	time.Sleep(80 * time.Millisecond)
	if got := rcv.received(); len(got) != 0 {
		t.Fatalf("expected echo suppression, got %d receives", len(got))
	}

	// 3. Inbound PNG image from another client.
	img := tinyPNG(t)
	imgDoc, imgName := makeImageDocument(img)
	dav.setFile("/dav/file/"+imgName, img)
	imgDocBytes, _ := json.Marshal(imgDoc)
	dav.setFile("/dav/SyncClipboard.json", imgDocBytes)

	waitFor(t, "inbound image received", func() bool {
		got := rcv.received()
		return len(got) == 1 && len(got[0].Parts) == 1 && got[0].Parts[0].MIME == mimeImagePNG && bytes.Equal(got[0].Parts[0].Data, img)
	})
}

func waitFor(t *testing.T, label string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", label)
}

func TestLazyMKCOLSkipsRedundantRoundTrips(t *testing.T) {
	var (
		mu         sync.Mutex
		dirExists  bool
		mkcolCount int
		files      = map[string][]byte{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "MKCOL":
			mkcolCount++
			dirExists = true
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			if strings.HasPrefix(r.URL.Path, "/dav/file/") && !dirExists {
				w.WriteHeader(http.StatusConflict)
				return
			}
			b, _ := io.ReadAll(r.Body)
			files[r.URL.Path] = b
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	client, err := newDAVClient(srv.URL+"/dav", "", "", true, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := putFileWithLazyDir(ctx, client, "a.png", mimeImagePNG, []byte("one")); err != nil {
		t.Fatalf("first upload: %v", err)
	}
	if err := putFileWithLazyDir(ctx, client, "b.png", mimeImagePNG, []byte("two")); err != nil {
		t.Fatalf("second upload: %v", err)
	}
	mu.Lock()
	gotMKCOL := mkcolCount
	mu.Unlock()
	if gotMKCOL != 1 {
		t.Fatalf("expected exactly 1 MKCOL across 2 uploads, got %d", gotMKCOL)
	}
}

func TestAdaptivePollingAndRateLimitBackoff(t *testing.T) {
	p := &Plugin{}
	p.cfg.PollIntervalSec = 3
	now := time.Now()

	if got := p.nextPollDelay(now); got != 3*time.Second {
		t.Fatalf("idle delay = %v, want 3s", got)
	}
	p.stateMu.Lock()
	p.lastActiveAt = now.Add(-5 * time.Second)
	p.stateMu.Unlock()
	if got := p.nextPollDelay(now); got != activePollInterval {
		t.Fatalf("active delay = %v, want %v", got, activePollInterval)
	}
	p.noteRateLimit(&rateLimitError{retryAfter: 12 * time.Second})
	if got := p.nextPollDelay(now); got < 11*time.Second || got > 13*time.Second {
		t.Fatalf("rate-limited delay = %v, want ~12s", got)
	}
}

func TestJianguoyunRootNormalization(t *testing.T) {
	c1, err := newDAVClient("https://dav.jianguoyun.com/dav/", "u", "p", false, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got := c1.baseURL.Path; got != "/dav/SyncClipboard/" {
		t.Fatalf("bare jianguoyun path = %q, want /dav/SyncClipboard/", got)
	}
	c2, err := newDAVClient("https://dav.jianguoyun.com/dav/custom", "u", "p", false, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got := c2.baseURL.Path; got != "/dav/custom/" {
		t.Fatalf("custom jianguoyun path = %q, want /dav/custom/", got)
	}
}

func TestPutDocCreatesMissingBaseDir(t *testing.T) {
	var (
		mu       sync.Mutex
		baseMade bool
		files    = map[string][]byte{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "MKCOL":
			if r.URL.Path == "/dav/SyncClipboard/" {
				baseMade = true
				w.WriteHeader(http.StatusCreated)
				return
			}
			w.WriteHeader(http.StatusConflict)
		case http.MethodPut:
			if !baseMade {
				w.WriteHeader(http.StatusConflict)
				return
			}
			b, _ := io.ReadAll(r.Body)
			files[r.URL.Path] = b
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	client, err := newDAVClient(srv.URL+"/dav/SyncClipboard", "", "", true, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := putDocWithLazyDir(context.Background(), client, []byte(`{"type":"Text","text":"ok","hasData":false}`)); err != nil {
		t.Fatalf("putDocWithLazyDir: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !baseMade || len(files["/dav/SyncClipboard/SyncClipboard.json"]) == 0 {
		t.Fatalf("expected base dir created and document uploaded: baseMade=%v files=%v", baseMade, files)
	}
}
