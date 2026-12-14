package claude

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
)

const (
	pureClaudeSignatureGuardModeOff     = "off"
	pureClaudeSignatureGuardModeObserve = "observe"
	pureClaudeSignatureGuardModeEnforce = "enforce"

	pureClaudeSignatureGuardReasonMissing    = "missing"
	pureClaudeSignatureGuardReasonNotBase64  = "not_base64"
	pureClaudeSignatureGuardReasonTooShort   = "too_short"
	pureClaudeSignatureGuardReasonTooLong    = "too_long"
	pureClaudeSignatureGuardReasonBadHeader  = "bad_header"
	pureClaudeSignatureGuardMaxEncodedChars  = 200000
	pureClaudeSignatureGuardMinDecodedBytes  = 64
	pureClaudeSignatureGuardMaxDecodedBytes  = 1048576
	pureClaudeSignatureGuardErrorMessageFmt  = "messages.%d.content.%d: Invalid `signature` in `thinking` block"
	pureClaudeSignatureGuardInvalidErrorType = "invalid_request_error"

	// pureClaudeSignatureGuardEnforceBadHeader controls whether the soft
	// bad_header finding blocks requests in enforce mode. It stays false for now:
	// bad_header is only logged and counted as passed. Flip this to true once
	// sample analysis confirms the protobuf header expectation.
	pureClaudeSignatureGuardEnforceBadHeader = false
)

// pureClaudeSignatureGuardMode returns the effective signature guard mode.
// It only applies when pure_claude is on; unknown/empty values behave as off.
func pureClaudeSignatureGuardMode(info *relaycommon.RelayInfo) string {
	if info == nil || info.ChannelMeta == nil || !info.ChannelSetting.PureClaude {
		return pureClaudeSignatureGuardModeOff
	}
	switch strings.ToLower(strings.TrimSpace(info.ChannelSetting.SignatureGuard)) {
	case pureClaudeSignatureGuardModeObserve:
		return pureClaudeSignatureGuardModeObserve
	case pureClaudeSignatureGuardModeEnforce:
		return pureClaudeSignatureGuardModeEnforce
	default:
		return pureClaudeSignatureGuardModeOff
	}
}

// pureClaudeSignatureBlock is the guard's view of one content block: its type and
// the raw signature field (present/isString distinguish missing from non-string).
type pureClaudeSignatureBlock struct {
	blockType string
	signature string
	present   bool
	isString  bool
}

func pureClaudeSignatureBlockFromMap(block map[string]any) pureClaudeSignatureBlock {
	if block == nil {
		return pureClaudeSignatureBlock{}
	}
	blockType, _ := block["type"].(string)
	raw, present := block["signature"]
	signature, isString := raw.(string)
	return pureClaudeSignatureBlock{
		blockType: blockType,
		signature: signature,
		present:   present,
		isString:  isString,
	}
}

func pureClaudeSignatureBlockFromValue(value any) pureClaudeSignatureBlock {
	switch typed := value.(type) {
	case map[string]any:
		return pureClaudeSignatureBlockFromMap(typed)
	case dto.ClaudeMediaMessage:
		return pureClaudeSignatureBlock{
			blockType: typed.Type,
			signature: typed.Signature,
			present:   typed.Signature != "",
			isString:  true,
		}
	case *dto.ClaudeMediaMessage:
		if typed == nil {
			return pureClaudeSignatureBlock{}
		}
		return pureClaudeSignatureBlock{
			blockType: typed.Type,
			signature: typed.Signature,
			present:   typed.Signature != "",
			isString:  true,
		}
	default:
		return pureClaudeSignatureBlock{}
	}
}

func pureClaudeSignatureBlocks(content any) []pureClaudeSignatureBlock {
	switch typed := content.(type) {
	case []any:
		out := make([]pureClaudeSignatureBlock, len(typed))
		for i := range typed {
			out[i] = pureClaudeSignatureBlockFromValue(typed[i])
		}
		return out
	case []map[string]any:
		out := make([]pureClaudeSignatureBlock, len(typed))
		for i := range typed {
			out[i] = pureClaudeSignatureBlockFromMap(typed[i])
		}
		return out
	case []dto.ClaudeMediaMessage:
		out := make([]pureClaudeSignatureBlock, len(typed))
		for i := range typed {
			out[i] = pureClaudeSignatureBlockFromValue(typed[i])
		}
		return out
	case []*dto.ClaudeMediaMessage:
		out := make([]pureClaudeSignatureBlock, len(typed))
		for i := range typed {
			out[i] = pureClaudeSignatureBlockFromValue(typed[i])
		}
		return out
	default:
		return nil
	}
}

// pureClaudeSignatureBlockReason applies the guard rules in order and returns
// the first failing reason ("" when the block passes) plus the raw signature
// length for logging (never the signature content).
func pureClaudeSignatureBlockReason(block pureClaudeSignatureBlock) (string, int) {
	if !block.present || !block.isString || strings.TrimSpace(block.signature) == "" {
		return pureClaudeSignatureGuardReasonMissing, len(block.signature)
	}
	signature := block.signature
	if len(signature) > pureClaudeSignatureGuardMaxEncodedChars {
		// Oversized encoded input is rejected before decoding as a memory guard;
		// report it as too_long (behaviour is the same 400 as not_base64).
		return pureClaudeSignatureGuardReasonTooLong, len(signature)
	}
	decoded, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(signature)
		if err != nil {
			return pureClaudeSignatureGuardReasonNotBase64, len(signature)
		}
	}
	return pureClaudeSignatureDecodedReason(decoded), len(signature)
}

// pureClaudeSignatureDecodedReason classifies decoded signature bytes: length
// bounds first, then the protobuf header heuristic (wire type 0 or 2).
func pureClaudeSignatureDecodedReason(decoded []byte) string {
	if len(decoded) < pureClaudeSignatureGuardMinDecodedBytes {
		return pureClaudeSignatureGuardReasonTooShort
	}
	if len(decoded) > pureClaudeSignatureGuardMaxDecodedBytes {
		return pureClaudeSignatureGuardReasonTooLong
	}
	wireType := decoded[0] & 0x07
	if wireType != 0 && wireType != 2 {
		return pureClaudeSignatureGuardReasonBadHeader
	}
	return ""
}

// checkPureClaudeSignatureGuard inspects thinking blocks in assistant messages of
// a Claude-format request. Observe logs each hit and lets the request continue;
// enforce logs and returns a local 400 error for missing/not_base64/too_short/
// too_long (bad_header is soft and controlled by the constant above). It never
// inspects redacted_thinking.data. OpenAI-format requests do not call this.
func checkPureClaudeSignatureGuard(c *gin.Context, info *relaycommon.RelayInfo, request *dto.ClaudeRequest) *types.NewAPIError {
	mode := pureClaudeSignatureGuardMode(info)
	if mode == pureClaudeSignatureGuardModeOff || request == nil {
		return nil
	}
	for messageIndex := range request.Messages {
		message := &request.Messages[messageIndex]
		if !strings.EqualFold(message.Role, "assistant") {
			continue
		}
		blocks := pureClaudeSignatureBlocks(message.Content)
		for blockIndex := range blocks {
			block := blocks[blockIndex]
			if block.blockType != "thinking" {
				continue
			}
			reason, signatureLen := pureClaudeSignatureBlockReason(block)
			if reason == "" {
				continue
			}
			logPureClaudeSignatureGuardHit(c, info, mode, reason, messageIndex, blockIndex, signatureLen)
			if mode != pureClaudeSignatureGuardModeEnforce {
				continue
			}
			if reason == pureClaudeSignatureGuardReasonBadHeader && !pureClaudeSignatureGuardEnforceBadHeader {
				continue
			}
			return pureClaudeSignatureGuardError(messageIndex, blockIndex)
		}
	}
	return nil
}

func logPureClaudeSignatureGuardHit(c *gin.Context, info *relaycommon.RelayInfo, mode, reason string, messageIndex, blockIndex, signatureLen int) {
	channelID := 0
	model := ""
	if info != nil {
		if info.ChannelMeta != nil {
			channelID = info.ChannelId
			model = info.UpstreamModelName
		}
		if model == "" {
			model = info.OriginModelName
		}
	}
	message := fmt.Sprintf(
		"pure_claude signature guard hit: channel_id=%d model=%s mode=%s reason=%s message_index=%d block_index=%d signature_len=%d",
		channelID, model, mode, reason, messageIndex, blockIndex, signatureLen,
	)
	var ctx context.Context = context.Background()
	if c != nil {
		ctx = c
	}
	if mode == pureClaudeSignatureGuardModeEnforce {
		logger.LogWarn(ctx, message)
	} else {
		logger.LogInfo(ctx, message)
	}
}

func pureClaudeSignatureGuardError(messageIndex, blockIndex int) *types.NewAPIError {
	message := fmt.Sprintf(pureClaudeSignatureGuardErrorMessageFmt, messageIndex, blockIndex)
	return types.WithClaudeError(types.ClaudeError{
		Type:    pureClaudeSignatureGuardInvalidErrorType,
		Message: message,
	}, http.StatusBadRequest,
		types.ErrOptionWithSkipRetry(),
		types.ErrOptionWithLocalError(),
		types.ErrOptionWithRequestIdInBody(),
	)
}
