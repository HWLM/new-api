package ratio_setting

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFormatMatchingModelNameStrips1MSuffix(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "claude-sonnet-5[1m]", want: "claude-sonnet-5"},
		{in: "claude-sonnet-5[1M]", want: "claude-sonnet-5"},
		{in: "claude-opus-5-6[1M][1m]", want: "claude-opus-5-6"},
		{in: "gemini-2.5-pro-thinking-1024[1m]", want: "gemini-2.5-pro-thinking-*"},
		{in: "claude-sonnet-5", want: "claude-sonnet-5"},
	}

	for _, tc := range tests {
		require.Equal(t, tc.want, FormatMatchingModelName(tc.in))
	}
}
