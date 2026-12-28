package claude

import (
	"sort"
	"strings"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

const claudeSignatureStreamAccContextKey = "claude_signature_stream_acc"

type claudeSignatureStreamAccumulator struct {
	modelName string
	blocks    map[int]*strings.Builder
}

func isClaudeSeriesModelName(modelName string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(modelName)), "claude")
}

func effectiveClaudeSignatureModelName(info *relaycommon.RelayInfo, responseModel string) string {
	if m := strings.TrimSpace(responseModel); m != "" {
		return m
	}
	if info == nil {
		return ""
	}
	if info.ChannelMeta != nil {
		if m := strings.TrimSpace(info.UpstreamModelName); m != "" {
			return m
		}
	}
	return strings.TrimSpace(info.OriginModelName)
}

func shouldSaveClaudeSignature(info *relaycommon.RelayInfo) bool {
	return info != nil && info.ChannelMeta != nil && info.ChannelSetting.SaveClaudeSignature
}

func submitClaudeSignatureIfApplicable(info *relaycommon.RelayInfo, responseModel, signature string) {
	if !shouldSaveClaudeSignature(info) {
		return
	}
	sig := strings.TrimSpace(signature)
	if sig == "" {
		return
	}
	modelName := effectiveClaudeSignatureModelName(info, responseModel)
	if !isClaudeSeriesModelName(modelName) {
		return
	}
	service.SubmitClaudeSignature(info.ChannelId, modelName, sig)
}

// captureClaudeSignaturesNonStream extracts thinking block signatures from a
// non-streaming Anthropic response and enqueues them asynchronously.
func captureClaudeSignaturesNonStream(info *relaycommon.RelayInfo, resp *dto.ClaudeResponse) {
	if !shouldSaveClaudeSignature(info) || resp == nil {
		return
	}
	modelName := effectiveClaudeSignatureModelName(info, resp.Model)
	if !isClaudeSeriesModelName(modelName) {
		return
	}
	for _, block := range resp.Content {
		if block.Type != "thinking" {
			continue
		}
		if sig := strings.TrimSpace(block.Signature); sig != "" {
			service.SubmitClaudeSignature(info.ChannelId, modelName, sig)
		}
	}
}

func getOrCreateClaudeSignatureStreamAcc(c *gin.Context) *claudeSignatureStreamAccumulator {
	if c == nil {
		return nil
	}
	if raw, ok := c.Get(claudeSignatureStreamAccContextKey); ok {
		if acc, ok := raw.(*claudeSignatureStreamAccumulator); ok && acc != nil {
			return acc
		}
	}
	acc := &claudeSignatureStreamAccumulator{
		blocks: make(map[int]*strings.Builder),
	}
	c.Set(claudeSignatureStreamAccContextKey, acc)
	return acc
}

// captureClaudeSignatureStreamEvent accumulates thinking block signatures
// across streaming SSE events (handling chunked signature_delta) and enqueues
// completed signatures on content_block_stop.
func captureClaudeSignatureStreamEvent(c *gin.Context, info *relaycommon.RelayInfo, resp *dto.ClaudeResponse) {
	if c == nil || !shouldSaveClaudeSignature(info) || resp == nil {
		return
	}
	switch resp.Type {
	case "message_start":
		if resp.Message != nil {
			if m := strings.TrimSpace(resp.Message.Model); m != "" {
				acc := getOrCreateClaudeSignatureStreamAcc(c)
				acc.modelName = m
			}
		}
	case "content_block_start":
		if resp.ContentBlock != nil && resp.ContentBlock.Type == "thinking" && resp.ContentBlock.Signature != "" {
			acc := getOrCreateClaudeSignatureStreamAcc(c)
			idx := resp.GetIndex()
			b := acc.blocks[idx]
			if b == nil {
				b = &strings.Builder{}
				acc.blocks[idx] = b
			}
			b.WriteString(resp.ContentBlock.Signature)
		}
	case "content_block_delta":
		if resp.Delta != nil && resp.Delta.Type == "signature_delta" && resp.Delta.Signature != "" {
			acc := getOrCreateClaudeSignatureStreamAcc(c)
			idx := resp.GetIndex()
			b := acc.blocks[idx]
			if b == nil {
				b = &strings.Builder{}
				acc.blocks[idx] = b
			}
			b.WriteString(resp.Delta.Signature)
		}
	case "content_block_stop":
		raw, ok := c.Get(claudeSignatureStreamAccContextKey)
		if !ok {
			return
		}
		acc, ok := raw.(*claudeSignatureStreamAccumulator)
		if !ok || acc == nil {
			return
		}
		idx := resp.GetIndex()
		if b, exists := acc.blocks[idx]; exists {
			delete(acc.blocks, idx)
			submitClaudeSignatureIfApplicable(info, acc.modelName, b.String())
		}
	}
}

// flushClaudeSignatureStreamAccumulator submits any accumulated thinking
// signatures that were not closed by a content_block_stop event before stream end.
func flushClaudeSignatureStreamAccumulator(c *gin.Context, info *relaycommon.RelayInfo) {
	if c == nil || !shouldSaveClaudeSignature(info) {
		return
	}
	raw, ok := c.Get(claudeSignatureStreamAccContextKey)
	if !ok {
		return
	}
	acc, ok := raw.(*claudeSignatureStreamAccumulator)
	if !ok || acc == nil || len(acc.blocks) == 0 {
		return
	}
	indices := make([]int, 0, len(acc.blocks))
	for idx := range acc.blocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		b := acc.blocks[idx]
		delete(acc.blocks, idx)
		if b != nil {
			submitClaudeSignatureIfApplicable(info, acc.modelName, b.String())
		}
	}
}

// captureClaudeSignaturesFromStreamReduction captures thinking signatures from
// buffered pure_claude structured-output streams.
func captureClaudeSignaturesFromStreamReduction(info *relaycommon.RelayInfo, reduced *pureClaudeStreamReduction) {
	if !shouldSaveClaudeSignature(info) || reduced == nil || len(reduced.thinking) == 0 {
		return
	}
	modelName := effectiveClaudeSignatureModelName(info, reduced.model)
	if !isClaudeSeriesModelName(modelName) {
		return
	}
	blocks := make(map[int]*strings.Builder)
	for _, ev := range reduced.thinking {
		resp := ev.resp
		switch resp.Type {
		case "content_block_start":
			if resp.ContentBlock != nil && resp.ContentBlock.Type == "thinking" && resp.ContentBlock.Signature != "" {
				idx := resp.GetIndex()
				b := blocks[idx]
				if b == nil {
					b = &strings.Builder{}
					blocks[idx] = b
				}
				b.WriteString(resp.ContentBlock.Signature)
			}
		case "content_block_delta":
			if resp.Delta != nil && resp.Delta.Type == "signature_delta" && resp.Delta.Signature != "" {
				idx := resp.GetIndex()
				b := blocks[idx]
				if b == nil {
					b = &strings.Builder{}
					blocks[idx] = b
				}
				b.WriteString(resp.Delta.Signature)
			}
		case "content_block_stop":
			idx := resp.GetIndex()
			if b, exists := blocks[idx]; exists {
				delete(blocks, idx)
				if sig := strings.TrimSpace(b.String()); sig != "" {
					service.SubmitClaudeSignature(info.ChannelId, modelName, sig)
				}
			}
		}
	}
	if len(blocks) > 0 {
		indices := make([]int, 0, len(blocks))
		for idx := range blocks {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			if sig := strings.TrimSpace(blocks[idx].String()); sig != "" {
				service.SubmitClaudeSignature(info.ChannelId, modelName, sig)
			}
		}
	}
}
