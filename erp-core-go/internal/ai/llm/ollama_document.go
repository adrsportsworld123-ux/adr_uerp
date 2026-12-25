package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OllamaDocumentReader reads invoice photos with a local vision model on
// a self-hosted Ollama server (qwen2.5vl, llama3.2-vision, minicpm-v,
// gemma3 …): the OCR runs on this machine, and no invoice leaves it.
//
// Ollama takes images only, so a scanned PDF must arrive as its pages'
// images: ReadDocument refuses a PDF with ErrNeedsImages, and the web
// admin renders the pages and sends them again. Small local models read
// one page at a time far better than several at once (some accept only
// one image), so PagesPerRequest tells the caller to send a page per call
// and merge the answers.
type OllamaDocumentReader struct {
	BaseURL    string
	Model      string
	HTTPClient *http.Client
	// NumCtx: the context window asked for; a page image alone is a few
	// thousand tokens, and the answer lists every line.
	NumCtx int
	// MaxImageSide: pages are scaled down to this long side first (0 = as
	// sent); see fitImage.
	MaxImageSide int
}

// ErrNeedsImages: this reader can't read a PDF — send the pages as images.
var ErrNeedsImages = errors.New("llm: this document reader reads images only — send the PDF's pages as images")

// PageReader is a DocumentReader that wants at most n images per call.
type PageReader interface {
	PagesPerRequest() int
}

// SchemaReader is a DocumentReader that can be held to a JSON schema: the
// answer is generated under that schema's grammar, so a required field is
// never left out (small local models otherwise drop fields now and then).
type SchemaReader interface {
	ReadDocumentWithSchema(ctx context.Context, systemPrompt, userPrompt string, files []Attachment, schema json.RawMessage) (string, error)
}

// MediaTypeChecker is a DocumentReader that says which files it reads.
type MediaTypeChecker interface {
	Reads(mediaType string) bool
}

func NewOllamaDocumentReader(baseURL, model string, timeout time.Duration) *OllamaDocumentReader {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	return &OllamaDocumentReader{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Model:   model,
		// A local model on a CPU or a small GPU takes minutes over a page.
		HTTPClient:   &http.Client{Timeout: timeout},
		NumCtx:       16384,
		MaxImageSide: 1600,
	}
}

func (c *OllamaDocumentReader) PagesPerRequest() int { return 1 }

func (c *OllamaDocumentReader) Reads(mediaType string) bool {
	switch mediaType {
	case "image/jpeg", "image/png", "image/webp":
		return true
	}
	return false
}

type ollamaChatMessage struct {
	Role    string   `json:"role"`
	Content string   `json:"content"`
	Images  []string `json:"images,omitempty"`
}

type ollamaChatRequest struct {
	Model    string              `json:"model"`
	Messages []ollamaChatMessage `json:"messages"`
	Stream   bool                `json:"stream"`
	Format   json.RawMessage     `json:"format,omitempty"` // "json" or a JSON schema
	Options  map[string]any      `json:"options,omitempty"`
}

type ollamaChatResponse struct {
	Message struct {
		Content string `json:"content"`
	} `json:"message"`
	Error string `json:"error"`
}

// ReadDocument sends the images with the prompt to /api/chat and returns
// the model's answer, asked for as JSON (format "json") with temperature 0:
// the prompt asks it to copy, not to write.
func (c *OllamaDocumentReader) ReadDocument(ctx context.Context, systemPrompt, userPrompt string, files []Attachment) (string, error) {
	return c.read(ctx, systemPrompt, userPrompt, files, json.RawMessage(`"json"`))
}

// ReadDocumentWithSchema: ReadDocument, the answer held to schema (Ollama's
// structured outputs).
func (c *OllamaDocumentReader) ReadDocumentWithSchema(ctx context.Context, systemPrompt, userPrompt string, files []Attachment, schema json.RawMessage) (string, error) {
	if !json.Valid(schema) {
		return "", errors.New("llm: the schema isn't valid JSON")
	}
	return c.read(ctx, systemPrompt, userPrompt, files, schema)
}

func (c *OllamaDocumentReader) read(ctx context.Context, systemPrompt, userPrompt string, files []Attachment, format json.RawMessage) (string, error) {
	var images []string
	for _, f := range files {
		if f.MediaType == "application/pdf" {
			return "", ErrNeedsImages
		}
		if !c.Reads(f.MediaType) {
			return "", fmt.Errorf("%w: %s", ErrUnsupportedAttachment, f.MediaType)
		}
		_, data := fitImage(f.MediaType, f.Data, c.MaxImageSide)
		images = append(images, base64.StdEncoding.EncodeToString(data))
	}
	req := ollamaChatRequest{
		Model: c.Model,
		Messages: []ollamaChatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt, Images: images},
		},
		Format:  format,
		Options: map[string]any{"temperature": 0, "num_ctx": c.NumCtx},
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("llm: marshal ollama request: %w", err)
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("llm: build ollama request: %w", err)
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTPClient.Do(hreq)
	if err != nil {
		return "", fmt.Errorf("llm: ollama request failed (is ollama reachable at %s?): %w", c.BaseURL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("llm: read ollama response: %w", err)
	}
	var parsed ollamaChatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("llm: parse ollama response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || parsed.Error != "" {
		msg := parsed.Error
		if msg == "" {
			msg = string(raw)
		}
		return "", fmt.Errorf("llm: ollama returned HTTP %d: %s", resp.StatusCode, msg)
	}
	if strings.TrimSpace(parsed.Message.Content) == "" {
		return "", errors.New("llm: ollama returned an empty answer")
	}
	return parsed.Message.Content, nil
}

// DocumentReaderConfig chooses the invoice reader's backend.
type DocumentReaderConfig struct {
	// Provider: "" (auto: Anthropic when a key is set, else off — the
	// behaviour before Ollama was offered), "anthropic", "ollama" or "off".
	Provider        string
	AnthropicAPIKey string
	AnthropicModel  string
	OllamaBaseURL   string
	OllamaModel     string
	OllamaTimeout   time.Duration
	// OllamaMaxImageSide: 0 = the reader's default (1,600 px).
	OllamaMaxImageSide int
}

// NewDocumentReaderFromConfig builds the invoice reader and names it for
// the log ("anthropic claude-…", "ollama qwen2.5vl:3b"); nil = off.
func NewDocumentReaderFromConfig(cfg DocumentReaderConfig) (DocumentReader, string, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "", "auto":
		if r := NewDocumentReader(cfg.AnthropicAPIKey, cfg.AnthropicModel); r != nil {
			return r, "anthropic " + modelOr(cfg.AnthropicModel, "claude-sonnet-5-5"), nil
		}
		return nil, "", nil
	case "anthropic":
		if cfg.AnthropicAPIKey == "" {
			return nil, "", errors.New("llm: INVOICE_READER_PROVIDER=anthropic but ANTHROPIC_API_KEY is not set")
		}
		return NewDocumentReader(cfg.AnthropicAPIKey, cfg.AnthropicModel), "anthropic " + modelOr(cfg.AnthropicModel, "claude-sonnet-5-5"), nil
	case "ollama":
		if cfg.OllamaBaseURL == "" || cfg.OllamaModel == "" {
			return nil, "", errors.New("llm: INVOICE_READER_PROVIDER=ollama needs OLLAMA_BASE_URL and INVOICE_READER_OLLAMA_MODEL")
		}
		r := NewOllamaDocumentReader(cfg.OllamaBaseURL, cfg.OllamaModel, cfg.OllamaTimeout)
		if cfg.OllamaMaxImageSide > 0 {
			r.MaxImageSide = cfg.OllamaMaxImageSide
		}
		return r, fmt.Sprintf("ollama %s (pages up to %d px)", cfg.OllamaModel, r.MaxImageSide), nil
	case "off", "none":
		return nil, "", nil
	default:
		return nil, "", fmt.Errorf("llm: unknown INVOICE_READER_PROVIDER %q (auto, anthropic, ollama or off)", cfg.Provider)
	}
}

func modelOr(m, fallback string) string {
	if m == "" {
		return fallback
	}
	return m
}
