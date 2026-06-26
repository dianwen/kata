// Package client is a typed HTTP client over the kata-server REST API.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dianwen/kata/cli/internal/apitypes"
)

// APIError is a non-2xx response from the server.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return e.Message
}

// IsConflict reports whether err is the server rejecting a duplicate
// instance name.
func IsConflict(err error) bool {
	apiErr, ok := err.(*APIError)
	return ok && apiErr.Status == http.StatusConflict
}

// Client talks to a kata-server.
type Client struct {
	base string
	http *http.Client
	// long has no timeout: image uploads and execs run for as long as they
	// take, bounded only by the caller's context.
	long *http.Client
}

// New returns a client for the server at base (e.g. "http://localhost:7373").
func New(base string) *Client {
	return &Client{
		base: strings.TrimRight(base, "/"),
		http: &http.Client{Timeout: 30 * time.Second},
		long: &http.Client{},
	}
}

// CreateInstance creates a new instance of an environment.
func (c *Client) CreateInstance(ctx context.Context, req *apitypes.CreateInstanceRequest) (*apitypes.Instance, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	return c.doInstance(ctx, http.MethodPost, "/v1/instances", bytes.NewReader(body))
}

// GetInstance fetches one instance by ID.
func (c *Client) GetInstance(ctx context.Context, id string) (*apitypes.Instance, error) {
	return c.doInstance(ctx, http.MethodGet, "/v1/instances/"+id, nil)
}

// ExposePort opens a TCP port on the instance's IP for routed clients.
func (c *Client) ExposePort(ctx context.Context, id string, port int64) (*apitypes.Instance, error) {
	body, err := json.Marshal(&apitypes.ExposePortRequest{Port: port})
	if err != nil {
		return nil, err
	}
	return c.doInstance(ctx, http.MethodPost, "/v1/instances/"+id+"/ports", bytes.NewReader(body))
}

// DestroyInstance tears down one instance by ID.
func (c *Client) DestroyInstance(ctx context.Context, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.base+"/v1/instances/"+id, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("contacting kata-server at %s: %w", c.base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(resp.Body)
		return apiError(resp, data)
	}
	return nil
}

// HasImage reports whether the server's blob store already holds the image
// named by digest ("sha256:<hex>").
func (c *Client) HasImage(ctx context.Context, digest string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.base+"/v1/images/"+digest, nil)
	if err != nil {
		return false, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, fmt.Errorf("contacting kata-server at %s: %w", c.base, err)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, &APIError{Status: resp.StatusCode, Message: fmt.Sprintf("server returned %s", resp.Status)}
	}
}

// UploadImage streams a local image file into the server's blob store as
// digest ("sha256:<hex>" of the content). size sets Content-Length.
func (c *Client) UploadImage(ctx context.Context, digest string, r io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.base+"/v1/images/"+digest, r)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := c.long.Do(req)
	if err != nil {
		return fmt.Errorf("uploading image to kata-server at %s: %w", c.base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(resp.Body)
		return apiError(resp, data)
	}
	return nil
}

// Exec runs a command inside an instance via the guest agent and returns
// its outcome. Uses the no-timeout client: commands run for as long as they
// take, bounded by ctx and the request's timeout_seconds.
func (c *Client) Exec(ctx context.Context, id string, execReq *apitypes.ExecRequest) (*apitypes.ExecResult, error) {
	body, err := json.Marshal(execReq)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/instances/"+id+"/exec", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.long.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contacting kata-server at %s: %w", c.base, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiError(resp, data)
	}
	var res apitypes.ExecResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, fmt.Errorf("decoding server response: %w", err)
	}
	return &res, nil
}

// ListInstances fetches all instances, optionally filtered by environment.
func (c *Client) ListInstances(ctx context.Context, environment string) ([]apitypes.Instance, error) {
	path := "/v1/instances"
	if environment != "" {
		path += "?environment=" + url.QueryEscape(environment)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contacting kata-server at %s: %w", c.base, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiError(resp, data)
	}
	var instances []apitypes.Instance
	if err := json.Unmarshal(data, &instances); err != nil {
		return nil, fmt.Errorf("decoding server response: %w", err)
	}
	return instances, nil
}

// apiError decodes a non-2xx response body into an APIError.
func apiError(resp *http.Response, body []byte) error {
	var errResp apitypes.ErrorResponse
	if json.Unmarshal(body, &errResp) == nil && errResp.Error != "" {
		return &APIError{Status: resp.StatusCode, Message: errResp.Error}
	}
	return &APIError{Status: resp.StatusCode, Message: fmt.Sprintf("server returned %s", resp.Status)}
}

func (c *Client) doInstance(ctx context.Context, method, path string, body io.Reader) (*apitypes.Instance, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contacting kata-server at %s: %w", c.base, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, apiError(resp, data)
	}

	var inst apitypes.Instance
	if err := json.Unmarshal(data, &inst); err != nil {
		return nil, fmt.Errorf("decoding server response: %w", err)
	}
	return &inst, nil
}
