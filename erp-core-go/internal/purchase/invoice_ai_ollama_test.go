//go:build ollama

package purchase

// A live check of the local AI reader against a real Ollama server — not
// part of the normal test run (build tag "ollama"):
//
//	OLLAMA_TEST_IMAGES=page1.jpg,page2.jpg \
//	OLLAMA_BASE_URL=http://localhost:11434 INVOICE_READER_OLLAMA_MODEL=qwen2.5vl:3b \
//	go test -tags ollama -run TestOllamaReadsInvoice -v -timeout 30m ./internal/purchase
//
// It prints what was read and the checks the screen would show; it fails
// only when nothing could be read.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"erp-core-go/internal/ai/llm"
)

func TestOllamaReadsInvoice(t *testing.T) {
	paths := strings.Split(os.Getenv("OLLAMA_TEST_IMAGES"), ",")
	if paths[0] == "" {
		t.Skip("set OLLAMA_TEST_IMAGES")
	}
	base := os.Getenv("OLLAMA_BASE_URL")
	if base == "" {
		base = "http://localhost:11434"
	}
	model := os.Getenv("INVOICE_READER_OLLAMA_MODEL")
	if model == "" {
		model = "qwen2.5vl:3b"
	}
	var files []attachment
	for _, p := range paths {
		b, err := os.ReadFile(strings.TrimSpace(p))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, attachment{mediaType: "image/jpeg", data: b})
	}
	h := &Handler{Reader: llm.NewOllamaDocumentReader(base, model, 30*time.Minute)}
	tpl := invoiceTemplate{}
	tpl.Columns = tpl.Columns.withDefaults()
	_ = tpl.Options.normalize()

	if os.Getenv("OLLAMA_TEST_RAW") != "" {
		var att []llm.Attachment
		for _, f := range files {
			att = append(att, llm.Attachment{MediaType: f.mediaType, Data: f.data})
		}
		answer, err := h.Reader.ReadDocument(context.Background(), aiSystemPrompt, pagePrompt(tpl, 1, len(att)), att[:1])
		t.Logf("raw answer (page 1): %s (err %v)", answer, err)
		return
	}
	start := time.Now()
	doc, err := h.readWithAI(context.Background(), files, tpl)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	t.Logf("read %d page(s) in %s with %s", len(files), time.Since(start).Round(time.Second), model)
	t.Logf("invoice %q date %q total %q gstins %v supplier %q subtotal qty %q amount %q",
		doc.InvoiceNumber, doc.InvoiceDate, doc.Total, doc.GSTINs, doc.SupplierName, doc.SubtotalQty, doc.SubtotalTotal)
	lines := buildLines(doc.Rows, tpl.Options, nil)
	sum := 0.0
	for _, l := range lines {
		t.Logf("  %-45q qty %-4s mrp %-8s gst %-3s total %-9s cost %-12s variant %q notes %v",
			l.ItemName, l.Quantity, l.MRP, l.GSTRate, l.LineTotal, l.UnitCost, l.Variant, l.Notes)
		if v, ok := firstNumber(l.LineTotal); ok {
			sum += v
		}
	}
	t.Logf("%d lines adding to %s", len(lines), money(sum))
	if len(lines) == 0 {
		t.Fatal("no lines read")
	}
}
