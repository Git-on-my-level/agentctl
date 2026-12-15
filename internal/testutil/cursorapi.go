package testutil

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// CursorAPIRequest is one request the fake Cloud Agents API received.
type CursorAPIRequest struct {
	Method, Path, Authorization string
	Body                        map[string]any
}

// CursorAPIError is a scripted API refusal.
type CursorAPIError struct {
	Status        int
	Code, Message string
}

// CursorAPI is an in-memory Cloud Agents API (v1) for tests: agents, runs,
// follow-ups and cancellation, keyed by one accepted API key.
type CursorAPI struct {
	Server *httptest.Server
	Key    string

	mu       sync.Mutex
	requests []CursorAPIRequest
	agents   map[string]*cursorAgent

	// RunningPolls is how many reads report RUNNING before a run ends.
	RunningPolls int
	// FinalStatus ends each run; FINISHED by default.
	FinalStatus string
	// Results answer runs in order; the last one repeats.
	Results       []string
	Branch, PRURL string
	// CreateErrors refuse creates in order before one succeeds.
	CreateErrors []CursorAPIError
	// DropCreateResponse applies the first create but fails its response.
	DropCreateResponse bool
	// CreateBody, when set, applies the next create and answers 201 with
	// this raw body instead of the documented JSON.
	CreateBody *string
	// ReadError refuses every agent and run read.
	ReadError *CursorAPIError
	// FollowUpError refuses follow-ups.
	FollowUpError *CursorAPIError
	// CancelError refuses run cancellation.
	CancelError *CursorAPIError
	// HoldFollowUp applies a follow-up, then holds its response until the
	// client goes away, as a POST that was cut off after Cursor accepted it.
	HoldFollowUp bool
	// FollowUpGate, when set, holds each follow-up before Cursor applies it
	// until the channel closes.
	FollowUpGate chan struct{}
	// OnRunPoll runs after each run read with the poll count.
	OnRunPoll func(poll int)
}

type cursorAgent struct {
	id    string
	runs  []*cursorRun
	polls int
}

type cursorRun struct {
	id, status, result string
}

// NewCursorAPI starts a fake that accepts key.
func NewCursorAPI(t testing.TB, key string) *CursorAPI {
	t.Helper()
	api := &CursorAPI{Key: key, agents: map[string]*cursorAgent{}, FinalStatus: "FINISHED", Results: []string{"FINAL ANSWER"}}
	api.Server = httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(api.Server.Close)
	return api
}

// Requests returns a copy of the received requests.
func (api *CursorAPI) Requests() []CursorAPIRequest {
	api.mu.Lock()
	defer api.mu.Unlock()
	return append([]CursorAPIRequest(nil), api.requests...)
}

// Count counts requests with method and a path containing fragment.
func (api *CursorAPI) Count(method, fragment string) int {
	count := 0
	for _, request := range api.Requests() {
		if request.Method == method && strings.Contains(request.Path, fragment) {
			count++
		}
	}
	return count
}

// Set changes the fake's script under its lock. Use it once the server has
// handled a request; the test and handler goroutines otherwise race.
func (api *CursorAPI) Set(change func(api *CursorAPI)) {
	api.mu.Lock()
	defer api.mu.Unlock()
	change(api)
}

// AgentIDs lists created agents.
func (api *CursorAPI) AgentIDs() []string {
	api.mu.Lock()
	defer api.mu.Unlock()
	ids := make([]string, 0, len(api.agents))
	for id := range api.agents {
		ids = append(ids, id)
	}
	return ids
}

func (api *CursorAPI) serve(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(data, &body)
	api.mu.Lock()
	defer api.mu.Unlock()
	api.requests = append(api.requests, CursorAPIRequest{Method: r.Method, Path: r.URL.Path, Authorization: r.Header.Get("Authorization"), Body: body})
	if r.Header.Get("Authorization") != "Bearer "+api.Key {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"code": "error", "message": "Invalid API key"})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/me":
		writeJSON(w, http.StatusOK, map[string]any{"apiKeyName": "test", "userId": 42, "userEmail": "owner@example.com"})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/agents":
		api.create(w, body)
	case len(parts) >= 3 && parts[0] == "v1" && parts[1] == "agents":
		agent := api.agents[parts[2]]
		if api.ReadError != nil && r.Method == http.MethodGet {
			apiError(w, *api.ReadError)
			return
		}
		if agent == nil {
			apiError(w, CursorAPIError{http.StatusNotFound, "agent_not_found", "agent not found"})
			return
		}
		switch {
		case r.Method == http.MethodGet && len(parts) == 3:
			writeJSON(w, http.StatusOK, api.agentJSON(agent))
		case r.Method == http.MethodPost && len(parts) == 4 && parts[3] == "runs":
			api.followUp(w, r, agent)
		case r.Method == http.MethodGet && len(parts) == 5 && parts[3] == "runs":
			api.readRun(w, agent, parts[4])
		case r.Method == http.MethodPost && len(parts) == 6 && parts[3] == "runs" && parts[5] == "cancel":
			run := agent.run(parts[4])
			if api.CancelError != nil {
				apiError(w, *api.CancelError)
				return
			}
			if run == nil || terminal(run.status) {
				apiError(w, CursorAPIError{http.StatusConflict, "run_not_cancellable", "run is not active"})
				return
			}
			run.status = "CANCELLED"
			writeJSON(w, http.StatusOK, map[string]any{"id": run.id})
		default:
			apiError(w, CursorAPIError{http.StatusNotFound, "not_found", "no route"})
		}
	default:
		apiError(w, CursorAPIError{http.StatusNotFound, "not_found", "no route"})
	}
}

func (api *CursorAPI) create(w http.ResponseWriter, body map[string]any) {
	if len(api.CreateErrors) != 0 {
		failure := api.CreateErrors[0]
		api.CreateErrors = api.CreateErrors[1:]
		apiError(w, failure)
		return
	}
	id, _ := body["agentId"].(string)
	if id == "" {
		apiError(w, CursorAPIError{http.StatusBadRequest, "validation_error", "agentId required by this fake"})
		return
	}
	if api.agents[id] != nil {
		apiError(w, CursorAPIError{http.StatusConflict, "agent_id_conflict", "agent exists"})
		return
	}
	agent := &cursorAgent{id: id}
	agent.runs = append(agent.runs, &cursorRun{id: "run-1", status: "CREATING"})
	api.agents[id] = agent
	if body := api.CreateBody; body != nil {
		api.CreateBody = nil
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, *body)
		return
	}
	if api.DropCreateResponse {
		api.DropCreateResponse = false
		apiError(w, CursorAPIError{http.StatusBadGateway, "upstream_error", "gateway lost the response"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"agent": api.agentJSON(agent), "run": map[string]any{"id": "run-1", "agentId": id, "status": "CREATING"}})
}

func (api *CursorAPI) followUp(w http.ResponseWriter, r *http.Request, agent *cursorAgent) {
	if gate := api.FollowUpGate; gate != nil {
		api.mu.Unlock()
		<-gate
		api.mu.Lock()
	}
	if api.FollowUpError != nil {
		apiError(w, *api.FollowUpError)
		return
	}
	if latest := agent.runs[len(agent.runs)-1]; !terminal(latest.status) {
		apiError(w, CursorAPIError{http.StatusConflict, "agent_busy", "a run is active"})
		return
	}
	run := &cursorRun{id: fmt.Sprintf("run-%d", len(agent.runs)+1), status: "CREATING"}
	agent.runs = append(agent.runs, run)
	agent.polls = 0
	if api.HoldFollowUp {
		api.mu.Unlock()
		<-r.Context().Done()
		api.mu.Lock()
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": map[string]any{"id": run.id, "agentId": agent.id, "status": run.status}})
}

func (api *CursorAPI) readRun(w http.ResponseWriter, agent *cursorAgent, id string) {
	run := agent.run(id)
	if run == nil {
		apiError(w, CursorAPIError{http.StatusNotFound, "run_not_found", "run not found"})
		return
	}
	if !terminal(run.status) {
		agent.polls++
		if agent.polls > api.RunningPolls {
			run.status = api.FinalStatus
			index := min(len(agent.runs), len(api.Results)) - 1
			if index >= 0 && run.status == "FINISHED" {
				run.result = api.Results[index]
			}
		} else {
			run.status = "RUNNING"
		}
	}
	value := map[string]any{"id": run.id, "agentId": agent.id, "status": run.status}
	if run.result != "" {
		value["result"] = run.result
	}
	if api.Branch != "" && (terminal(run.status) || agent.polls > 1) {
		branch := map[string]any{"repoUrl": "github.com/owner/project", "branch": api.Branch}
		if api.PRURL != "" && terminal(run.status) {
			branch["prUrl"] = api.PRURL
		}
		value["git"] = map[string]any{"branches": []any{branch}}
	}
	if hook := api.OnRunPoll; hook != nil {
		polls := agent.polls
		api.mu.Unlock()
		hook(polls)
		api.mu.Lock()
	}
	writeJSON(w, http.StatusOK, value)
}

func (api *CursorAPI) agentJSON(agent *cursorAgent) map[string]any {
	status := "IDLE"
	latest := agent.runs[len(agent.runs)-1]
	if !terminal(latest.status) {
		status = "ACTIVE"
	}
	return map[string]any{"id": agent.id, "status": status, "url": "https://cursor.com/agents/" + agent.id, "latestRunId": latest.id}
}

func (agent *cursorAgent) run(id string) *cursorRun {
	for _, run := range agent.runs {
		if run.id == id {
			return run
		}
	}
	return nil
}

func terminal(status string) bool {
	switch status {
	case "FINISHED", "ERROR", "CANCELLED", "EXPIRED":
		return true
	}
	return false
}

func apiError(w http.ResponseWriter, failure CursorAPIError) {
	writeJSON(w, failure.Status, map[string]any{"error": map[string]any{"code": failure.Code, "message": failure.Message}})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
