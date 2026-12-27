package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestHandler() *StreamableHTTPHandler {
	return NewStreamableHTTPHandler(sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    "test-server",
		Version: "1.0.0",
	}, nil))
}

func newTestStatelessHandler() *StreamableHTTPHandler {
	server := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    "test-server",
		Version: "1.0.0",
	}, nil)
	server.AddTool(&sdkmcp.Tool{
		Name:        "ping",
		Description: "returns pong",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "pong"}},
		}, nil
	})
	return NewStreamableHTTPHandlerWithOptions(server, StreamableHTTPOptions{Stateless: true})
}

func postStreamable(t *testing.T, handler http.Handler, body string, sessionID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func initializeBody(id int) string {
	return `{"jsonrpc":"2.0","id":` + strconv.Itoa(id) + `,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`
}

func TestStreamableHTTPHandler_RejectsInvalidJSON(t *testing.T) {
	rec := postStreamable(t, newTestHandler(), "not json", "")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestStreamableHTTPHandler_RejectsDisallowedOrigin(t *testing.T) {
	t.Setenv("MCP_ALLOWED_ORIGINS", "https://allowed.example")
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(initializeBody(1)))
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	newTestHandler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestStreamableHTTPHandler_AllowsConfiguredOrigin(t *testing.T) {
	t.Setenv("MCP_ALLOWED_ORIGINS", "https://allowed.example")
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(initializeBody(1)))
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://allowed.example")
	rec := httptest.NewRecorder()
	newTestHandler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestStreamableHTTPHandler_RejectsOversizedBody(t *testing.T) {
	body := append([]byte(`{"jsonrpc":"2.0","id":1,"method":"`), bytes.Repeat([]byte("a"), maxStreamableRequestBody+1)...)
	rec := postStreamable(t, newTestHandler(), string(body), "")
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
}

func TestStreamableHTTPHandler_InitializeCreatesSession(t *testing.T) {
	rec := postStreamable(t, newTestHandler(), initializeBody(1), "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	assert.NotEmpty(t, rec.Header().Get("Mcp-Session-Id"))

	var response struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, "2025-06-18", response.Result.ProtocolVersion)
	assert.Equal(t, "test-server", response.Result.ServerInfo.Name)
}

func TestStreamableHTTPHandler_InitializedNotificationReturnsAccepted(t *testing.T) {
	handler := newTestHandler()
	initialize := postStreamable(t, handler, initializeBody(1), "")
	require.Equal(t, http.StatusOK, initialize.Code)
	sessionID := initialize.Header().Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	rec := postStreamable(t, handler, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, sessionID)
	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Empty(t, rec.Body.Bytes())
}

func TestStreamableHTTPHandler_RejectsNonJSONContentType(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(initializeBody(1)))
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	newTestHandler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
}

func TestStreamableHTTPHandler_AcceptsJSONContentTypeWithParameters(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(initializeBody(1)))
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	rec := httptest.NewRecorder()
	newTestHandler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestStreamableHTTPHandler_APIKeyMiddlewareRejectsMissingKey(t *testing.T) {
	handler := APIKeyAuth("secret")(newTestHandler())
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(initializeBody(1)))
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestStreamableHTTPHandler_RequiresBothAcceptTypes(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(initializeBody(1)))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	newTestHandler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestStreamableHTTPHandler_DeleteSession(t *testing.T) {
	handler := newTestHandler()
	initialize := postStreamable(t, handler, initializeBody(1), "")
	require.Equal(t, http.StatusOK, initialize.Code)
	sessionID := initialize.Header().Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	req := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	req.Header.Set("Mcp-Session-Id", sessionID)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNoContent, rec.Code)
}

func TestStreamableHTTPHandler_RejectsUnknownSession(t *testing.T) {
	req := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	req.Header.Set("Mcp-Session-Id", "unknown-session")
	rec := httptest.NewRecorder()
	newTestHandler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// TestStreamableHTTPHandler_CrossOriginProtection characterizes the SDK-level
// cross-origin check behind originAllowed: a browser-marked cross-site POST is
// refused, while non-browser, same-origin and trusted-origin POSTs pass.
func TestStreamableHTTPHandler_CrossOriginProtection(t *testing.T) {
	tests := []struct {
		name       string
		allowed    string
		origin     string
		fetchSite  string
		wantStatus int
		wantInBody string
	}{
		{
			name:       "cross-site fetch metadata without Origin is refused",
			fetchSite:  "cross-site",
			wantStatus: http.StatusForbidden,
			wantInBody: "cross-origin request detected",
		},
		{
			name:       "same-site fetch metadata without Origin is refused",
			fetchSite:  "same-site",
			wantStatus: http.StatusForbidden,
			wantInBody: "cross-origin request detected",
		},
		{
			name:       "trusted Origin with cross-site fetch metadata passes",
			allowed:    "https://allowed.example",
			origin:     "https://allowed.example",
			fetchSite:  "cross-site",
			wantStatus: http.StatusOK,
		},
		{
			name:       "trusted Origin that differs from Host passes without fetch metadata",
			allowed:    "https://allowed.example",
			origin:     "https://allowed.example",
			wantStatus: http.StatusOK,
		},
		{
			name:       "same-origin fetch metadata passes",
			fetchSite:  "same-origin",
			wantStatus: http.StatusOK,
		},
		{
			name:       "user-initiated fetch metadata passes",
			fetchSite:  "none",
			wantStatus: http.StatusOK,
		},
		{
			name:       "non-browser request without Origin or fetch metadata passes",
			wantStatus: http.StatusOK,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("MCP_ALLOWED_ORIGINS", tt.allowed)
			req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(initializeBody(1)))
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Content-Type", "application/json")
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			if tt.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tt.fetchSite)
			}
			rec := httptest.NewRecorder()
			newTestHandler().ServeHTTP(rec, req)
			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantInBody != "" {
				assert.Contains(t, rec.Body.String(), tt.wantInBody)
			}
		})
	}
}

func TestStreamableHTTPHandler_StatelessInitializeOmitsSessionID(t *testing.T) {
	rec := postStreamable(t, newTestStatelessHandler(), initializeBody(1), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	assert.Empty(t, rec.Header().Get("Mcp-Session-Id"))

	var response struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, "2025-06-18", response.Result.ProtocolVersion)
	assert.Equal(t, "test-server", response.Result.ServerInfo.Name)
}

func TestStreamableHTTPHandler_StatelessInitializedNotification(t *testing.T) {
	rec := postStreamable(t, newTestStatelessHandler(), `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "")
	assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Empty(t, rec.Body.Bytes())
	assert.Empty(t, rec.Header().Get("Mcp-Session-Id"))
}

func TestStreamableHTTPHandler_StatelessDirectToolsWithoutInitialize(t *testing.T) {
	handler := newTestStatelessHandler()

	listRec := postStreamable(t, handler, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "")
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	assert.Empty(t, listRec.Header().Get("Mcp-Session-Id"))

	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Result.Tools, 1)
	assert.Equal(t, "ping", listResp.Result.Tools[0].Name)

	callRec := postStreamable(t, handler, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ping","arguments":{}}}`, "")
	require.Equal(t, http.StatusOK, callRec.Code, callRec.Body.String())
	assert.Empty(t, callRec.Header().Get("Mcp-Session-Id"))

	var callResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(callRec.Body.Bytes(), &callResp))
	require.Len(t, callResp.Result.Content, 1)
	assert.Equal(t, "pong", callResp.Result.Content[0].Text)
}

func TestStreamableHTTPHandler_StatelessIgnoresStaleSessionID(t *testing.T) {
	handler := newTestStatelessHandler()

	listRec := postStreamable(t, handler, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "stale-expired-session")
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	assert.Empty(t, listRec.Header().Get("Mcp-Session-Id"))

	callRec := postStreamable(t, handler, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ping","arguments":{}}}`, "stale-expired-session")
	require.Equal(t, http.StatusOK, callRec.Code, callRec.Body.String())
	assert.Empty(t, callRec.Header().Get("Mcp-Session-Id"))
}

func TestStreamableHTTPHandler_StatelessRejectsGETAndDELETE(t *testing.T) {
	handler := newTestStatelessHandler()

	getReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	getReq.Header.Set("Accept", "text/event-stream")
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	assert.Equal(t, http.StatusMethodNotAllowed, getRec.Code)
	assert.Equal(t, "POST", getRec.Header().Get("Allow"))

	for _, sessionID := range []string{"", "stale-session"} {
		delReq := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
		if sessionID != "" {
			delReq.Header.Set("Mcp-Session-Id", sessionID)
		}
		delRec := httptest.NewRecorder()
		handler.ServeHTTP(delRec, delReq)
		assert.Equal(t, http.StatusMethodNotAllowed, delRec.Code)
		assert.Equal(t, "POST", delRec.Header().Get("Allow"))
	}
}

func TestStreamableHTTPHandler_StatelessPreservesSecurityChecks(t *testing.T) {
	t.Run("disallowed origin", func(t *testing.T) {
		t.Setenv("MCP_ALLOWED_ORIGINS", "https://allowed.example")
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(initializeBody(1)))
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		newTestStatelessHandler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("oversized body", func(t *testing.T) {
		body := append([]byte(`{"jsonrpc":"2.0","id":1,"method":"`), bytes.Repeat([]byte("a"), maxStreamableRequestBody+1)...)
		rec := postStreamable(t, newTestStatelessHandler(), string(body), "")
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	t.Run("non-json content type", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(initializeBody(1)))
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()
		newTestStatelessHandler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	})

	t.Run("bearer auth rejects missing key", func(t *testing.T) {
		handler := APIKeyAuth("secret")(newTestStatelessHandler())
		rec := postStreamable(t, handler, initializeBody(1), "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}
