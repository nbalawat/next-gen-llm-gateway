package ir

import (
	"encoding/json"
	"fmt"
)

// BlockType is the tag discriminator for ContentBlock implementations.
//
// Values mirror the Anthropic wire format because that is the most
// expressive of the supported families; OpenAI parts and Gemini parts
// map upward into these tags on ingress.
type BlockType string

const (
	BlockTypeText       BlockType = "text"
	BlockTypeImage      BlockType = "image"
	BlockTypeDocument   BlockType = "document"
	BlockTypeToolUse    BlockType = "tool_use"
	BlockTypeToolResult BlockType = "tool_result"
	BlockTypeThinking   BlockType = "thinking"
)

// ContentBlock is the sealed interface implemented by each block type.
// New block types must be added here and to UnmarshalContentBlock.
type ContentBlock interface {
	BlockType() BlockType
	isContentBlock()
}

// Content is a typed slice with polymorphic JSON.
type Content []ContentBlock

func (c Content) MarshalJSON() ([]byte, error) {
	if c == nil {
		return []byte("[]"), nil
	}
	out := make([]json.RawMessage, len(c))
	for i, b := range c {
		raw, err := json.Marshal(b)
		if err != nil {
			return nil, fmt.Errorf("ir: marshal block %d: %w", i, err)
		}
		out[i] = raw
	}
	return json.Marshal(out)
}

func (c *Content) UnmarshalJSON(data []byte) error {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		return fmt.Errorf("ir: content must be a JSON array: %w", err)
	}
	blocks := make([]ContentBlock, 0, len(raws))
	for i, raw := range raws {
		b, err := UnmarshalContentBlock(raw)
		if err != nil {
			return fmt.Errorf("ir: block %d: %w", i, err)
		}
		blocks = append(blocks, b)
	}
	*c = blocks
	return nil
}

// UnmarshalContentBlock decodes a single content block by inspecting the
// "type" discriminator. Unknown types are rejected explicitly so
// ingress code does not silently drop unsupported blocks.
func UnmarshalContentBlock(data []byte) (ContentBlock, error) {
	var probe struct {
		Type BlockType `json:"type"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("missing type discriminator: %w", err)
	}
	switch probe.Type {
	case BlockTypeText:
		var b TextBlock
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, err
		}
		return &b, nil
	case BlockTypeImage:
		var b ImageBlock
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, err
		}
		return &b, nil
	case BlockTypeDocument:
		var b DocumentBlock
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, err
		}
		return &b, nil
	case BlockTypeToolUse:
		var b ToolUseBlock
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, err
		}
		return &b, nil
	case BlockTypeToolResult:
		var b ToolResultBlock
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, err
		}
		return &b, nil
	case BlockTypeThinking:
		var b ThinkingBlock
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, err
		}
		return &b, nil
	case "":
		return nil, fmt.Errorf("content block missing 'type' field")
	default:
		return nil, fmt.Errorf("unknown content block type %q", probe.Type)
	}
}

// ---- TextBlock ----

type TextBlock struct {
	Text         string        `json:"text"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

func (*TextBlock) BlockType() BlockType { return BlockTypeText }
func (*TextBlock) isContentBlock()      {}

func (b *TextBlock) MarshalJSON() ([]byte, error) {
	type alias TextBlock
	return json.Marshal(struct {
		Type BlockType `json:"type"`
		*alias
	}{BlockTypeText, (*alias)(b)})
}

// ---- ImageBlock ----

type ImageBlock struct {
	Source       ImageSource   `json:"source"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

type ImageSource struct {
	// Type is "base64" or "url".
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

func (*ImageBlock) BlockType() BlockType { return BlockTypeImage }
func (*ImageBlock) isContentBlock()      {}

func (b *ImageBlock) MarshalJSON() ([]byte, error) {
	type alias ImageBlock
	return json.Marshal(struct {
		Type BlockType `json:"type"`
		*alias
	}{BlockTypeImage, (*alias)(b)})
}

// ---- DocumentBlock ----

type DocumentBlock struct {
	Source    DocumentSource  `json:"source"`
	Title     string          `json:"title,omitempty"`
	Context   string          `json:"context,omitempty"`
	Citations *CitationConfig `json:"citations,omitempty"`
}

type DocumentSource struct {
	// Type is "base64", "url", "text", or "content".
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
	Text      string `json:"text,omitempty"`
}

type CitationConfig struct {
	Enabled bool `json:"enabled"`
}

func (*DocumentBlock) BlockType() BlockType { return BlockTypeDocument }
func (*DocumentBlock) isContentBlock()      {}

func (b *DocumentBlock) MarshalJSON() ([]byte, error) {
	type alias DocumentBlock
	return json.Marshal(struct {
		Type BlockType `json:"type"`
		*alias
	}{BlockTypeDocument, (*alias)(b)})
}

// ---- ToolUseBlock ----

type ToolUseBlock struct {
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

func (*ToolUseBlock) BlockType() BlockType { return BlockTypeToolUse }
func (*ToolUseBlock) isContentBlock()      {}

func (b *ToolUseBlock) MarshalJSON() ([]byte, error) {
	type alias ToolUseBlock
	return json.Marshal(struct {
		Type BlockType `json:"type"`
		*alias
	}{BlockTypeToolUse, (*alias)(b)})
}

// ---- ToolResultBlock ----

type ToolResultBlock struct {
	ToolUseID string  `json:"tool_use_id"`
	Content   Content `json:"content"`
	IsError   bool    `json:"is_error,omitempty"`
}

func (*ToolResultBlock) BlockType() BlockType { return BlockTypeToolResult }
func (*ToolResultBlock) isContentBlock()      {}

func (b *ToolResultBlock) MarshalJSON() ([]byte, error) {
	type alias ToolResultBlock
	return json.Marshal(struct {
		Type BlockType `json:"type"`
		*alias
	}{BlockTypeToolResult, (*alias)(b)})
}

// ---- ThinkingBlock ----

type ThinkingBlock struct {
	Thinking  string `json:"thinking"`
	Signature string `json:"signature,omitempty"`
}

func (*ThinkingBlock) BlockType() BlockType { return BlockTypeThinking }
func (*ThinkingBlock) isContentBlock()      {}

func (b *ThinkingBlock) MarshalJSON() ([]byte, error) {
	type alias ThinkingBlock
	return json.Marshal(struct {
		Type BlockType `json:"type"`
		*alias
	}{BlockTypeThinking, (*alias)(b)})
}

// CacheControl is an Anthropic prompt-cache breakpoint marker that may be
// attached to text or image blocks. Preserved on ingress; applied only
// when routing to an Anthropic-family adapter.
type CacheControl struct {
	// Type is "ephemeral" today (Anthropic's only supported cache type).
	Type string `json:"type"`
	// TTL is optional; provider-specific encoding.
	TTL string `json:"ttl,omitempty"`
}
