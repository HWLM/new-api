package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRelayErrorHandlerToClaudeErrorNeverReturnsNilType(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantType   string
		wantMsg    string
	}{
		{
			name:       "upstream 400 with message only defaults to upstream_error",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"Unsupported MCP Agent model"}}`,
			wantType:   "upstream_error",
			wantMsg:    "Unsupported MCP Agent model",
		},
		{
			name:       "upstream anthropic 400 with type and no code preserves type",
			statusCode: http.StatusBadRequest,
			body:       `{"type":"error","error":{"type":"invalid_request_error","message":"Unsupported MCP Agent model"}}`,
			wantType:   "invalid_request_error",
			wantMsg:    "Unsupported MCP Agent model",
		},
		{
			name:       "upstream openai 404 with code preserves code",
			statusCode: http.StatusNotFound,
			body:       `{"error":{"type":"invalid_request_error","code":"model_not_found","message":"The model does not exist"}}`,
			wantType:   "model_not_found",
			wantMsg:    "The model does not exist",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: tc.statusCode,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			apiErr := RelayErrorHandler(context.Background(), resp, false)
			require.NotNil(t, apiErr)
			claudeErr := apiErr.ToClaudeError()
			require.Equal(t, tc.wantType, claudeErr.Type)
			require.NotEqual(t, "<nil>", claudeErr.Type)
			require.Equal(t, tc.wantMsg, claudeErr.Message)
		})
	}
}
