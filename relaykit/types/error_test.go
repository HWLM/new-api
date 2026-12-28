package types

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewAPIErrorToClaudeError(t *testing.T) {
	var typedNilStr *string

	t.Run("via WithOpenAIError", func(t *testing.T) {
		tests := []struct {
			name       string
			openAIErr  OpenAIError
			statusCode int
			wantType   string
		}{
			{
				name: "missing code and type defaults to upstream_error",
				openAIErr: OpenAIError{
					Message: "Unsupported MCP Agent model",
					Type:    "",
					Code:    nil,
				},
				statusCode: http.StatusBadRequest,
				wantType:   "upstream_error",
			},
			{
				name: "anthropic upstream error with type and nil code preserves upstream type",
				openAIErr: OpenAIError{
					Message: "Unsupported MCP Agent model",
					Type:    "invalid_request_error",
					Code:    nil,
				},
				statusCode: http.StatusBadRequest,
				wantType:   "invalid_request_error",
			},
			{
				name: "upstream rate limit type with empty code preserves type",
				openAIErr: OpenAIError{
					Message: "too many requests",
					Type:    "rate_limit_error",
					Code:    "",
				},
				statusCode: http.StatusTooManyRequests,
				wantType:   "rate_limit_error",
			},
			{
				name: "explicit non-empty code stays backwards compatible",
				openAIErr: OpenAIError{
					Message: "model not found",
					Type:    "invalid_request_error",
					Code:    "model_not_found",
				},
				statusCode: http.StatusNotFound,
				wantType:   "model_not_found",
			},
			{
				name: "typed nil code never renders <nil>",
				openAIErr: OpenAIError{
					Message: "internal error",
					Type:    "",
					Code:    typedNilStr,
				},
				statusCode: http.StatusInternalServerError,
				wantType:   "upstream_error",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				apiErr := WithOpenAIError(tc.openAIErr, tc.statusCode)
				claudeErr := apiErr.ToClaudeError()
				require.Equal(t, tc.wantType, claudeErr.Type)
				require.NotEqual(t, "<nil>", claudeErr.Type)
				require.Equal(t, tc.openAIErr.Message, claudeErr.Message)
			})
		}
	})

	t.Run("empty code and empty type fall back by status code", func(t *testing.T) {
		cases := []struct {
			statusCode int
			wantType   string
		}{
			{http.StatusBadRequest, "invalid_request_error"},
			{http.StatusUnauthorized, "authentication_error"},
			{http.StatusForbidden, "permission_error"},
			{http.StatusNotFound, "not_found_error"},
			{http.StatusRequestEntityTooLarge, "request_too_large"},
			{http.StatusTooManyRequests, "rate_limit_error"},
			{529, "overloaded_error"},
			{http.StatusInternalServerError, "api_error"},
		}
		for _, tc := range cases {
			apiErr := &NewAPIError{
				Err:        errors.New("boom"),
				RelayError: OpenAIError{Message: "boom", Type: "", Code: nil},
				errorType:  ErrorTypeOpenAIError,
				StatusCode: tc.statusCode,
			}
			claudeErr := apiErr.ToClaudeError()
			require.Equal(t, tc.wantType, claudeErr.Type)
			require.NotEqual(t, "<nil>", claudeErr.Type)
		}
	})
}
