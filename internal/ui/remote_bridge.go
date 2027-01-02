package ui

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"dorothy/internal/model"
)

const (
	defaultProbeTimeout      = 600 * time.Millisecond
	defaultReconnectInterval = 150 * time.Millisecond
	defaultRemoteHTTPTimeout = 30 * time.Second
)

// RemoteBridgeError represents a structured HTTP error returned by a remote local Core.
type RemoteBridgeError struct {
	StatusCode int
	Code       string
	Message    string
	Details    any
}

func (e *RemoteBridgeError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("core ipc (%d %s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("core ipc (%d): %s", e.StatusCode, e.Message)
}

// ProbeLocalCore checks whether a healthy Dorothy Core is already serving dataDir
// on localhost 127.0.0.1. It never spawns a Core and returns (info, false, nil)
// when no healthy Core is reachable.
func ProbeLocalCore(ctx context.Context, dataDir string) (model.IPCInfo, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ipcPath := filepath.Join(filepath.Clean(dataDir), "ipc.json")
	raw, err := os.ReadFile(ipcPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return model.IPCInfo{}, false, nil
		}
		return model.IPCInfo{}, false, err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var info model.IPCInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return model.IPCInfo{}, false, nil
	}
	u, err := validateLoopbackAddr(info.Addr)
	if err != nil {
		return model.IPCInfo{}, false, nil
	}

	// If DOROTHY_OWNER_TOKEN matches the running listener port (and process is not restricted),
	// prefer it so owner desktop/CLI terminals inherit owner permissions safely.
	if !isRestrictedProcess() {
		if port, tok, ok := parseOwnerTokenEnv(); ok && port == u.Port() {
			info.Token = tok
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()

	client := newLoopbackHTTPClient(defaultProbeTimeout)
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(info.Addr, "/")+"/v1/health", nil)
	if err != nil {
		return model.IPCInfo{}, false, nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return model.IPCInfo{}, false, nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return model.IPCInfo{}, false, nil
	}
	var health struct {
		OK         bool   `json:"ok"`
		PID        int    `json:"pid"`
		InstanceID string `json:"instance_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&health); err != nil || !health.OK {
		return model.IPCInfo{}, false, nil
	}
	if health.InstanceID != "" {
		info.InstanceID = health.InstanceID
	}
	if health.PID > 0 {
		info.PID = health.PID
	}
	return info, true, nil
}

func validateLoopbackAddr(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("non-loopback or invalid Core address %q", raw)
	}
	return u, nil
}

func isRestrictedProcess() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(model.RestrictedCallerEnv)))
	return v == "1" || v == "true" || v == "yes"
}

func parseOwnerTokenEnv() (port, token string, ok bool) {
	raw := strings.TrimSpace(os.Getenv(model.LocalOwnerTokenEnv))
	if raw == "" {
		return "", "", false
	}
	p, t, sep := strings.Cut(raw, ".")
	if !sep || p == "" || len(t) != 64 {
		return "", "", false
	}
	return p, t, true
}

func newLoopbackHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if timeout == 0 {
		transport.ResponseHeaderTimeout = 3 * time.Second
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// RemoteBridgeOptions configures a localhost HTTP/SSE CoreBridge attached to an
// existing Dorothy Core process (V2-45, V2-47, V2-49).
type RemoteBridgeOptions struct {
	DataDir           string
	Addr              string
	Token             string
	ClientID          string
	Kind              model.ClientKind
	BranchRef         string
	WorkspaceID       string
	SegmentID         string
	Notifiable        *bool
	ReconnectInterval time.Duration
}

// RemoteBridge implements CoreBridge over localhost HTTP IPC and SSE cursor catch-up.
// Closing RemoteBridge detaches only this client session and never stops Core (V2-45, V2-49).
type RemoteBridge struct {
	opts         RemoteBridgeOptions
	httpClient   *http.Client
	streamClient *http.Client

	mu           sync.RWMutex
	addr         string
	token        string
	clientID     string
	instanceID   string
	lastEventSeq uint64
	connected    bool
	attachInfo   model.ClientAttachResponse
	lastSnap     model.StateSnapshot
	viewTokens   map[string]string // grant_id -> scoped view bearer token

	closeOnce sync.Once

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	subMu       sync.RWMutex
	subsClosed  bool
	nextSubID   uint64
	subscribers map[uint64]chan model.Event
}

// NewRemoteBridge connects to a running local Core, attaches a client session,
// hydrates the initial snapshot, and starts the cursor-based SSE reconnect loop.
func NewRemoteBridge(ctx context.Context, opts RemoteBridgeOptions) (*RemoteBridge, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	addr := strings.TrimRight(strings.TrimSpace(opts.Addr), "/")
	token := strings.TrimSpace(opts.Token)
	if addr == "" || token == "" {
		if strings.TrimSpace(opts.DataDir) == "" {
			return nil, errors.New("ui: RemoteBridge requires DataDir or explicit Addr and Token")
		}
		info, ok, err := ProbeLocalCore(ctx, opts.DataDir)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("ui: no healthy local Dorothy Core found")
		}
		addr = strings.TrimRight(strings.TrimSpace(info.Addr), "/")
		token = strings.TrimSpace(info.Token)
	}
	if _, err := validateLoopbackAddr(addr); err != nil {
		return nil, err
	}
	if opts.Kind == "" {
		opts.Kind = model.ClientKindDesktop
	}
	if opts.ReconnectInterval <= 0 {
		opts.ReconnectInterval = defaultReconnectInterval
	}

	runCtx, cancel := context.WithCancel(ctx)
	b := &RemoteBridge{
		opts:         opts,
		httpClient:   newLoopbackHTTPClient(defaultRemoteHTTPTimeout),
		streamClient: newLoopbackHTTPClient(0),
		addr:         addr,
		token:        token,
		clientID:     strings.TrimSpace(opts.ClientID),
		viewTokens:   make(map[string]string),
		ctx:          runCtx,
		cancel:       cancel,
		subscribers:  make(map[uint64]chan model.Event),
	}

	attachResp, err := b.attach(runCtx)
	if err != nil {
		cancel()
		b.httpClient.CloseIdleConnections()
		return nil, fmt.Errorf("ui: attach to local Core: %w", err)
	}

	snap, snapErr := b.fetchSnapshot(runCtx)
	b.mu.Lock()
	b.clientID = attachResp.ClientID
	b.instanceID = attachResp.InstanceID
	b.attachInfo = attachResp
	b.connected = true
	if snapErr == nil {
		b.lastSnap = snap
		if snap.LastEventSeq > b.lastEventSeq {
			b.lastEventSeq = snap.LastEventSeq
		}
		if snap.InstanceID != "" {
			b.instanceID = snap.InstanceID
		}
	} else {
		b.lastEventSeq = attachResp.LastEventSeq
	}
	b.mu.Unlock()

	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.streamLoop()
	}()
	return b, nil
}

// ClientID returns the Core-assigned stable client session identifier.
func (b *RemoteBridge) ClientID() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.clientID
}

// InstanceID returns the last observed Core instance identifier.
func (b *RemoteBridge) InstanceID() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.instanceID
}

// LastEventSeq returns the highest monotonic Core event cursor processed by this bridge.
func (b *RemoteBridge) LastEventSeq() uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.lastEventSeq
}

// Connected reports whether the bridge currently has an active connection to Core.
func (b *RemoteBridge) Connected() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.connected
}

// AttachInfo returns the latest client attach response metadata from Core.
func (b *RemoteBridge) AttachInfo() model.ClientAttachResponse {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.attachInfo
}

// Close stops the background event stream first (preventing any in-flight
// reconnect attach race), then detaches this client from Core without stopping Core (V2-45, V2-49).
func (b *RemoteBridge) Close() error {
	b.closeOnce.Do(b.close)
	return nil
}

func (b *RemoteBridge) close() {
	b.cancel()
	b.wg.Wait()

	b.mu.RLock()
	cid := b.clientID
	addr := b.addr
	tok := b.token
	b.mu.RUnlock()

	if cid != "" && addr != "" && tok != "" {
		detachCtx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		_, _ = b.doJSONWithEndpoint(detachCtx, addr, tok, http.MethodPost, "/v1/clients/"+url.PathEscape(cid)+"/detach", nil, nil)
		cancel()
	}

	b.closeSubscribers()
	b.httpClient.CloseIdleConnections()
	b.streamClient.CloseIdleConnections()
	b.mu.Lock()
	b.connected = false
	b.viewTokens = nil
	b.mu.Unlock()
}

// Snapshot falls back to the most recent cached state for offline rendering.
// A read is not an acknowledgement: only the event stream owns its cursor.
func (b *RemoteBridge) Snapshot() model.StateSnapshot {
	ctx, cancel := context.WithTimeout(b.ctx, 3*time.Second)
	defer cancel()
	snap, err := b.fetchSnapshot(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil && (snap.InstanceID == "" || b.instanceID == "" || snap.InstanceID == b.instanceID) && snap.LastEventSeq >= b.lastSnap.LastEventSeq {
		b.lastSnap = snap
	}
	return b.lastSnap
}

// Send submits a serializable Command to Core with a stable (client_id, request_id)
// and safely retries once on transient transport failure (V2-47).
func (b *RemoteBridge) Send(cmd model.Command) error {
	if cmd.ClientID == "" {
		cmd.ClientID = b.ClientID()
	}
	if cmd.RequestID == "" {
		if strings.TrimSpace(cmd.ID) != "" {
			cmd.RequestID = strings.TrimSpace(cmd.ID)
		} else {
			cmd.RequestID = "cmd-" + rand.Text()
		}
	}
	if cmd.BranchRef == "" && strings.TrimSpace(b.opts.BranchRef) != "" {
		cmd.BranchRef = strings.TrimSpace(b.opts.BranchRef)
	}
	if cmd.WorkspaceID == "" && strings.TrimSpace(b.opts.WorkspaceID) != "" {
		cmd.WorkspaceID = strings.TrimSpace(b.opts.WorkspaceID)
	}

	headers := map[string]string{
		"X-Dorothy-Client-ID":  cmd.ClientID,
		"X-Dorothy-Request-ID": cmd.RequestID,
	}
	if cmd.ExpectedVersion != nil {
		headers["X-Dorothy-Expected-Version"] = strconv.FormatInt(*cmd.ExpectedVersion, 10)
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithTimeout(b.ctx, 10*time.Second)
		_, err := b.doJSON(ctx, http.MethodPost, "/v1/commands", cmd, headers)
		cancel()
		if err == nil {
			return nil
		}
		var bridgeErr *RemoteBridgeError
		if errors.As(err, &bridgeErr) {
			return err
		}
		lastErr = err
		// Refresh endpoint from ipc.json on transient disconnect before retrying with same request_id.
		b.tryRediscoverEndpoint()
	}
	return lastErr
}

// Subscribe registers a local listener channel for events streamed from Core.
func (b *RemoteBridge) Subscribe() (<-chan model.Event, func()) {
	ch := make(chan model.Event, 65) // 64 live events plus a refresh signal
	b.subMu.Lock()
	if b.subsClosed {
		b.subMu.Unlock()
		close(ch)
		return ch, func() {}
	}
	b.nextSubID++
	id := b.nextSubID
	b.subscribers[id] = ch
	b.subMu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			b.subMu.Lock()
			if c, ok := b.subscribers[id]; ok {
				delete(b.subscribers, id)
				close(c)
			}
			b.subMu.Unlock()
		})
	}
}

// IssueSystemViewGrant mints a server-side scoped CallerAppView capability on
// the remote Core via POST /v1/views/grants and caches its bearer token so
// subsequent system-App InvokeAction calls authenticate strictly as that
// CallerAppView rather than reusing the desktop owner token (D86, D134).
func (b *RemoteBridge) IssueSystemViewGrant(viewID, workspace string, allowedActions []model.ActionName, allowedObjects []string) (model.CallerIdentity, string, error) {
	ctx, cancel := context.WithTimeout(b.ctx, 5*time.Second)
	defer cancel()
	body := map[string]any{
		"view_id":         strings.TrimSpace(viewID),
		"workspace":       strings.TrimSpace(workspace),
		"allowed_actions": allowedActions,
		"allowed_objects": allowedObjects,
	}
	raw, err := b.doJSON(ctx, http.MethodPost, "/v1/views/grants", body, nil)
	if err != nil {
		return model.CallerIdentity{}, "", err
	}
	var resp struct {
		Identity model.CallerIdentity `json:"identity"`
		Token    string               `json:"token"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return model.CallerIdentity{}, "", err
	}
	if strings.TrimSpace(resp.Identity.GrantID) == "" || strings.TrimSpace(resp.Token) == "" {
		return model.CallerIdentity{}, "", errors.New("ui: remote Core returned incomplete view grant")
	}
	b.mu.Lock()
	if b.viewTokens == nil {
		b.viewTokens = make(map[string]string)
	}
	b.viewTokens[resp.Identity.GrantID] = resp.Token
	b.mu.Unlock()
	return resp.Identity, resp.Token, nil
}

// RevokeSystemViewGrant revokes a previously minted remote view grant token
// both locally and on the remote Core via POST /v1/views/grants/revoke.
func (b *RemoteBridge) RevokeSystemViewGrant(token string) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return
	}
	b.mu.Lock()
	for gid, t := range b.viewTokens {
		if t == tok {
			delete(b.viewTokens, gid)
		}
	}
	addr := b.addr
	ownerTok := b.token
	b.mu.Unlock()
	if addr == "" || ownerTok == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = b.doJSONWithEndpoint(ctx, addr, ownerTok, http.MethodPost, "/v1/views/grants/revoke", map[string]string{"token": tok}, nil)
}

// SetProtectedSecret submits a protected harness credential over the remote
// desktop owner channel (POST /v1/config/secret) and returns the redacted
// ConfigView without echoing plaintext secrets (V2-43).
func (b *RemoteBridge) SetProtectedSecret(key, value string) (model.ConfigView, error) {
	ctx, cancel := context.WithTimeout(b.ctx, 5*time.Second)
	defer cancel()
	raw, err := b.doJSON(ctx, http.MethodPost, "/v1/config/secret", map[string]string{
		"key":   key,
		"value": value,
	}, nil)
	if err != nil {
		return model.ConfigView{}, err
	}
	var view model.ConfigView
	if err := json.Unmarshal(raw, &view); err != nil {
		return model.ConfigView{}, err
	}
	return view, nil
}

// InvokeAction submits a unified managed dorothy action over localhost HTTP IPC
// (POST /v1/actions/invoke), satisfying ActionBridge for multi-client desktop
// System WebView Apps (D81, D102, V2-15, V2-42, V2-72).
// When caller is CallerAppView, it authenticates strictly with the Core-issued
// scoped view bearer token for caller.GrantID (never falling back to the
// desktop owner token) so server-side ReverifyCaller and HasRegisteredViewAction
// enforce the exact per-view least-privilege boundary.
func (b *RemoteBridge) InvokeAction(ctx context.Context, caller model.CallerIdentity, req model.ActionInvokeRequest) (model.ActionInvokeResponse, error) {
	if ctx == nil {
		ctx = b.ctx
	}
	if req.ClientID == "" {
		req.ClientID = b.ClientID()
	}
	if req.RequestID == "" {
		if strings.TrimSpace(req.ID) != "" {
			req.RequestID = strings.TrimSpace(req.ID)
		} else {
			req.RequestID = "act-" + rand.Text()
		}
	}
	if req.Workspace == "" && strings.TrimSpace(b.opts.WorkspaceID) != "" {
		req.Workspace = strings.TrimSpace(b.opts.WorkspaceID)
	}
	headers := map[string]string{
		"X-Dorothy-Client-ID":  req.ClientID,
		"X-Dorothy-Request-ID": req.RequestID,
	}
	if req.Workspace != "" {
		headers["X-Dorothy-Workspace"] = req.Workspace
	}
	if req.ExpectedVersion != nil {
		headers["X-Dorothy-Expected-Version"] = strconv.FormatInt(*req.ExpectedVersion, 10)
	}

	b.mu.RLock()
	addr := b.addr
	authToken := b.token
	if caller.Kind == model.CallerAppView {
		viewTok, ok := b.viewTokens[strings.TrimSpace(caller.GrantID)]
		b.mu.RUnlock()
		if !ok || strings.TrimSpace(viewTok) == "" {
			return model.ActionInvokeResponse{}, ErrViewChannelRevoked
		}
		authToken = viewTok
	} else {
		b.mu.RUnlock()
	}

	raw, err := b.doJSONWithEndpoint(ctx, addr, authToken, http.MethodPost, "/v1/actions/invoke", req, headers)
	if err != nil {
		return model.ActionInvokeResponse{}, err
	}
	var out model.ActionInvokeResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return model.ActionInvokeResponse{}, err
	}
	return out, nil
}

// ReplaySince explicitly queries Core's cursor replay endpoint GET /v1/events.
func (b *RemoteBridge) ReplaySince(ctx context.Context, afterSeq uint64) (model.EventReplayResponse, error) {
	if ctx == nil {
		ctx = b.ctx
	}
	q := url.Values{}
	q.Set("after_seq", strconv.FormatUint(afterSeq, 10))
	if inst := b.InstanceID(); inst != "" {
		q.Set("instance_id", inst)
	}
	if br := strings.TrimSpace(b.opts.BranchRef); br != "" {
		q.Set("branch", br)
	}
	if seg := strings.TrimSpace(b.opts.SegmentID); seg != "" {
		q.Set("segment", seg)
	}
	raw, err := b.doJSON(ctx, http.MethodGet, "/v1/events?"+q.Encode(), nil, nil)
	if err != nil {
		return model.EventReplayResponse{}, err
	}
	var out model.EventReplayResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return model.EventReplayResponse{}, err
	}
	return out, nil
}

func (b *RemoteBridge) attach(ctx context.Context) (model.ClientAttachResponse, error) {
	notifiable := true
	if b.opts.Notifiable != nil {
		notifiable = *b.opts.Notifiable
	}
	attachBranch := strings.TrimSpace(b.opts.BranchRef)
	if attachBranch == "" {
		attachBranch = "main"
	}
	req := model.ClientAttachRequest{
		ClientID:    b.ClientID(),
		Kind:        b.opts.Kind,
		PID:         os.Getpid(),
		BranchRef:   attachBranch,
		WorkspaceID: b.opts.WorkspaceID,
		Notifiable:  &notifiable,
	}
	raw, err := b.doJSON(ctx, http.MethodPost, "/v1/clients/attach", req, nil)
	if err != nil {
		return model.ClientAttachResponse{}, err
	}
	var resp model.ClientAttachResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return model.ClientAttachResponse{}, err
	}
	return resp, nil
}

func (b *RemoteBridge) fetchSnapshot(ctx context.Context) (model.StateSnapshot, error) {
	raw, err := b.doJSON(ctx, http.MethodGet, "/v1/snapshot", nil, nil)
	if err != nil {
		return model.StateSnapshot{}, err
	}
	var snap model.StateSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return model.StateSnapshot{}, err
	}
	return snap, nil
}

func (b *RemoteBridge) streamLoop() {
	for b.ctx.Err() == nil {
		_ = b.consumeStreamOnce()
		if b.ctx.Err() != nil {
			return
		}
		b.setConnected(false)
		// Rediscover at most once per attempt. A stopped Core should not
		// cause continuous file probing or repeated connections to a dead port.
		delay := b.opts.ReconnectInterval
		for {
			select {
			case <-b.ctx.Done():
				return
			case <-time.After(delay):
			}
			if delay < 2*time.Second {
				delay = min(2*delay, 2*time.Second)
			}
			if !b.tryRediscoverEndpoint() {
				continue
			}
			attachResp, err := b.attach(b.ctx)
			if err != nil {
				continue
			}
			b.mu.Lock()
			if attachResp.InstanceID != "" && b.instanceID != "" && attachResp.InstanceID != b.instanceID {
				b.viewTokens = make(map[string]string)
			}
			b.clientID = attachResp.ClientID
			b.attachInfo = attachResp
			b.mu.Unlock()
			break
		}
	}
}

func (b *RemoteBridge) consumeStreamOnce() error {
	b.mu.RLock()
	addr := b.addr
	token := b.token
	cid := b.clientID
	instID := b.instanceID
	afterSeq := b.lastEventSeq
	b.mu.RUnlock()

	q := url.Values{}
	q.Set("after_seq", strconv.FormatUint(afterSeq, 10))
	if instID != "" {
		q.Set("instance_id", instID)
	}
	if cid != "" {
		q.Set("client_id", cid)
	}
	if b.opts.Notifiable != nil {
		q.Set("notifiable", strconv.FormatBool(*b.opts.Notifiable))
	}
	if br := strings.TrimSpace(b.opts.BranchRef); br != "" {
		q.Set("branch", br)
	}
	if seg := strings.TrimSpace(b.opts.SegmentID); seg != "" {
		q.Set("segment", seg)
	}

	req, err := http.NewRequestWithContext(b.ctx, http.MethodGet, addr+"/v1/events/stream?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	if cid != "" {
		req.Header.Set("X-Dorothy-Client-ID", cid)
	}

	resp, err := b.streamClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return parseRemoteBridgeError(resp.StatusCode, body)
	}

	b.setConnected(true)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	var dataLines []string

	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		var ev model.Event
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return
		}
		b.handleIncomingEvent(ev)
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flush()
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.EOF
}

func (b *RemoteBridge) handleIncomingEvent(ev model.Event) {
	b.mu.Lock()
	if ev.Kind == model.EventSnapshot {
		newInst := ev.InstanceID
		if newInst == "" && ev.Snapshot != nil {
			newInst = ev.Snapshot.InstanceID
		}
		instanceChanged := newInst != "" && b.instanceID != "" && newInst != b.instanceID
		if instanceChanged {
			b.viewTokens = make(map[string]string)
		}
		if newInst != "" {
			b.instanceID = newInst
		}
		if ev.Snapshot != nil {
			if instanceChanged || ev.Snapshot.LastEventSeq >= b.lastSnap.LastEventSeq {
				b.lastSnap = *ev.Snapshot
			}
			if instanceChanged || ev.Snapshot.LastEventSeq > b.lastEventSeq {
				b.lastEventSeq = ev.Snapshot.LastEventSeq
			}
		} else if instanceChanged || ev.Seq > b.lastEventSeq {
			b.lastEventSeq = ev.Seq
		}
		b.mu.Unlock()
		b.emitLocal(ev)
		return
	}

	if ev.InstanceID != "" && b.instanceID != "" && ev.InstanceID != b.instanceID {
		// Core restarted with a new instance ID; request a fresh snapshot instead of mixing cursors.
		b.mu.Unlock()
		if snap, err := b.fetchSnapshot(b.ctx); err == nil {
			b.mu.Lock()
			if snap.InstanceID != "" && b.instanceID != "" && snap.InstanceID != b.instanceID {
				b.viewTokens = make(map[string]string)
			}
			b.lastSnap = snap
			b.instanceID = snap.InstanceID
			b.lastEventSeq = snap.LastEventSeq
			b.mu.Unlock()
			b.emitLocal(model.Event{
				Seq:        snap.LastEventSeq,
				InstanceID: snap.InstanceID,
				Kind:       model.EventSnapshot,
				Timestamp:  time.Now().UTC(),
				Snapshot:   &snap,
			})
		}
		return
	}

	if ev.Seq > 0 && ev.Seq <= b.lastEventSeq {
		b.mu.Unlock()
		return
	}
	if ev.Seq > b.lastEventSeq {
		b.lastEventSeq = ev.Seq
	}
	b.mu.Unlock()
	b.emitLocal(ev)
}

func (b *RemoteBridge) setConnected(v bool) {
	b.mu.Lock()
	changed := b.connected != v
	b.connected = v
	sameInstance := b.attachInfo.InstanceID == b.instanceID
	b.mu.Unlock()
	if changed && v && sameInstance {
		b.emitLocal(model.Event{Kind: eventCoreReconnected, Timestamp: time.Now().UTC()})
	}
	if changed && !v {
		b.emitLocal(model.Event{
			Kind:      model.EventError,
			Timestamp: time.Now().UTC(),
			Error:     "core_offline: lost connection to local Dorothy Core; drafts preserved locally",
		})
	}
}

func (b *RemoteBridge) tryRediscoverEndpoint() bool {
	if strings.TrimSpace(b.opts.DataDir) == "" {
		return true
	}
	info, ok, err := ProbeLocalCore(b.ctx, b.opts.DataDir)
	if err != nil || !ok {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	nextAddr := strings.TrimRight(strings.TrimSpace(info.Addr), "/")
	// Reconnecting to the same process should retain an explicitly supplied
	// owner credential. Never carry it over to a different Core.
	if nextAddr == b.addr && info.InstanceID != "" && info.InstanceID == b.instanceID && b.opts.Token != "" && b.token == strings.TrimSpace(b.opts.Token) {
		return true
	}
	nextTok := strings.TrimSpace(info.Token)
	if nextAddr != b.addr || nextTok != b.token {
		b.viewTokens = make(map[string]string)
	}
	b.addr, b.token = nextAddr, nextTok
	return true
}

func (b *RemoteBridge) emitLocal(ev model.Event) {
	b.subMu.Lock()
	defer b.subMu.Unlock()
	for _, ch := range b.subscribers {
		model.QueueLocalEvent(ch, ev)
	}
}

func (b *RemoteBridge) closeSubscribers() {
	b.subMu.Lock()
	defer b.subMu.Unlock()
	if b.subsClosed {
		return
	}
	b.subsClosed = true
	for id, ch := range b.subscribers {
		delete(b.subscribers, id)
		close(ch)
	}
}

func (b *RemoteBridge) doJSON(ctx context.Context, method, path string, body any, headers map[string]string) ([]byte, error) {
	b.mu.RLock()
	addr := b.addr
	token := b.token
	b.mu.RUnlock()
	return b.doJSONWithEndpoint(ctx, addr, token, method, path, body, headers)
}

func (b *RemoteBridge) doJSONWithEndpoint(ctx context.Context, addr, token, method, path string, body any, headers map[string]string) ([]byte, error) {
	var bodyReader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(addr, "/")+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseRemoteBridgeError(resp.StatusCode, raw)
	}
	return raw, nil
}

func parseRemoteBridgeError(statusCode int, body []byte) error {
	trimmed := bytes.TrimSpace(body)
	var ipcErr model.IPCError
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &ipcErr) == nil && (ipcErr.Code != "" || ipcErr.Error != "") {
		return &RemoteBridgeError{
			StatusCode: statusCode,
			Code:       ipcErr.Code,
			Message:    ipcErr.Error,
			Details:    ipcErr.Details,
		}
	}
	return &RemoteBridgeError{
		StatusCode: statusCode,
		Message:    string(trimmed),
	}
}
