package main

import (
	"encoding/json"
	"strings"
)

const omittedImageText = "[Image omitted: this fallback model cannot read images.]"

// replaceImageBlocks builds the body for a text-only route: each image block in
// message content, including tool results, becomes a short text note. A
// screenshot anywhere in a long session must not remove every text-only
// fallback once the image-capable accounts are exhausted.
func replaceImageBlocks(body []byte, payload map[string]any) ([]byte, map[string]any) {
	var replace func(value any) any
	replace = func(value any) any {
		switch typed := value.(type) {
		case []any:
			out := make([]any, len(typed))
			for i, item := range typed {
				out[i] = replace(item)
			}
			return out
		case map[string]any:
			kind, _ := typed["type"].(string)
			switch strings.ToLower(strings.TrimSpace(kind)) {
			case "image", "image_url", "input_image":
				return map[string]any{"type": "text", "text": omittedImageText}
			}
			content, ok := typed["content"]
			if !ok {
				return typed
			}
			out := make(map[string]any, len(typed))
			for key, item := range typed {
				out[key] = item
			}
			out["content"] = replace(content)
			return out
		}
		return value
	}
	copyPayload := make(map[string]any, len(payload))
	for key, value := range payload {
		copyPayload[key] = value
	}
	copyPayload["messages"] = replace(payload["messages"])
	encoded, err := json.Marshal(copyPayload)
	if err != nil {
		return body, payload
	}
	return encoded, copyPayload
}

func (s *proxyServer) candidateReadsImages(m modelConfig) bool {
	if s.cfg.Definition != nil {
		return m.SupportsImages != nil && *m.SupportsImages
	}
	return m.SupportsImages == nil || *m.SupportsImages
}

// imageCapableFirst keeps the ranked order within each group, so a request
// with images reaches every image-capable route before any text-only one.
func (s *proxyServer) imageCapableFirst(candidates []modelConfig) []modelConfig {
	readers := make([]modelConfig, 0, len(candidates))
	textOnly := make([]modelConfig, 0, len(candidates))
	for _, m := range candidates {
		if s.candidateReadsImages(m) {
			readers = append(readers, m)
		} else {
			textOnly = append(textOnly, m)
		}
	}
	return append(readers, textOnly...)
}
