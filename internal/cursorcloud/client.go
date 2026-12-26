// Package cursorcloud is agentctl's client for the Cursor Cloud Agents API
// (v1, https://api.cursor.com). It is the native authority of the
// cursor-cloud harness: there is no cursor-agent flag that submits a cloud
// agent, so agentctl itself runs as the native process (see helper.go) under
// the account's launcher, which supplies CURSOR_API_KEY.
//
// The client never logs, stores or echoes the API key, and it never writes
// prompt or answer text anywhere but the helper's own stdout, which the
// cursor-cloud adapter reduces to lifecycle lines and the final answer.
package cursorcloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// DefaultBaseURL is the documented Cloud Agents API origin.
const DefaultBaseURL = "https://api.cursor.com"

// Run statuses (GET /v1/agents/{id}/runs/{runId}).
const (
	RunCreating                 = "CREATING"
	RunRunning                  = "RUNNING"
	RunWaitingForBackgroundWork = "WAITING_FOR_BACKGROUND_WORK"
	RunFinished                 = "FINISHED"
	RunError                    = "ERROR"
	RunCancelled                = "CANCELLED"
	RunExpired                  = "EXPIRED"
)

// RunTerminal reports a run status that ends the run.
func RunTerminal(status string) bool {
	switch status {
	case RunFinished, RunError, RunCancelled, RunExpired:
		return true
	}
	return false
}

// responseLimit bounds one API response body. A run's final reply is the
// largest field agentctl reads; larger bodies fail closed.
const responseLimit = 8 << 20

// Client calls the Cloud Agents API with one API key.
type Client struct {
	BaseURL string
	Key     string
	HTTP    *http.Client
}

// APIError is a non-2xx API response or a transport failure. Message is the
// API's own message, bounded and with the key removed; it never holds
// request bodies.
type APIError struct {
	Status     int    // 0 for a transport failure
	Code       string // the API's error.code, or "transport"
	Message    string
	RetryAfter time.Duration
	// Ambiguous marks a failure after which the server may have applied the
	// request: a transport error, timeout or 5xx.
	Ambiguous bool
}

func (e *APIError) Error() string {
	if e.Status == 0 {
		return "cursor cloud API request failed: " + e.Message
	}
	return fmt.Sprintf("cursor cloud API %d %s: %s", e.Status, e.Code, e.Message)
}

// Me is GET /v1/me reduced to what agentctl may report: whether the key is a
// user key. E-mail, names and user IDs are never decoded.
type Me struct {
	UserKey bool
}

// Agent is the durable agent record.
type Agent struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	URL         string `json:"url"`
	LatestRunID string `json:"latestRunId"`
}

// GitBranch is one entry of a run's git.branches.
type GitBranch struct {
	RepoURL string `json:"repoUrl"`
	Branch  string `json:"branch,omitempty"`
	PRURL   string `json:"prUrl,omitempty"`
}

// Run is one prompt's execution on an agent.
type Run struct {
	ID      string `json:"id"`
	AgentID string `json:"agentId"`
	Status  string `json:"status"`
	Result  string `json:"result"`
	Git     *struct {
		Branches []GitBranch `json:"branches"`
	} `json:"git"`
}

// Branches returns the run's pushed branches, if any.
func (r Run) Branches() []GitBranch {
	if r.Git == nil {
		return nil
	}
	return r.Git.Branches
}

// ModelSelection is the create request's model object.
type ModelSelection struct {
	ID     string       `json:"id"`
	Params []ModelParam `json:"params,omitempty"`
}

// ModelParam is one model parameter.
type ModelParam struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

// Repo is one create request repository.
type Repo struct {
	URL         string `json:"url"`
	StartingRef string `json:"startingRef,omitempty"`
}

// CreateRequest is POST /v1/agents. AgentID makes create idempotent: a repeat
// with the same ID returns 409 agent_id_conflict instead of a duplicate.
type CreateRequest struct {
	AgentID string          `json:"agentId"`
	Prompt  promptBody      `json:"prompt"`
	Model   *ModelSelection `json:"model,omitempty"`
	Repos   []Repo          `json:"repos"`
}

type promptBody struct {
	Text string `json:"text"`
}

// CreateResponse is the created agent and its initial run.
type CreateResponse struct {
	Agent Agent `json:"agent"`
	Run   Run   `json:"run"`
}

// Me checks the key with GET /v1/me.
func (c *Client) Me(ctx context.Context) (Me, error) {
	var body struct {
		UserID json.RawMessage `json:"userId"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/me", nil, &body); err != nil {
		return Me{}, err
	}
	return Me{UserKey: len(body.UserID) != 0 && string(body.UserID) != "null"}, nil
}

// CreateAgent creates an agent and enqueues its first run.
func (c *Client) CreateAgent(ctx context.Context, agentID, prompt string, model *ModelSelection, repo Repo) (CreateResponse, error) {
	var out CreateResponse
	err := c.do(ctx, http.MethodPost, "/v1/agents", CreateRequest{AgentID: agentID, Prompt: promptBody{Text: prompt}, Model: model, Repos: []Repo{repo}}, &out)
	return out, err
}

// GetAgent reads an agent.
func (c *Client) GetAgent(ctx context.Context, agentID string) (Agent, error) {
	var out Agent
	err := c.do(ctx, http.MethodGet, "/v1/agents/"+url.PathEscape(agentID), nil, &out)
	return out, err
}

// GetRun reads one run.
func (c *Client) GetRun(ctx context.Context, agentID, runID string) (Run, error) {
	var out Run
	err := c.do(ctx, http.MethodGet, "/v1/agents/"+url.PathEscape(agentID)+"/runs/"+url.PathEscape(runID), nil, &out)
	return out, err
}

// FollowUp starts a new run on an idle agent. It is not idempotent.
func (c *Client) FollowUp(ctx context.Context, agentID, prompt string) (Run, error) {
	var out struct {
		Run Run `json:"run"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/agents/"+url.PathEscape(agentID)+"/runs", map[string]any{"prompt": promptBody{Text: prompt}}, &out)
	return out.Run, err
}

// CancelRun cancels an active run. Cancelling a terminal run returns 409
// run_not_cancellable.
func (c *Client) CancelRun(ctx context.Context, agentID, runID string) error {
	return c.do(ctx, http.MethodPost, "/v1/agents/"+url.PathEscape(agentID)+"/runs/"+url.PathEscape(runID)+"/cancel", nil, nil)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return &APIError{Code: "encode", Message: "encode request"}
		}
		body = bytes.NewReader(data)
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, body)
	if err != nil {
		return &APIError{Code: "request", Message: "build request"}
	}
	request.Header.Set("Authorization", "Bearer "+c.Key)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "agentctl-cursor-cloud")
	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	response, err := client.Do(request)
	if err != nil {
		return &APIError{Code: "transport", Message: c.clean(transportMessage(err)), Ambiguous: true}
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, responseLimit+1))
	if err != nil {
		return &APIError{Status: response.StatusCode, Code: "transport", Message: "read response", Ambiguous: true}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return c.responseError(response, data)
	}
	// A 2xx the client cannot read was still accepted: callers must treat the
	// outcome as unknown, never as a refusal.
	if len(data) > responseLimit {
		return &APIError{Status: response.StatusCode, Code: "response_too_large", Message: "response exceeds 8 MiB", Ambiguous: true}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &APIError{Status: response.StatusCode, Code: "invalid_response", Message: "response is not the documented JSON", Ambiguous: true}
	}
	return nil
}

func (c *Client) responseError(response *http.Response, data []byte) error {
	failure := &APIError{Status: response.StatusCode, Ambiguous: response.StatusCode >= 500}
	// Documented shapes: {"error":{"code","message"}}, or for a failed key
	// {"code","message"} at the top level.
	var body struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &body) == nil {
		if body.Error != nil {
			failure.Code, failure.Message = body.Error.Code, body.Error.Message
		} else {
			failure.Code, failure.Message = body.Code, body.Message
		}
	}
	if response.StatusCode == http.StatusUnauthorized && (failure.Code == "" || failure.Code == "error") {
		failure.Code = "unauthorized"
	}
	if failure.Code == "" {
		failure.Code = "http_" + strconv.Itoa(response.StatusCode)
	}
	failure.Code = safeCode(failure.Code)
	failure.Message = c.clean(failure.Message)
	if failure.Message == "" {
		failure.Message = http.StatusText(response.StatusCode)
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(response.Header.Get("Retry-After"))); err == nil && seconds > 0 {
		failure.RetryAfter = time.Duration(min(seconds, 300)) * time.Second
	}
	return failure
}

// clean bounds an API or transport message and removes the key, which an
// API never echoes but a proxy might.
func (c *Client) clean(message string) string {
	if c.Key != "" {
		message = strings.ReplaceAll(message, c.Key, "[redacted]")
	}
	return BoundText(strings.TrimSpace(message), 512)
}

func transportMessage(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "request cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "request timed out"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		// The URL holds no secret; the wrapped cause names the failure.
		return urlErr.Err.Error()
	}
	return err.Error()
}

// safeCode keeps an API error code only when it is a short identifier.
func safeCode(code string) string {
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 64 {
		return "unknown"
	}
	for _, r := range code {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
			return "unknown"
		}
	}
	return code
}

// BoundText cuts text to limit bytes on a UTF-8 boundary.
func BoundText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}
