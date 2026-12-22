package middleware

import (
	"regexp"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewClaudeRequestIdShapeAndUniqueness(t *testing.T) {
	shape := regexp.MustCompile(`^req_01[A-Za-z0-9]{22}$`)
	first := common.NewClaudeRequestId()
	second := common.NewClaudeRequestId()
	require.Regexp(t, shape, first)
	require.Regexp(t, shape, second)
	assert.NotEqual(t, first, second)
}
