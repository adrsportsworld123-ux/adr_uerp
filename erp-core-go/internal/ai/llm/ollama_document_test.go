package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOllamaDocumentReaderSendsImages(t *testing.T) {
	var got ollamaChatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			t.Errorf("path %s, want /api/chat", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"{\"lines\":[]}"},"done":true}`))
	}))
	defer srv.Close()

	c := NewOllamaDocumentReader(srv.URL+"/", "qwen2.5vl:3b", 0)
	answer, err := c.ReadDocument(context.Background(), "sys", "read it", []Attachment{{MediaType: "image/jpeg", Data: []byte("abc")}})
	if err != nil {
		t.Fatal(err)
	}
	if answer != `{"lines":[]}` {
		t.Errorf("answer %q", answer)
	}
	if got.Model != "qwen2.5vl:3b" || string(got.Format) != `"json"` || got.Stream {
		t.Errorf("request %+v", got)
	}
	if len(got.Messages) != 2 || got.Messages[0].Role != "system" || got.Messages[1].Content != "read it" {
		t.Fatalf("messages %+v", got.Messages)
	}
	if imgs := got.Messages[1].Images; len(imgs) != 1 || imgs[0] != "YWJj" {
		t.Errorf("images %v, want [YWJj]", imgs)
	}
}

func TestOllamaDocumentReaderRefusesPDF(t *testing.T) {
	c := NewOllamaDocumentReader("http://127.0.0.1:1", "m", 0)
	_, err := c.ReadDocument(context.Background(), "", "", []Attachment{{MediaType: "application/pdf", Data: []byte("%PDF")}})
	if !errors.Is(err, ErrNeedsImages) {
		t.Fatalf("err %v, want ErrNeedsImages", err)
	}
	if c.Reads("application/pdf") || !c.Reads("image/png") || c.PagesPerRequest() != 1 {
		t.Error("Reads / PagesPerRequest")
	}
}

func TestOllamaDocumentReaderError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"model \"x\" not found, try pulling it first"}`))
	}))
	defer srv.Close()
	_, err := NewOllamaDocumentReader(srv.URL, "x", 0).ReadDocument(context.Background(), "", "", []Attachment{{MediaType: "image/png", Data: []byte{1}}})
	if err == nil {
		t.Fatal("want an error")
	}
}

func TestNewDocumentReaderFromConfig(t *testing.T) {
	cases := []struct {
		cfg     DocumentReaderConfig
		want    string // "", "anthropic", "ollama"
		wantErr bool
	}{
		{DocumentReaderConfig{}, "", false},
		{DocumentReaderConfig{AnthropicAPIKey: "k"}, "anthropic", false},
		{DocumentReaderConfig{Provider: "anthropic"}, "", true},
		{DocumentReaderConfig{Provider: "ollama", AnthropicAPIKey: "k", OllamaBaseURL: "http://o:11434", OllamaModel: "qwen2.5vl:3b"}, "ollama", false},
		{DocumentReaderConfig{Provider: "ollama", OllamaBaseURL: "http://o:11434"}, "", true},
		{DocumentReaderConfig{Provider: "off", AnthropicAPIKey: "k"}, "", false},
		{DocumentReaderConfig{Provider: "gpt"}, "", true},
	}
	for i, c := range cases {
		r, _, err := NewDocumentReaderFromConfig(c.cfg)
		if (err != nil) != c.wantErr {
			t.Errorf("%d: err %v", i, err)
			continue
		}
		got := ""
		switch r.(type) {
		case *AnthropicClient:
			got = "anthropic"
		case *OllamaDocumentReader:
			got = "ollama"
		}
		if got != c.want {
			t.Errorf("%d: reader %q, want %q", i, got, c.want)
		}
	}
}

func TestFitImage(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 3000, 1500))
	for y := 0; y < 1500; y++ {
		for x := 0; x < 3000; x++ {
			img.SetRGBA(x, y, color.RGBA{uint8(x), uint8(y), 0, 255})
		}
	}
	var png_ bytes.Buffer
	if err := png.Encode(&png_, img); err != nil {
		t.Fatal(err)
	}
	mt, out := fitImage("image/png", png_.Bytes(), 1600)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || mt != "image/jpeg" || cfg.Width != 1600 || cfg.Height != 800 {
		t.Fatalf("got %s %dx%d (%v), want image/jpeg 1600x800", mt, cfg.Width, cfg.Height, err)
	}
	// Small enough, WebP, or off: unchanged.
	if mt, out := fitImage("image/png", png_.Bytes(), 4000); mt != "image/png" || !bytes.Equal(out, png_.Bytes()) {
		t.Error("a small image changed")
	}
	if mt, _ := fitImage("image/webp", []byte("x"), 1600); mt != "image/webp" {
		t.Error("webp changed")
	}
	if _, out := fitImage("image/png", png_.Bytes(), 0); !bytes.Equal(out, png_.Bytes()) {
		t.Error("maxSide 0 changed it")
	}
}

func TestOllamaDocumentReaderSchema(t *testing.T) {
	var got map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"message":{"content":"{}"}}`))
	}))
	defer srv.Close()
	c := NewOllamaDocumentReader(srv.URL, "m", 0)
	schema := json.RawMessage(`{"type":"object","required":["a"]}`)
	if _, err := c.ReadDocumentWithSchema(context.Background(), "", "", []Attachment{{MediaType: "image/png", Data: []byte{1}}}, schema); err != nil {
		t.Fatal(err)
	}
	if string(got["format"]) != string(schema) {
		t.Errorf("format %s, want the schema", got["format"])
	}
	if _, err := c.ReadDocumentWithSchema(context.Background(), "", "", nil, json.RawMessage(`{`)); err == nil {
		t.Error("an invalid schema was sent")
	}
}
