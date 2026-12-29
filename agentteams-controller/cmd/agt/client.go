package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
)

// APIClient is a thin HTTP wrapper for the agentteams-controller REST API.
type APIClient struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
}

// APIError represents a non-2xx response from the controller.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
}

// NewAPIClient constructs a client from environment variables.
func NewAPIClient() *APIClient {
	baseURL := os.Getenv("AGENTTEAMS_CONTROLLER_URL")
	if baseURL == "" {
		baseURL = "http://localhost:8090"
	}
	baseURL = strings.TrimRight(baseURL, "/")

	return &APIClient{
		BaseURL: baseURL,
		Token:   discoverToken(),
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// discoverToken returns a bearer token using the AgentTeams runtime contract:
//  1. AGENTTEAMS_AUTH_TOKEN env var
//  2. AGENTTEAMS_AUTH_TOKEN_FILE token file
//  3. the backend's standard mounted token file (Harness shells may scrub env)
//  4. empty string (unauthenticated, for controllers with auth disabled)
func discoverToken() string {
	if token := os.Getenv("AGENTTEAMS_AUTH_TOKEN"); token != "" {
		return token
	}
	path := os.Getenv("AGENTTEAMS_AUTH_TOKEN_FILE")
	if path == "" {
		path = backend.DefaultAuthTokenFile
	}
	if data, err := os.ReadFile(path); err == nil {
		if t := strings.TrimSpace(string(data)); t != "" {
			return t
		}
	}
	return ""
}

// Do sends an HTTP request and returns the raw response.
// body may be nil for methods that have no request body.
func (c *APIClient) Do(method, path string, body interface{}) (*http.Response, error) {
	return c.doWithHeaders(method, path, body, nil)
}

func (c *APIClient) doWithHeaders(method, path string, body interface{}, headers http.Header) (*http.Response, error) {
	return c.doWithHeadersContext(context.Background(), method, path, body, headers)
}

func (c *APIClient) doWithHeadersContext(ctx context.Context, method, path string, body interface{}, headers http.Header) (*http.Response, error) {
	url := c.BaseURL + path

	var bodyReader io.Reader
	if body != nil {
		if stream, ok := body.(io.Reader); ok {
			bodyReader = stream
		} else {
			data, err := json.Marshal(body)
			if err != nil {
				return nil, fmt.Errorf("marshal request body: %w", err)
			}
			bodyReader = bytes.NewReader(data)
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	if section, ok := bodyReader.(*io.SectionReader); ok {
		req.ContentLength = section.Size()
		if section.Size() == 0 {
			req.Body = http.NoBody
		}
	}
	for k, values := range headers {
		for _, value := range values {
			req.Header.Add(k, value)
		}
	}
	// Preserve the current Task tool's W3C context across the CLI subprocess.
	for _, name := range []string{"traceparent", "tracestate", "baggage"} {
		if value := os.Getenv("AT_OTEL_" + strings.ToUpper(name)); value != "" && req.Header.Get(name) == "" {
			req.Header.Set(name, value)
		}
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	return c.HTTPClient.Do(req)
}

// DoJSON sends a request, checks for 2xx, and decodes the response body into result.
// result may be nil if the caller does not need the response body (e.g. DELETE → 204).
func (c *APIClient) DoJSON(method, path string, body, result interface{}) error {
	resp, err := c.Do(method, path, body)
	if err != nil {
		return err
	}
	return decodeJSONResponse(resp, result)
}

func decodeJSONResponse(resp *http.Response, result interface{}) error {
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBody))
		// Try to extract "error" field from JSON error response
		var errResp struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(respBody, &errResp) == nil && errResp.Error != "" {
			msg = errResp.Error
		}
		return &APIError{StatusCode: resp.StatusCode, Message: msg}
	}

	if result != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, result); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

// DoRaw sends a request, checks for 2xx, and returns the response body
// verbatim. Use it for -o json output: re-emitting the server's bytes
// keeps every field of the requested view, which a decode-into-struct
// round-trip would silently drop or invent.
func (c *APIClient) DoRaw(method, path string) ([]byte, error) {
	resp, err := c.Do(method, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBody))
		// Try to extract "error" field from JSON error response
		var errResp struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(respBody, &errResp) == nil && errResp.Error != "" {
			msg = errResp.Error
		}
		return nil, &APIError{StatusCode: resp.StatusCode, Message: msg}
	}
	return respBody, nil
}

// DoMultipart uploads a file via multipart/form-data.
// fieldName is the form field name for the file (e.g. "file").
// Extra string key-value pairs are sent as form fields.
func (c *APIClient) DoMultipart(path, fieldName, fileName string, fileData []byte, fields map[string]string, result interface{}) error {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	for k, v := range fields {
		if err := writer.WriteField(k, v); err != nil {
			return fmt.Errorf("write field %s: %w", k, err)
		}
	}

	part, err := writer.CreateFormFile(fieldName, fileName)
	if err != nil {
		return fmt.Errorf("create form file: %w", err)
	}
	if _, err := part.Write(fileData); err != nil {
		return fmt.Errorf("write file data: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("close multipart writer: %w", err)
	}

	url := c.BaseURL + path
	req, err := http.NewRequest("POST", url, &buf)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBody))
		var errResp struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(respBody, &errResp) == nil && errResp.Error != "" {
			msg = errResp.Error
		}
		return &APIError{StatusCode: resp.StatusCode, Message: msg}
	}

	if result != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, result); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

// ResourceExists checks whether a resource exists by issuing a GET request.
// Returns true on 2xx, false on 404, and an error for other status codes.
func (c *APIClient) ResourceExists(path string) (bool, error) {
	resp, err := c.Do("GET", path, nil)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return false, &APIError{StatusCode: resp.StatusCode, Message: "unexpected status checking resource"}
}

func requestAndPrint(method, path string, body map[string]any) error {
	client := NewAPIClient()
	var resp map[string]any
	if err := client.DoJSON(method, path, body, &resp); err != nil {
		return err
	}
	if resp == nil {
		fmt.Println("ok")
		return nil
	}
	out, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}
