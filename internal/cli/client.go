// Package cli implements the dorothy command-line tool and its localhost HTTP+Bearer
// IPC client used by ACP agents and operators to interact with Dorothy Core.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dorothy/internal/model"
)

const defaultHTTPTimeout = 180 * time.Second

// ClientConfig configures how DiscoverIPCClient locates and authenticates
// against a running Dorothy Core HTTP IPC server.
type ClientConfig struct {
	Addr            string
	Token           string
	DataDir         string
	Restricted      bool
	AsCaller        string
	AsSegment       string
	Workspace       string
	ClientID        string
	RequestID       string
	ExpectedVersion string
}

// IPCResponseError represents a non-2xx JSON or plain-text error returned by
// Dorothy Core's HTTP IPC server.
type IPCResponseError struct {
	StatusCode int
	Code       string
	Message    string
	Details    any
}

// Error formats the HTTP IPC error cleanly for CLI stderr reporting.
func (e *IPCResponseError) Error() string {
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("ipc error (%d %s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Code != "" {
		return fmt.Sprintf("ipc error (%d %s)", e.StatusCode, e.Code)
	}
	if e.Message != "" {
		return fmt.Sprintf("ipc error (%d): %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("ipc error (%d)", e.StatusCode)
}

// IPCClient communicates with Dorothy Core over localhost HTTP with Bearer auth.
type IPCClient struct {
	baseURL      string
	token        string
	httpClient   *http.Client
	extraHeaders map[string]string
}

// NewIPCClient constructs an IPCClient targeting baseURL with bearer token.
func NewIPCClient(baseURL, token string, httpClient *http.Client) *IPCClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &IPCClient{
		baseURL:      normalizeBaseURL(baseURL),
		token:        strings.TrimSpace(token),
		httpClient:   httpClient,
		extraHeaders: make(map[string]string),
	}
}

// SetHeader attaches an extra HTTP header sent with subsequent IPC requests.
func (c *IPCClient) SetHeader(key, value string) {
	if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
		return
	}
	if c.extraHeaders == nil {
		c.extraHeaders = make(map[string]string)
	}
	c.extraHeaders[key] = strings.TrimSpace(value)
}

// BaseURL returns the normalized HTTP base URL used by the client.
func (c *IPCClient) BaseURL() string {
	return c.baseURL
}

func isRestrictedEnv() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(model.RestrictedCallerEnv)))
	return v == "1" || v == "true" || v == "yes"
}

// DiscoverIPCClient resolves the Core IPC endpoint and Bearer token.
// When running in restricted mode (DOROTHY_RESTRICTED=1 or --restricted), fallback
// to <data-dir>/ipc.json or DOROTHY_OWNER_TOKEN is strictly forbidden (D134, V2-70).
func DiscoverIPCClient(cfg ClientConfig) (*IPCClient, error) {
	restricted := cfg.Restricted || isRestrictedEnv()
	addr := strings.TrimSpace(cfg.Addr)
	token := strings.TrimSpace(cfg.Token)

	if addr == "" {
		addr = strings.TrimSpace(os.Getenv("DOROTHY_ADDR"))
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv("DOROTHY_TOKEN"))
	}

	if restricted {
		if addr == "" || token == "" {
			return nil, errors.New("restricted caller requires explicit DOROTHY_ADDR and DOROTHY_TOKEN; fallback to ipc.json is forbidden")
		}
		client := NewIPCClient(addr, token, nil)
		attachCallerHeaders(client, cfg)
		return client, nil
	}

	// Never backfill a partial explicit override from local discovery (D134, V2-70).
	if (addr != "" && token == "") || (addr == "" && token != "") {
		return nil, errors.New("explicit IPC override requires both address and bearer token; partial fallback to ipc.json is forbidden")
	}

	// Owner terminals running against dorothy serve carry DOROTHY_OWNER_TOKEN=<port>.<token>.
	if addr == "" && token == "" && strings.TrimSpace(os.Getenv(model.LocalOwnerTokenEnv)) != "" {
		dataDir := resolveDataDir(cfg.DataDir)
		ownerClient, err := discoverLocalOwner(dataDir)
		if err != nil {
			return nil, err
		}
		attachCallerHeaders(ownerClient, cfg)
		return ownerClient, nil
	}

	if addr == "" && token == "" {
		dataDir := resolveDataDir(cfg.DataDir)
		ipcPath := filepath.Join(dataDir, "ipc.json")
		info, err := readIPCInfo(ipcPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("cannot locate Dorothy Core IPC: %s not found (set --addr/--token, DOROTHY_ADDR/DOROTHY_TOKEN, or --data-dir/DOROTHY_HOME)", ipcPath)
			}
			return nil, fmt.Errorf("read IPC discovery file %s: %w", ipcPath, err)
		}
		if addr == "" {
			addr = strings.TrimSpace(info.Addr)
		}
		if token == "" {
			token = strings.TrimSpace(info.Token)
		}
	}

	if addr == "" {
		return nil, errors.New("cannot locate Dorothy Core IPC: resolved address is empty")
	}
	if token == "" {
		return nil, errors.New("cannot locate Dorothy Core IPC: resolved bearer token is empty")
	}

	client := NewIPCClient(addr, token, nil)
	attachCallerHeaders(client, cfg)
	return client, nil
}

func attachCallerHeaders(client *IPCClient, cfg ClientConfig) {
	client.SetHeader("X-Dorothy-Caller", cfg.AsCaller)
	client.SetHeader("X-Dorothy-Segment", cfg.AsSegment)
	client.SetHeader("X-Dorothy-Workspace", cfg.Workspace)
	client.SetHeader("X-Dorothy-Client-ID", cfg.ClientID)
	client.SetHeader("X-Dorothy-Request-ID", cfg.RequestID)
	client.SetHeader("X-Dorothy-Expected-Version", cfg.ExpectedVersion)
}

func resolveDataDir(explicit string) string {
	for _, candidate := range []string{
		explicit,
		os.Getenv("DOROTHY_HOME"),
	} {
		trimmed := strings.TrimSpace(candidate)
		if trimmed != "" {
			return filepath.Clean(trimmed)
		}
	}
	return defaultDataDir()
}

func defaultDataDir() string {
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".dorothy")
	}
	return filepath.Join(os.TempDir(), "dorothy")
}

func readIPCInfo(path string) (model.IPCInfo, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return model.IPCInfo{}, err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var info model.IPCInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return model.IPCInfo{}, fmt.Errorf("decode json: %w", err)
	}
	return info, nil
}

func normalizeBaseURL(addr string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(addr), "/")
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		trimmed = "http://" + trimmed
	}
	return trimmed
}

// DoRaw sends an HTTP request to path (including any query string) with optional
// JSON request body, authenticates with Bearer token, and returns raw response bytes.
func (c *IPCClient) DoRaw(ctx context.Context, method, path string, reqBody any) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.baseURL == "" {
		return nil, errors.New("ipc client base URL is empty")
	}

	var bodyReader io.Reader
	if reqBody != nil {
		payload, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(payload)
	}

	targetURL := c.baseURL + path
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("build http request %s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for k, v := range c.extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("read response %s %s: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseIPCError(resp.StatusCode, respBytes)
	}
	return respBytes, nil
}

// DoJSON executes an HTTP request and unmarshals the 2xx JSON response into out.
func (c *IPCClient) DoJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	raw, err := c.DoRaw(ctx, method, path, reqBody)
	if err != nil {
		return err
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode response %s %s: %w", method, path, err)
	}
	return nil
}

func parseIPCError(statusCode int, body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 {
		var ipcErr model.IPCError
		if err := json.Unmarshal(trimmed, &ipcErr); err == nil && (ipcErr.Code != "" || ipcErr.Error != "") {
			return &IPCResponseError{
				StatusCode: statusCode,
				Code:       ipcErr.Code,
				Message:    ipcErr.Error,
				Details:    ipcErr.Details,
			}
		}
	}
	return &IPCResponseError{
		StatusCode: statusCode,
		Message:    string(trimmed),
	}
}
