package webdav

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/uniclipboard/unic/plugin"
	"github.com/uniclipboard/unic/plugin/settings"
)

//go:embed settings.schema.json
var schemaJSON []byte

const (
	// ID is the immutable plugin implementation identifier.
	ID = "unic.webdav"
	// Version is the semantic version matching spec.toml.
	Version = "0.1.1"

	activePollInterval = 500 * time.Millisecond
	activePollWindow   = 30 * time.Second
	maxRateBackoff     = 60 * time.Second
)

// New constructs a new WebDAV sync backend plugin instance.
func New() *Plugin { return &Plugin{} }

// Plugin implements an external-channel WebDAV sync backend.
type Plugin struct {
	mu       sync.Mutex
	cfg      Config
	client   *davClient
	host     plugin.Host
	receiver plugin.Receiver

	runCtx   context.Context
	cancel   context.CancelFunc
	wakePoll chan struct{}
	wg       sync.WaitGroup

	// uploadMu serializes outbound uploads without blocking or being blocked by polling.
	uploadMu sync.Mutex

	// stateMu protects only in-memory sync state and is never held during network I/O.
	stateMu        sync.Mutex
	lastETag       string
	lastViewHash   string
	lastActiveAt   time.Time
	rateLimitUntil time.Time

	// testPollInterval overrides adaptive polling in unit tests when > 0.
	testPollInterval time.Duration
}

// Spec returns the immutable plugin specification matching spec.toml.
func (*Plugin) Spec() plugin.Spec {
	digest := sha256.Sum256(schemaJSON)
	return plugin.Spec{
		ID:               ID,
		Version:          Version,
		APIVersion:       1,
		SettingsSHA256:   hex.EncodeToString(digest[:]),
		Capabilities:     []string{plugin.CapSyncBackend},
		TransportKind:    plugin.TransportObjectStore,
		ExternalChannels: true,
	}
}

// Init validates the configuration against the embedded schema without making
// any network calls.
func (p *Plugin) Init(_ context.Context, host plugin.Host, cfg plugin.Config) error {
	if cfg == nil {
		return plugin.ErrInvalidConfig
	}
	def, err := settings.Parse(schemaJSON)
	if err != nil {
		return plugin.ErrInvalidConfig
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return plugin.ErrInvalidConfig
	}
	normalized, err := def.Normalize(raw)
	if err != nil {
		return plugin.ErrInvalidConfig
	}
	var next Config
	if err := json.Unmarshal(normalized, &next); err != nil {
		return plugin.ErrInvalidConfig
	}
	next.ChannelName = strings.TrimSpace(next.ChannelName)
	if next.ChannelName == "" {
		return plugin.ErrInvalidConfig
	}
	timeout := time.Duration(next.RequestTimeoutSec) * time.Second
	client, err := newDAVClient(next.Endpoint, next.Username, next.Password, next.AllowInsecureHTTP, timeout)
	if err != nil {
		return plugin.ErrInvalidConfig
	}

	p.mu.Lock()
	p.cfg = next
	p.client = client
	p.host = host
	p.mu.Unlock()
	return nil
}

// SetReceiver receives the Engine's inbound channel receiver before Start.
func (p *Plugin) SetReceiver(r plugin.Receiver) {
	p.mu.Lock()
	p.receiver = r
	p.mu.Unlock()
}

// Start launches the background WebDAV polling loop.
func (p *Plugin) Start(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.runCtx = ctx
	p.cancel = cancel
	p.wakePoll = make(chan struct{}, 1)
	p.wg.Go(func() {
		p.pollLoop(ctx, p.wakePoll)
	})
	return nil
}

// Close stops background polling and waits for in-flight work to finish.
func (p *Plugin) Close(ctx context.Context) error {
	p.mu.Lock()
	cancel := p.cancel
	p.cancel = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Submit queues an outbound clipboard view for upload to WebDAV.
func (p *Plugin) Submit(ctx context.Context, view plugin.SyncView, host plugin.SyncHost) (bool, error) {
	if len(view.Targets) == 0 {
		return false, nil
	}
	mimeType, data, ok, err := readSupportedPart(ctx, view.Parts)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	targets := slices.Clone(view.Targets)
	if err := host.Register(targets); err != nil {
		return false, err
	}

	p.mu.Lock()
	runCtx := p.runCtx
	client := p.client
	p.mu.Unlock()
	if runCtx == nil || client == nil {
		reportAll(host, targets, plugin.SyncFailed, errors.New("not started"))
		return true, nil
	}

	p.wg.Go(func() {
		p.uploadAndReport(runCtx, client, targets, host, mimeType, data)
	})
	return true, nil
}

func (p *Plugin) uploadAndReport(ctx context.Context, client *davClient, targets []string, host plugin.SyncHost, mimeType string, data []byte) {
	reportAll(host, targets, plugin.SyncSending, nil)
	err := p.publish(ctx, client, mimeType, data)
	if err != nil {
		p.noteRateLimit(err)
		reportAll(host, targets, plugin.SyncFailed, err)
		return
	}
	p.markActive()
	reportAll(host, targets, plugin.SyncSent, nil)
}

func (p *Plugin) publish(ctx context.Context, client *davClient, mimeType string, data []byte) error {
	p.uploadMu.Lock()
	defer p.uploadMu.Unlock()

	var doc syncDocument
	switch mimeType {
	case mimeTextPlain:
		if !utf8.Valid(data) {
			return plugin.ErrInvalidArgument
		}
		doc = makeTextDocument(string(data))
	case mimeImagePNG:
		var name string
		doc, name = makeImageDocument(data)
		if err := putFileWithLazyDir(ctx, client, name, mimeImagePNG, data); err != nil {
			return err
		}
	default:
		return plugin.ErrInvalidArgument
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	viewHash := hex.EncodeToString(sum[:])

	// Record viewHash before PUT so a concurrent poll cannot echo this upload
	// back into Engine even if it reads SyncClipboard.json mid-flight.
	p.stateMu.Lock()
	p.lastViewHash = viewHash
	p.stateMu.Unlock()

	etag, err := putDocWithLazyDir(ctx, client, raw)
	if err != nil {
		return err
	}
	p.stateMu.Lock()
	if p.lastViewHash == viewHash && etag != "" {
		p.lastETag = etag
	}
	p.stateMu.Unlock()
	return nil
}

// putDocWithLazyDir uploads SyncClipboard.json directly, creating the base
// WebDAV directory via MKCOL only if the server reports it is missing.
func putDocWithLazyDir(ctx context.Context, client *davClient, raw []byte) (string, error) {
	etag, err := client.put(ctx, docPath, "application/json", raw)
	if !errors.Is(err, errDirMissing) {
		return etag, err
	}
	if err := client.ensureDir(ctx, ""); err != nil {
		return "", err
	}
	return client.put(ctx, docPath, "application/json", raw)
}

// putFileWithLazyDir uploads directly to file/<name> to avoid an extra MKCOL
// RTT on every image, falling back to MKCOL (base dir and/or file/) + retry
// only when a parent collection is missing.
func putFileWithLazyDir(ctx context.Context, client *davClient, name, contentType string, data []byte) error {
	target := fileDirPath + "/" + name
	_, err := client.put(ctx, target, contentType, data)
	if !errors.Is(err, errDirMissing) {
		return err
	}
	if err := client.ensureDir(ctx, fileDirPath); err != nil {
		if !errors.Is(err, errDirMissing) {
			return err
		}
		if err := client.ensureDir(ctx, ""); err != nil {
			return err
		}
		if err := client.ensureDir(ctx, fileDirPath); err != nil {
			return err
		}
	}
	_, err = client.put(ctx, target, contentType, data)
	return err
}

func (p *Plugin) pollLoop(ctx context.Context, wake <-chan struct{}) {
	p.pollOnce(ctx)
	timer := time.NewTimer(p.nextPollDelay(time.Now()))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			resetTimer(timer, p.nextPollDelay(time.Now()))
		case <-timer.C:
			p.pollOnce(ctx)
			timer.Reset(p.nextPollDelay(time.Now()))
		}
	}
}

func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

func (p *Plugin) nextPollDelay(now time.Time) time.Duration {
	p.mu.Lock()
	base := time.Duration(p.cfg.PollIntervalSec) * time.Second
	override := p.testPollInterval
	p.mu.Unlock()

	if override > 0 {
		return override
	}
	if base <= 0 {
		base = 3 * time.Second
	}

	p.stateMu.Lock()
	rateUntil := p.rateLimitUntil
	activeAt := p.lastActiveAt
	p.stateMu.Unlock()

	if now.Before(rateUntil) {
		return rateUntil.Sub(now)
	}
	if !activeAt.IsZero() && now.Sub(activeAt) < activePollWindow && activePollInterval < base {
		return activePollInterval
	}
	return base
}

func (p *Plugin) markActive() {
	p.stateMu.Lock()
	p.lastActiveAt = time.Now()
	p.stateMu.Unlock()

	p.mu.Lock()
	wake := p.wakePoll
	p.mu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func (p *Plugin) noteRateLimit(err error) {
	var rl *rateLimitError
	if !errors.As(err, &rl) {
		return
	}
	p.mu.Lock()
	base := time.Duration(p.cfg.PollIntervalSec) * time.Second
	p.mu.Unlock()
	backoff := max(rl.retryAfter, base*2)
	if backoff <= 0 {
		backoff = 6 * time.Second
	}
	if backoff > maxRateBackoff {
		backoff = maxRateBackoff
	}
	p.stateMu.Lock()
	p.rateLimitUntil = time.Now().Add(backoff)
	p.stateMu.Unlock()
}

func (p *Plugin) pollOnce(ctx context.Context) {
	p.mu.Lock()
	client := p.client
	receiver := p.receiver
	channelName := p.cfg.ChannelName
	p.mu.Unlock()
	if client == nil || receiver == nil {
		return
	}

	channelID, ok := resolveAuthorizedChannel(ctx, receiver, channelName)
	if !ok {
		return
	}

	p.stateMu.Lock()
	etagIn := p.lastETag
	p.stateMu.Unlock()

	raw, etag, err := client.get(ctx, docPath, etagIn, maxDocBytes)
	if err != nil {
		p.noteRateLimit(err)
		return
	}

	doc, err := parseSyncDocument(raw)
	if err != nil {
		p.recordETag(etag)
		return
	}

	p.stateMu.Lock()
	seen := doc.viewHash == p.lastViewHash
	if seen && etag != "" {
		p.lastETag = etag
	}
	p.stateMu.Unlock()
	if seen {
		return
	}

	part, ok := fetchInboundPart(ctx, client, receiver, channelID, doc)
	if !ok {
		p.recordSeen(etag, doc.viewHash)
		return
	}

	// Engine owns admission, deduplication, and history persistence; on decline
	// the backend must drop the item without retrying.
	_ = receiver.Receive(ctx, channelID, plugin.Received{
		Transfer: "webdav-" + doc.viewHash[:24],
		View:     doc.viewHash,
		Parts:    []plugin.ReceivedPart{part},
	})
	p.recordSeen(etag, doc.viewHash)
	p.markActive()
}

func (p *Plugin) recordETag(etag string) {
	if etag == "" {
		return
	}
	p.stateMu.Lock()
	p.lastETag = etag
	p.stateMu.Unlock()
}

func (p *Plugin) recordSeen(etag, viewHash string) {
	p.stateMu.Lock()
	if etag != "" {
		p.lastETag = etag
	}
	p.lastViewHash = viewHash
	p.stateMu.Unlock()
}

func resolveAuthorizedChannel(ctx context.Context, receiver plugin.Receiver, channelName string) (string, bool) {
	resolver, ok := receiver.(plugin.ChannelResolver)
	if !ok {
		return "", false
	}
	channelID, err := resolver.ResolveChannel(ctx, []byte("local:"+channelName))
	if err != nil || channelID == "" {
		return "", false
	}
	if auth, ok := receiver.(plugin.ChannelAuthorizer); ok {
		allowed, err := auth.AuthorizeChannel(ctx, channelID, "")
		if err != nil || !allowed {
			return "", false
		}
	}
	return channelID, true
}

func fetchInboundPart(ctx context.Context, client *davClient, receiver plugin.Receiver, channelID string, doc normalizedDoc) (plugin.ReceivedPart, bool) {
	mimeType := mimeTextPlain
	if doc.kind == docTypeImage {
		mimeType = mimeImagePNG
	}
	if auth, ok := receiver.(plugin.ChannelAuthorizer); ok {
		allowed, err := auth.AuthorizeChannel(ctx, channelID, mimeType)
		if err != nil || !allowed {
			return plugin.ReceivedPart{}, false
		}
	}
	if doc.dataName == "" {
		return plugin.ReceivedPart{MIME: mimeTextPlain, Data: []byte(doc.text)}, true
	}
	data, _, err := client.get(ctx, fileDirPath+"/"+doc.dataName, "", maxPayloadBytes)
	if err != nil || len(data) == 0 {
		return plugin.ReceivedPart{}, false
	}
	if err := verifyOptionalSHA256(data, doc.dataHash); err != nil {
		return plugin.ReceivedPart{}, false
	}
	if mimeType == mimeTextPlain && !utf8.Valid(data) {
		return plugin.ReceivedPart{}, false
	}
	return plugin.ReceivedPart{MIME: mimeType, Data: data}, true
}

func readSupportedPart(ctx context.Context, parts []plugin.SyncPart) (string, []byte, bool, error) {
	var selected *plugin.SyncPart
	for i := range parts {
		sp := &parts[i]
		if sp.File {
			continue
		}
		if sp.MIME == mimeTextPlain {
			selected = sp
			break
		}
		if sp.MIME == mimeImagePNG && selected == nil {
			selected = sp
		}
	}
	if selected == nil {
		return "", nil, false, nil
	}
	rc, err := selected.Open(ctx)
	if err != nil {
		return "", nil, false, err
	}
	defer func() { _ = rc.Close() }()
	data, err := readBounded(rc, maxPayloadBytes)
	if err != nil {
		return "", nil, false, err
	}
	if len(data) == 0 {
		return "", nil, false, nil
	}
	return selected.MIME, data, true, nil
}

func reportAll(host plugin.SyncHost, targets []string, state plugin.SyncState, cause error) {
	for _, t := range targets {
		host.Report(t, state, cause)
	}
}
