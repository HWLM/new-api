package service

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"math"
	"strconv"
	"strings"
)

const (
	kiroMediaImageFallbackTokens   = 1600
	kiroMediaPDFPageTokens         = 1600
	kiroMediaImageMaxEdge          = 1568.0
	kiroMediaImageMaxPixels        = 1200000.0
	kiroMediaImagePixelsPerToken   = 750
	kiroMediaImageHeaderB64Limit   = 32 * 1024
	kiroMediaPDFMaxDecodeB64Bytes  = 32 * 1024 * 1024
	kiroMediaPDFBytesPerPageFallbk = 50 * 1024
	kiroMediaPDFMaxFallbackPages   = 100
	kiroMediaPDFMaxParsedPages     = 1000
	kiroMediaTextDocMaxDecodeBytes = 4 * 1024 * 1024
)

// kiroMediaImageTokensFromDimensions computes Anthropic's official vision token
// count from pixel dimensions: scale longest edge <= 1568px, scale total pixels
// <= 1,200,000, then ceil((w * h) / 750).
func kiroMediaImageTokensFromDimensions(width, height uint32) int {
	if width == 0 || height == 0 {
		return kiroMediaImageFallbackTokens
	}
	w := float64(width)
	h := float64(height)
	maxEdge := math.Max(w, h)
	if maxEdge > kiroMediaImageMaxEdge {
		scale := kiroMediaImageMaxEdge / maxEdge
		w *= scale
		h *= scale
	}
	pixels := w * h
	if pixels > kiroMediaImageMaxPixels {
		scale := math.Sqrt(kiroMediaImageMaxPixels / pixels)
		w *= scale
		h *= scale
	}
	finalW := uint64(math.Max(1.0, math.Round(w)))
	finalH := uint64(math.Max(1.0, math.Round(h)))
	tokens := int((finalW*finalH + kiroMediaImagePixelsPerToken - 1) / kiroMediaImagePixelsPerToken)
	if tokens < 1 {
		return 1
	}
	return tokens
}

// parseKiroMediaImageDimensions extracts (width, height) from PNG, GIF,
// WebP (VP8/VP8L/VP8X), or JPEG headers without external image decoders.
func parseKiroMediaImageDimensions(data []byte) (uint32, uint32, bool) {
	// PNG
	if len(data) >= 24 &&
		bytes.Equal(data[0:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) &&
		bytes.Equal(data[12:16], []byte("IHDR")) {
		w := binary.BigEndian.Uint32(data[16:20])
		h := binary.BigEndian.Uint32(data[20:24])
		if w > 0 && h > 0 {
			return w, h, true
		}
	}

	// GIF
	if len(data) >= 10 &&
		(bytes.Equal(data[0:6], []byte("GIF87a")) || bytes.Equal(data[0:6], []byte("GIF89a"))) {
		w := uint32(binary.LittleEndian.Uint16(data[6:8]))
		h := uint32(binary.LittleEndian.Uint16(data[8:10]))
		if w > 0 && h > 0 {
			return w, h, true
		}
	}

	// WebP
	if len(data) >= 30 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		switch string(data[12:16]) {
		case "VP8X":
			w := 1 + (uint32(data[24]) | (uint32(data[25]) << 8) | (uint32(data[26]) << 16))
			h := 1 + (uint32(data[27]) | (uint32(data[28]) << 8) | (uint32(data[29]) << 16))
			return w, h, true
		case "VP8L":
			if data[20] == 0x2f {
				bits := binary.LittleEndian.Uint32(data[21:25])
				w := (bits & 0x3fff) + 1
				h := ((bits >> 14) & 0x3fff) + 1
				return w, h, true
			}
		case "VP8 ":
			if data[23] == 0x9d && data[24] == 0x01 && data[25] == 0x2a {
				w := uint32(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
				h := uint32(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
				if w > 0 && h > 0 {
					return w, h, true
				}
			}
		}
	}

	// JPEG
	if len(data) >= 4 && data[0] == 0xFF && data[1] == 0xD8 {
		i := 2
		for i+1 < len(data) {
			if data[i] != 0xFF {
				i++
				continue
			}
			for i < len(data) && data[i] == 0xFF {
				i++
			}
			if i >= len(data) {
				break
			}
			marker := data[i]
			i++
			if marker == 0x00 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD9) {
				if marker == 0xD9 {
					break
				}
				continue
			}
			if marker == 0xDA {
				break
			}
			if i+1 >= len(data) {
				break
			}
			segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
			if segLen < 2 || i+segLen > len(data) {
				break
			}
			isSOF := (marker >= 0xC0 && marker <= 0xC3) ||
				(marker >= 0xC5 && marker <= 0xC7) ||
				(marker >= 0xC9 && marker <= 0xCB) ||
				(marker >= 0xCD && marker <= 0xCF)
			if isSOF && segLen >= 7 && i+7 <= len(data) {
				h := uint32(binary.BigEndian.Uint16(data[i+3 : i+5]))
				w := uint32(binary.BigEndian.Uint16(data[i+5 : i+7]))
				if w > 0 && h > 0 {
					return w, h, true
				}
			}
			i += segLen
		}
	}

	return 0, 0, false
}

func decodeKiroMediaBase64Prefix(b64 string) ([]byte, bool) {
	raw := b64
	if idx := strings.Index(raw, ";base64,"); idx >= 0 {
		raw = raw[idx+len(";base64,"):]
	}
	limit := len(raw)
	if limit > kiroMediaImageHeaderB64Limit {
		limit = kiroMediaImageHeaderB64Limit
	}
	clean := make([]byte, 0, limit)
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v' {
			continue
		}
		clean = append(clean, b)
		if len(clean) >= kiroMediaImageHeaderB64Limit {
			break
		}
	}
	if len(clean) < 4 {
		return nil, false
	}
	if len(clean) == kiroMediaImageHeaderB64Limit {
		aligned := (len(clean) / 4) * 4
		clean = clean[:aligned]
		for len(clean) > 0 && clean[len(clean)-1] == '=' {
			clean = clean[:len(clean)-1]
		}
		decoded, err := base64.RawStdEncoding.DecodeString(string(clean))
		if err != nil {
			return nil, false
		}
		return decoded, true
	}
	if decoded, err := base64.StdEncoding.DecodeString(string(clean)); err == nil {
		return decoded, true
	}
	for len(clean) > 0 && clean[len(clean)-1] == '=' {
		clean = clean[:len(clean)-1]
	}
	decoded, err := base64.RawStdEncoding.DecodeString(string(clean))
	if err != nil {
		return nil, false
	}
	return decoded, true
}

func decodeKiroMediaBase64Bounded(b64 string, maxB64Bytes int) ([]byte, int, bool) {
	raw := b64
	if idx := strings.Index(raw, ";base64,"); idx >= 0 {
		raw = raw[idx+len(";base64,"):]
	}
	if len(raw) == 0 {
		return nil, 0, false
	}
	if maxB64Bytes > 0 && len(raw) > maxB64Bytes {
		return nil, (len(raw) * 3) / 4, false
	}
	clean := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v' {
			continue
		}
		clean = append(clean, b)
	}
	estLen := (len(clean) * 3) / 4
	if len(clean) < 4 {
		return nil, estLen, false
	}
	if decoded, err := base64.StdEncoding.DecodeString(string(clean)); err == nil {
		return decoded, len(decoded), true
	}
	for len(clean) > 0 && clean[len(clean)-1] == '=' {
		clean = clean[:len(clean)-1]
	}
	decoded, err := base64.RawStdEncoding.DecodeString(string(clean))
	if err != nil {
		return nil, estLen, false
	}
	return decoded, len(decoded), true
}

// kiroCacheImageWeightTokens estimates an Anthropic image block's token weight
// using real dimensions parsed from its base64 header, falling back to 1600.
func kiroCacheImageWeightTokens(object map[string]any) int {
	source, ok := object["source"].(map[string]any)
	if !ok || source == nil {
		return kiroMediaImageFallbackTokens
	}
	return kiroCacheImageSourceWeightTokens(source)
}

func kiroCacheImageSourceWeightTokens(source map[string]any) int {
	if source == nil {
		return kiroMediaImageFallbackTokens
	}
	if srcType, ok := source["type"].(string); ok && srcType != "" && !strings.EqualFold(srcType, "base64") {
		return kiroMediaImageFallbackTokens
	}
	dataStr, ok := source["data"].(string)
	if !ok || dataStr == "" {
		return kiroMediaImageFallbackTokens
	}
	prefix, ok := decodeKiroMediaBase64Prefix(dataStr)
	if !ok {
		return kiroMediaImageFallbackTokens
	}
	w, h, ok := parseKiroMediaImageDimensions(prefix)
	if !ok {
		return kiroMediaImageFallbackTokens
	}
	return kiroMediaImageTokensFromDimensions(w, h)
}

func estimateKiroPDFPagesFromByteSize(decodedBytes int) int {
	if decodedBytes <= 0 {
		return 1
	}
	pages := decodedBytes / kiroMediaPDFBytesPerPageFallbk
	if pages < 1 {
		return 1
	}
	if pages > kiroMediaPDFMaxFallbackPages {
		return kiroMediaPDFMaxFallbackPages
	}
	return pages
}

// estimateKiroPDFPageCount scans PDF bytes for /Type /Pages /Count N (or leaf
// /Type /Page objects) without external dependencies, matching sub2api and kiro2api.
func estimateKiroPDFPageCount(pdfBytes []byte) int {
	if len(pdfBytes) < 16 {
		return 0
	}
	pagesMaxCount := 0
	leafCount := 0
	n := len(pdfBytes)

	for i := 0; i < n; {
		rel := bytes.Index(pdfBytes[i:], []byte("/Type"))
		if rel < 0 {
			break
		}
		pos := i + rel
		j := pos + len("/Type")
		for j < n && isKiroPDFWhitespace(pdfBytes[j]) {
			j++
		}
		if j < n && pdfBytes[j] == '/' {
			nameStart := j + 1
			nameEnd := nameStart
			for nameEnd < n && isKiroPDFNameIdentByte(pdfBytes[nameEnd]) {
				nameEnd++
			}
			name := pdfBytes[nameStart:nameEnd]
			if bytes.Equal(name, []byte("Page")) {
				leafCount++
			} else if bytes.Equal(name, []byte("Pages")) {
				if c := extractKiroPDFPagesDictCount(pdfBytes, pos, nameEnd); c > pagesMaxCount {
					pagesMaxCount = c
				}
			}
			i = nameEnd
			continue
		}
		i = pos + len("/Type")
	}

	if pagesMaxCount > 0 {
		if pagesMaxCount > kiroMediaPDFMaxParsedPages {
			return kiroMediaPDFMaxParsedPages
		}
		return pagesMaxCount
	}
	if leafCount > 0 {
		if leafCount > kiroMediaPDFMaxParsedPages {
			return kiroMediaPDFMaxParsedPages
		}
		return leafCount
	}
	return 0
}

func extractKiroPDFPagesDictCount(pdfBytes []byte, typePos, nameEnd int) int {
	n := len(pdfBytes)
	winStart := typePos - 512
	if winStart < 0 {
		winStart = 0
	}
	if dictStart := bytes.LastIndex(pdfBytes[winStart:typePos], []byte("<<")); dictStart >= 0 {
		winStart += dictStart
	}
	winEnd := nameEnd + 512
	if winEnd > n {
		winEnd = n
	}
	if dictEnd := bytes.Index(pdfBytes[nameEnd:winEnd], []byte(">>")); dictEnd >= 0 {
		winEnd = nameEnd + dictEnd
	}
	slice := pdfBytes[winStart:winEnd]

	best := 0
	for i := 0; i < len(slice); {
		rel := bytes.Index(slice[i:], []byte("/Count"))
		if rel < 0 {
			break
		}
		j := i + rel + len("/Count")
		if j < len(slice) && isKiroPDFNameIdentByte(slice[j]) {
			i = j
			continue
		}
		for j < len(slice) && isKiroPDFWhitespace(slice[j]) {
			j++
		}
		numStart := j
		for j < len(slice) && slice[j] >= '0' && slice[j] <= '9' {
			j++
		}
		if j > numStart {
			if val, err := strconv.Atoi(string(slice[numStart:j])); err == nil && val > best {
				best = val
			}
		}
		i = j
	}
	return best
}

func isKiroPDFWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == 0
}

func isKiroPDFNameIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}
