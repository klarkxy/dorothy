// Package cli implements the doro command-line tool and its localhost HTTP+Bearer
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
	Addr    string
	Token   string
	DataDir string
}

// IPCResponseError represents a non-2xx JSON or plain-text error returned by
// Dorothy Core's HTTP IPC server.
type IPCResponseError struct {
	StatusCode int
	Code       string
	Message    string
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
	baseURL    string
	token      string
	httpClient *http.Client
}

// NewIPCClient constructs an IPCClient targeting baseURL with bearer token.
func NewIPCClient(baseURL, token string, httpClient *http.Client) *IPCClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &IPCClient{
		baseURL:    normalizeBaseURL(baseURL),
		token:      strings.TrimSpace(token),
		httpClient: httpClient,
	}
}

// BaseURL returns the normalized HTTP base URL used by the client.
func (c *IPCClient) BaseURL() string {
	return c.baseURL
}

// DiscoverIPCClient resolves the Core IPC endpoint and Bearer token in order:
//  1. Explicit flags (--addr / --token)
//  2. Environment variables (DORO_ADDR + DORO_TOKEN)
//  3. <data-dir>/ipc.json where <data-dir> comes from --data-dir, DORO_HOME,
//     DOROTHY_HOME, or the default ~/.dorothy directory.
func DiscoverIPCClient(cfg ClientConfig) (*IPCClient, error) {
	addr := strings.TrimSpace(cfg.Addr)
	token := strings.TrimSpace(cfg.Token)

	if addr == "" {
		addr = strings.TrimSpace(os.Getenv("DORO_ADDR"))
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv("DORO_TOKEN"))
	}

	var ipcPath string
	if addr == "" || token == "" {
		dataDir := resolveDataDir(cfg.DataDir)
		ipcPath = filepath.Join(dataDir, "ipc.json")
		info, err := readIPCInfo(ipcPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("cannot locate Dorothy Core IPC: %s not found (set --addr/--token, DORO_ADDR/DORO_TOKEN, or --data-dir/DORO_HOME)", ipcPath)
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

	return NewIPCClient(addr, token, nil), nil
}

func resolveDataDir(explicit string) string {
	for _, candidate := range []string{
		explicit,
		os.Getenv("DORO_HOME"),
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

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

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
			}
		}
	}
	return &IPCResponseError{
		StatusCode: statusCode,
		Message:    string(trimmed),
	}
}
