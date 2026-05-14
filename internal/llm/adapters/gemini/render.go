package gemini

import (
	"encoding/json"
	"fmt"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// wireRequest is the Gemini generateContent / streamGenerateContent
// request body.
type wireRequest struct {
	Contents          []wireContent       `json:"contents"`
	SystemInstruction *wireContent        `json:"systemInstruction,omitempty"`
	GenerationConfig  *wireGenConfig      `json:"generationConfig,omitempty"`
	Tools             []wireTool          `json:"tools,omitempty"`
	ToolConfig        *wireToolConfig     `json:"toolConfig,omitempty"`
	SafetySettings    []wireSafetySetting `json:"safetySettings,omitempty"`
	CachedContent     string              `json:"cachedContent,omitempty"`
}

type wireContent struct {
	Role  string     `json:"role,omitempty"`
	Parts []wirePart `json:"parts"`
}

// wirePart is a tagged union of part kinds. The Gemini wire form
// requires exactly one of these fields to be set per part.
type wirePart struct {
	Text             string                `json:"text,omitempty"`
	InlineData       *wireInlineData       `json:"inlineData,omitempty"`
	FileData         *wireFileData         `json:"fileData,omitempty"`
	FunctionCall     *wireFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *wireFunctionResponse `json:"functionResponse,omitempty"`
}

type wireInlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type wireFileData struct {
	MIMEType string `json:"mimeType"`
	FileURI  string `json:"fileUri"`
}

type wireFunctionCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type wireFunctionResponse struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type wireGenConfig struct {
	Temperature      *float64 `json:"temperature,omitempty"`
	TopP             *float64 `json:"topP,omitempty"`
	TopK             *int     `json:"topK,omitempty"`
	MaxOutputTokens  *int     `json:"maxOutputTokens,omitempty"`
	StopSequences    []string `json:"stopSequences,omitempty"`
	CandidateCount   *int32   `json:"candidateCount,omitempty"`
	ResponseMIMEType string   `json:"responseMimeType,omitempty"`
}

type wireTool struct {
	FunctionDeclarations []wireFunctionDecl `json:"functionDeclarations"`
}

type wireFunctionDecl struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type wireToolConfig struct {
	FunctionCallingConfig wireFCC `json:"functionCallingConfig"`
}

type wireFCC struct {
	Mode                 string   `json:"mode"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

type wireSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

// renderRequest converts an IR Request into the Gemini wire format.
//
// Translations:
//   - IR.System Content -> systemInstruction with text parts.
//   - Role IR User -> Gemini "user"; IR Assistant -> Gemini "model".
//   - IR ToolUseBlock in assistant Content -> functionCall part.
//   - IR ToolResultBlock in user Content -> functionResponse part.
//   - IR ImageBlock -> inlineData (base64) or fileData (URL).
//   - IR ToolChoice -> toolConfig.functionCallingConfig.mode.
//   - IR Tools -> a single tools[] entry with all functionDeclarations.
//   - IR.Ext.Gemini.SafetySettings -> safetySettings.
//   - IR.Ext.Gemini.CachedContentRef -> cachedContent.
func renderRequest(req *ir.Request) ([]byte, error) {
	if req.Model == "" {
		return nil, fmt.Errorf("gemini: model is required")
	}
	if len(req.Messages) == 0 {
		return nil, fmt.Errorf("gemini: messages required")
	}

	w := wireRequest{}

	if len(req.System) > 0 {
		parts, err := renderParts(req.System, false)
		if err != nil {
			return nil, fmt.Errorf("gemini: system: %w", err)
		}
		w.SystemInstruction = &wireContent{Parts: parts}
	}

	for i, m := range req.Messages {
		role, err := geminiRole(m.Role)
		if err != nil {
			return nil, fmt.Errorf("gemini: message %d: %w", i, err)
		}
		parts, err := renderParts(m.Content, true)
		if err != nil {
			return nil, fmt.Errorf("gemini: message %d: %w", i, err)
		}
		w.Contents = append(w.Contents, wireContent{Role: role, Parts: parts})
	}

	gen := &wireGenConfig{
		Temperature:     req.Temperature,
		TopP:            req.TopP,
		TopK:            req.TopK,
		MaxOutputTokens: req.MaxTokens,
		StopSequences:   req.StopSequences,
	}
	if req.Ext.Gemini != nil {
		gen.CandidateCount = req.Ext.Gemini.CandidateCount
		w.SafetySettings = nil
		for _, s := range req.Ext.Gemini.SafetySettings {
			w.SafetySettings = append(w.SafetySettings, wireSafetySetting{
				Category: s.Category, Threshold: s.Threshold,
			})
		}
		w.CachedContent = req.Ext.Gemini.CachedContentRef
	}
	if isGenConfigSet(*gen) {
		w.GenerationConfig = gen
	}

	if len(req.Tools) > 0 {
		decls := make([]wireFunctionDecl, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, wireFunctionDecl{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.InputSchema,
			})
		}
		w.Tools = []wireTool{{FunctionDeclarations: decls}}
	}
	if req.ToolChoice != nil {
		tc := *req.ToolChoice
		var mode string
		var allowed []string
		switch tc.Kind {
		case ir.ToolChoiceAuto:
			mode = "AUTO"
		case ir.ToolChoiceAny:
			mode = "ANY"
		case ir.ToolChoiceNone:
			mode = "NONE"
		case ir.ToolChoiceTool:
			mode = "ANY"
			allowed = []string{tc.Name}
		default:
			return nil, fmt.Errorf("gemini: unsupported tool_choice %q", tc.Kind)
		}
		w.ToolConfig = &wireToolConfig{FunctionCallingConfig: wireFCC{Mode: mode, AllowedFunctionNames: allowed}}
	}

	return json.Marshal(w)
}

func renderParts(c ir.Content, allowFunctionCalls bool) ([]wirePart, error) {
	if len(c) == 0 {
		// Gemini requires non-empty parts. Use a single empty text part
		// as the least-bad workaround (rare path).
		return []wirePart{{Text: ""}}, nil
	}
	out := make([]wirePart, 0, len(c))
	for _, b := range c {
		switch v := b.(type) {
		case *ir.TextBlock:
			out = append(out, wirePart{Text: v.Text})
		case *ir.ImageBlock:
			switch v.Source.Type {
			case "base64":
				out = append(out, wirePart{InlineData: &wireInlineData{
					MIMEType: v.Source.MediaType, Data: v.Source.Data,
				}})
			case "url":
				out = append(out, wirePart{FileData: &wireFileData{
					MIMEType: v.Source.MediaType, FileURI: v.Source.URL,
				}})
			default:
				return nil, fmt.Errorf("unsupported image source %q", v.Source.Type)
			}
		case *ir.ToolUseBlock:
			if !allowFunctionCalls {
				return nil, fmt.Errorf("functionCall only allowed in model messages")
			}
			out = append(out, wirePart{FunctionCall: &wireFunctionCall{Name: v.Name, Args: v.Input}})
		case *ir.ToolResultBlock:
			// Gemini's functionResponse expects a structured response object.
			// Wrap text result as {"result": "<text>"}.
			resp := map[string]any{}
			for _, inner := range v.Content {
				if t, ok := inner.(*ir.TextBlock); ok {
					resp["result"] = t.Text
				}
			}
			out = append(out, wirePart{FunctionResponse: &wireFunctionResponse{
				// Gemini matches function_response by name; we don't have
				// the original tool name here, only the call id. The
				// upstream gateway must populate Name from the previous
				// ToolUseBlock; we preserve the id in a hidden field if
				// none is present. For v1, leave Name blank and rely on
				// Gemini's matching by sole pending call.
				Name:     v.ToolUseID,
				Response: resp,
			}})
		case *ir.ThinkingBlock:
			// Gemini does not accept thinking as input; drop. Capability
			// middleware should prevent reaching here unless degrade is on.
		case *ir.DocumentBlock:
			if v.Source.Text != "" {
				out = append(out, wirePart{Text: v.Source.Text})
			}
		}
	}
	return out, nil
}

func geminiRole(r ir.Role) (string, error) {
	switch r {
	case ir.RoleUser:
		return "user", nil
	case ir.RoleAssistant:
		return "model", nil
	}
	return "", fmt.Errorf("invalid role %q", r)
}

func isGenConfigSet(g wireGenConfig) bool {
	return g.Temperature != nil || g.TopP != nil || g.TopK != nil ||
		g.MaxOutputTokens != nil || len(g.StopSequences) > 0 ||
		g.CandidateCount != nil || g.ResponseMIMEType != ""
}
