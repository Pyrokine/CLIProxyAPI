package tui

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

// Client wraps HTTP calls to the management API.
type Client struct {
	baseURL   string
	secretKey string
	http      *http.Client
}

// NewClient creates a new management API client.
func NewClient(port int, secretKey string, tlsConfig config.TLSConfig) (*Client, error) {
	scheme := "http"
	transport := http.DefaultTransport
	if tlsConfig.Enable {
		pinnedTransport, errTransport := pinnedTLSClientTransport(tlsConfig.Cert)
		if errTransport != nil {
			return nil, errTransport
		}
		scheme = "https"
		transport = pinnedTransport
	}
	return &Client{
		baseURL:   fmt.Sprintf("%s://127.0.0.1:%d", scheme, port),
		secretKey: strings.TrimSpace(secretKey),
		http: &http.Client{
			Timeout:   10 * time.Second,
			Transport: transport,
		},
	}, nil
}

func pinnedTLSClientTransport(certPath string) (*http.Transport, error) {
	certPEM, errRead := os.ReadFile(strings.TrimSpace(certPath))
	if errRead != nil {
		return nil, fmt.Errorf("read TUI TLS certificate: %w", errRead)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		return nil, fmt.Errorf("TUI TLS certificate file contains no certificates")
	}
	var leaf *x509.Certificate
	for rest := certPEM; len(rest) > 0; {
		block, next := pem.Decode(rest)
		if block == nil {
			break
		}
		rest = next
		if block.Type != "CERTIFICATE" {
			continue
		}
		leaf, errRead = x509.ParseCertificate(block.Bytes)
		if errRead != nil {
			return nil, fmt.Errorf("parse TUI TLS certificate: %w", errRead)
		}
		break
	}
	if leaf == nil {
		return nil, fmt.Errorf("TUI TLS certificate file contains no certificates")
	}
	serverName := ""
	if len(leaf.DNSNames) > 0 {
		serverName = leaf.DNSNames[0]
	} else if len(leaf.IPAddresses) > 0 {
		serverName = leaf.IPAddresses[0].String()
	}
	if serverName == "" {
		return nil, fmt.Errorf("TUI TLS certificate has no DNS or IP subject alternative name")
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("default HTTP transport has unexpected type")
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
		ServerName: serverName,
	}
	return transport, nil
}

// SetSecretKey updates the management API bearer token used by this client.
func (c *Client) SetSecretKey(secretKey string) {
	c.secretKey = strings.TrimSpace(secretKey)
}

func (c *Client) doRequest(method, path string, body io.Reader) ([]byte, int, error) {
	return c.doRequestWithTimeout(method, path, body, 0, "")
}

func (c *Client) doRequestWithTimeout(
	method,
	path string,
	body io.Reader,
	timeout time.Duration,
	ifMatch string,
) ([]byte, int, error) {
	rawURL := c.baseURL + path
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		return nil, 0, err
	}
	if c.secretKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.secretKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	httpClient := c.http
	if timeout > 0 && (httpClient.Timeout == 0 || httpClient.Timeout < timeout) {
		clientCopy := *httpClient
		clientCopy.Timeout = timeout
		httpClient = &clientCopy
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

type managementHTTPError struct {
	code int
	body string
}

func (e *managementHTTPError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.code, e.body)
}

func (c *Client) get(path string) ([]byte, error) {
	data, code, err := c.doRequest(http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if code >= 400 {
		return nil, &managementHTTPError{code: code, body: strings.TrimSpace(string(data))}
	}
	return data, nil
}

func (c *Client) put(path string, body io.Reader) ([]byte, error) {
	data, code, err := c.doRequest("PUT", path, body)
	if err != nil {
		return nil, err
	}
	if code >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", code, strings.TrimSpace(string(data)))
	}
	return data, nil
}

func (c *Client) patch(path string, body io.Reader) ([]byte, error) {
	data, code, err := c.doRequest("PATCH", path, body)
	if err != nil {
		return nil, err
	}
	if code >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", code, strings.TrimSpace(string(data)))
	}
	return data, nil
}

// getJSON fetches a path and unmarshals JSON into a generic map.
func (c *Client) getJSON(path string) (map[string]any, error) {
	data, err := c.get(path)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// postJSON sends a JSON body via POST and checks for errors.
func (c *Client) postJSON(path string, body any) error {
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return err
	}
	_, code, err := c.doRequest("POST", path, strings.NewReader(string(jsonBody)))
	if err != nil {
		return err
	}
	if code >= 400 {
		return fmt.Errorf("HTTP %d", code)
	}
	return nil
}

// GetConfig fetches the parsed config.
func (c *Client) GetConfig() (map[string]any, error) {
	return c.getJSON("/v0/management/config")
}

// getUsage fetches usage statistics.
func (c *Client) getUsage() (map[string]any, error) {
	return c.getJSON("/v0/management/usage")
}

// getAuthFiles lists auth credential files.
// API returns {"files": [...]}.
func (c *Client) getAuthFiles() ([]map[string]any, error) {
	wrapper, err := c.getJSON("/v0/management/auth-files")
	if err != nil {
		return nil, err
	}
	return extractList(wrapper, "files")
}

// deleteAuthFile deletes a single auth file by name.
func (c *Client) deleteAuthFile(name string) error {
	query := url.Values{}
	query.Set("name", name)
	path := "/v0/management/auth-files?" + query.Encode()
	_, code, err := c.doRequest("DELETE", path, nil)
	if err != nil {
		return err
	}
	if code >= 400 {
		return fmt.Errorf("delete failed (HTTP %d)", code)
	}
	return nil
}

// toggleAuthFile enables or disables an auth file.
func (c *Client) toggleAuthFile(name string, disabled bool) error {
	body, _ := json.Marshal(map[string]any{"name": name, "disabled": disabled})
	_, err := c.patch("/v0/management/auth-files/status", strings.NewReader(string(body)))
	return err
}

// patchAuthFileFields updates editable fields on an auth file.
func (c *Client) patchAuthFileFields(name string, fields map[string]any) error {
	fields["name"] = name
	body, _ := json.Marshal(fields)
	_, err := c.patch("/v0/management/auth-files/fields", strings.NewReader(string(body)))
	return err
}

func (c *Client) refreshAuthFile(name, authIndex string) error {
	body, errMarshal := json.Marshal(map[string]string{"name": name, "auth_index": authIndex})
	if errMarshal != nil {
		return errMarshal
	}
	_, status, errRequest := c.doRequestWithTimeout(
		http.MethodPost,
		"/v0/management/auth-files/refresh",
		strings.NewReader(string(body)),
		35*time.Second,
		"",
	)
	if errRequest != nil {
		return errRequest
	}
	if status >= http.StatusBadRequest {
		return fmt.Errorf("HTTP %d", status)
	}
	return nil
}

func (c *Client) refreshAllAuthFiles() error {
	body, errMarshal := json.Marshal(map[string]bool{"all": true})
	if errMarshal != nil {
		return errMarshal
	}
	data, status, errRequest := c.doRequestWithTimeout(
		http.MethodPost,
		"/v0/management/auth-files/refresh",
		strings.NewReader(string(body)),
		4*time.Minute+35*time.Second,
		"",
	)
	if errRequest != nil {
		return errRequest
	}
	if status >= http.StatusBadRequest {
		return fmt.Errorf("HTTP %d", status)
	}
	if len(data) == 0 {
		return nil
	}
	var response struct {
		Results []struct {
			Success bool `json:"success"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return err
	}
	failed := 0
	for _, result := range response.Results {
		if !result.Success {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("credential refresh failed for %d of %d credentials", failed, len(response.Results))
	}
	return nil
}

// getLogs fetches log lines from the server.
func (c *Client) getLogs(after int64, limit int) ([]string, int64, error) {
	query := url.Values{}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if after > 0 {
		query.Set("after", strconv.FormatInt(after, 10))
	}

	path := "/v0/management/logs"
	encodedQuery := query.Encode()
	if encodedQuery != "" {
		path += "?" + encodedQuery
	}

	wrapper, err := c.getJSON(path)
	if err != nil {
		return nil, after, err
	}

	var lines []string
	if rawLines, ok := wrapper["lines"]; ok && rawLines != nil {
		rawJSON, errMarshal := json.Marshal(rawLines)
		if errMarshal != nil {
			return nil, after, errMarshal
		}
		if errUnmarshal := json.Unmarshal(rawJSON, &lines); errUnmarshal != nil {
			return nil, after, errUnmarshal
		}
	}

	latest := after
	if rawLatest, ok := wrapper["latest-timestamp"]; ok {
		switch value := rawLatest.(type) {
		case float64:
			latest = int64(value)
		case json.Number:
			if parsed, errParse := value.Int64(); errParse == nil {
				latest = parsed
			}
		case int64:
			latest = value
		case int:
			latest = int64(value)
		}
	}
	if latest < after {
		latest = after
	}

	return lines, latest, nil
}

func (c *Client) getAPIKeys() ([]string, string, error) {
	data, code, err := c.doRequest(http.MethodGet, "/v0/management/api-keys", nil)
	if err != nil {
		return nil, "", err
	}
	if code >= http.StatusBadRequest {
		return nil, "", fmt.Errorf("HTTP %d", code)
	}
	var response struct {
		Keys     []string `json:"api-keys"`
		Revision string   `json:"revision"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, "", err
	}
	return response.Keys, response.Revision, nil
}

func (c *Client) addAPIKey(key string) error {
	body, _ := json.Marshal(map[string]string{"old": "", "new": key})
	_, code, err := c.doRequest(http.MethodPatch, "/v0/management/api-keys", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	if code >= http.StatusBadRequest {
		return fmt.Errorf("add API key failed (HTTP %d)", code)
	}
	return nil
}

func (c *Client) editAPIKey(index int, newValue, revision string) error {
	body, _ := json.Marshal(map[string]any{"index": index, "value": newValue})
	return c.mutateAPIKey(http.MethodPatch, "/v0/management/api-keys", strings.NewReader(string(body)), revision)
}

func (c *Client) deleteAPIKey(index int, revision string) error {
	return c.mutateAPIKey(http.MethodDelete, fmt.Sprintf("/v0/management/api-keys?index=%d", index), nil, revision)
}

func (c *Client) mutateAPIKey(method, path string, body io.Reader, revision string) error {
	if revision == "" {
		return fmt.Errorf("server did not provide an API key list revision")
	}
	_, code, err := c.doRequestWithTimeout(method, path, body, 0, revision)
	if err != nil {
		return err
	}
	if code == http.StatusPreconditionFailed {
		return fmt.Errorf("API key list changed; select the key again")
	}
	if code >= http.StatusBadRequest {
		return fmt.Errorf("API key update failed (HTTP %d)", code)
	}
	return nil
}

// getGeminiKeys fetches Gemini API keys.
// API returns {"gemini-api-key": [...]}.
func (c *Client) getGeminiKeys() ([]map[string]any, error) {
	return c.getWrappedKeyList("/v0/management/gemini-api-key", "gemini-api-key")
}

// getClaudeKeys fetches Claude API keys.
func (c *Client) getClaudeKeys() ([]map[string]any, error) {
	return c.getWrappedKeyList("/v0/management/claude-api-key", "claude-api-key")
}

// getCodexKeys fetches Codex API keys.
func (c *Client) getCodexKeys() ([]map[string]any, error) {
	return c.getWrappedKeyList("/v0/management/codex-api-key", "codex-api-key")
}

// getVertexKeys fetches Vertex API keys.
func (c *Client) getVertexKeys() ([]map[string]any, error) {
	return c.getWrappedKeyList("/v0/management/vertex-api-key", "vertex-api-key")
}

func (c *Client) getInteractionsKeys() ([]map[string]any, error) {
	return c.getWrappedKeyList("/v0/management/interactions-api-key", "interactions-api-key")
}

func (c *Client) getXAIKeys() ([]map[string]any, error) {
	return c.getWrappedKeyList("/v0/management/xai-api-key", "xai-api-key")
}

// getOpenAICompat fetches OpenAI compatibility entries.
func (c *Client) getOpenAICompat() ([]map[string]any, error) {
	return c.getWrappedKeyList("/v0/management/openai-compatibility", "openai-compatibility")
}

// getWrappedKeyList fetches a wrapped list from the API.
func (c *Client) getWrappedKeyList(path, key string) ([]map[string]any, error) {
	wrapper, err := c.getJSON(path)
	if err != nil {
		return nil, err
	}
	return extractList(wrapper, key)
}

// extractList pulls an array of maps from a wrapper object by key.
func extractList(wrapper map[string]any, key string) ([]map[string]any, error) {
	arr, ok := wrapper[key]
	if !ok || arr == nil {
		return nil, nil
	}
	raw, err := json.Marshal(arr)
	if err != nil {
		return nil, err
	}
	var result []map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// getAuthStatus polls the OAuth session status.
// Returns status ("wait", "ok", "error") and optional error message.
func (c *Client) getAuthStatus(state string) (string, string, error) {
	query := url.Values{}
	query.Set("state", state)
	path := "/v0/management/get-auth-status?" + query.Encode()
	wrapper, err := c.getJSON(path)
	if err != nil {
		return "", "", err
	}
	status := getString(wrapper, "status")
	errMsg := getString(wrapper, "error")
	return status, errMsg, nil
}

// cancelAuthSession cancels a pending OAuth session on the management server.
func (c *Client) cancelAuthSession(state string) (bool, error) {
	state = strings.TrimSpace(state)
	if state == "" {
		return false, nil
	}
	query := url.Values{}
	query.Set("state", state)
	path := "/v0/management/oauth-session?" + query.Encode()
	data, code, err := c.doRequest(http.MethodDelete, path, nil)
	if err != nil {
		return false, err
	}
	if code >= http.StatusBadRequest {
		return false, fmt.Errorf("HTTP %d: %s", code, strings.TrimSpace(string(data)))
	}
	var response struct {
		Cancelled *bool `json:"cancelled"`
	}
	if err = json.Unmarshal(data, &response); err != nil {
		return false, fmt.Errorf("decode OAuth cancel response: %w", err)
	}
	if response.Cancelled == nil {
		return false, fmt.Errorf("decode OAuth cancel response: missing cancelled field")
	}
	return *response.Cancelled, nil
}

// ----- Config field update methods -----

// putBoolField updates a boolean config field.
func (c *Client) putBoolField(path string, value bool) error {
	body, _ := json.Marshal(map[string]any{"value": value})
	_, err := c.put("/v0/management/"+path, strings.NewReader(string(body)))
	return err
}

// putIntField updates an integer config field.
func (c *Client) putIntField(path string, value int) error {
	body, _ := json.Marshal(map[string]any{"value": value})
	_, err := c.put("/v0/management/"+path, strings.NewReader(string(body)))
	return err
}

// putStringField updates a string config field.
func (c *Client) putStringField(path string, value string) error {
	body, _ := json.Marshal(map[string]any{"value": value})
	_, err := c.put("/v0/management/"+path, strings.NewReader(string(body)))
	return err
}
