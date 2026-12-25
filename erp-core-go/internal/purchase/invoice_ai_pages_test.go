package purchase

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"erp-core-go/internal/ai/llm"
)

// pageReader answers one canned JSON per call, like a local model read a
// page at a time.
type pageReader struct {
	answers []string
	calls   [][]llm.Attachment
	prompts []string
}

func (p *pageReader) PagesPerRequest() int        { return 1 }
func (p *pageReader) Reads(mediaType string) bool { return strings.HasPrefix(mediaType, "image/") }
func (p *pageReader) ReadDocument(_ context.Context, _, prompt string, files []llm.Attachment) (string, error) {
	p.calls = append(p.calls, files)
	p.prompts = append(p.prompts, prompt)
	if len(p.calls) > len(p.answers) {
		return "", fmt.Errorf("unexpected call %d", len(p.calls))
	}
	return p.answers[len(p.calls)-1], nil
}

func TestReadWithAIPageAtATime(t *testing.T) {
	r := &pageReader{answers: []string{
		"```json\n" + `{"invoice_number":"SL/6256","invoice_date":"2026-12-02","supplier_name":"Sports Co","supplier_gstin":"33AAAAA0000A1Z5",
		 "invoice_total":null,"lines":[{"item":"Cricket Bat","quantity":2,"unit":"PCS","rate":"500","gst_rate":18,"line_total":1180}]}` + "\n```",
		`{"invoice_number":"","invoice_total":"2360","total_quantity":4,"lines":[{"item":"Tennis Ball","quantity":"2","rate":500,"gst_rate":"18","line_total":"1180"}]}`,
		`{"invoice_number":"","lines":[]}`,
	}}
	h := &Handler{Reader: r}
	files := []attachment{{"image/jpeg", []byte{1}}, {"image/jpeg", []byte{2}}, {"image/png", []byte{3}}}
	doc, err := h.readWithAI(context.Background(), files, invoiceTemplate{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 3 || len(r.calls[1]) != 1 || r.calls[1][0].Data[0] != 2 {
		t.Fatalf("calls %v, want one page each, in order", r.calls)
	}
	if !strings.Contains(r.prompts[2], "page 3 of 3") {
		t.Errorf("prompt doesn't name the page: %q", r.prompts[2])
	}
	if doc.InvoiceNumber != "SL/6256" || doc.InvoiceDate != "2026-12-02" || doc.Total != "2360.00" || doc.SubtotalQty != "4" {
		t.Errorf("header %+v", doc)
	}
	if len(doc.Rows) != 2 || doc.Rows[0].Item != "Cricket Bat" || doc.Rows[1].Item != "Tennis Ball" || doc.Rows[1].Quantity != "2" {
		t.Errorf("rows %+v", doc.Rows)
	}
	if len(doc.GSTINs) != 1 || doc.GSTINs[0] != "33AAAAA0000A1Z5" {
		t.Errorf("GSTINs %v", doc.GSTINs)
	}
}

func TestReadWithAIPagesNoLines(t *testing.T) {
	h := &Handler{Reader: &pageReader{answers: []string{`{"lines":[]}`, `{"lines":null}`}}}
	_, err := h.readWithAI(context.Background(), []attachment{{"image/jpeg", []byte{1}}, {"image/jpeg", []byte{2}}}, invoiceTemplate{})
	if err != errNoTable {
		t.Fatalf("err %v, want errNoTable", err)
	}
}

func TestAIReads(t *testing.T) {
	h := &Handler{Reader: &pageReader{}}
	if h.aiReads("application/pdf") || !h.aiReads("image/jpeg") {
		t.Error("a page reader reads images only")
	}
	if !(&Handler{Reader: llm.NewDocumentReader("k", "")}).aiReads("application/pdf") {
		t.Error("Anthropic reads PDFs")
	}
}

// A blank page that a small model "reads" as a made-up line with no
// amounts (and a made-up total) is left out, header and totals too.
func TestReadWithAIIgnoresInventedPage(t *testing.T) {
	h := &Handler{Reader: &pageReader{answers: []string{
		`{"invoice_number":"SC/1","invoice_total":"17790","lines":[{"item":"MAVIS 350","quantity":18,"rate":"183.33","line_total":"3,300"}]}`,
		`{"invoice_number":"INV-001","invoice_total":"1234.56","lines":[{"item":"T-Shirts","quantity":10,"rate":null,"line_total":null}]}`,
	}}}
	doc, err := h.readWithAI(context.Background(), []attachment{{"image/jpeg", []byte{1}}, {"image/jpeg", []byte{2}}}, invoiceTemplate{})
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Rows) != 1 || doc.Rows[0].Item != "MAVIS 350" || doc.Total != "17790.00" || doc.InvoiceNumber != "SC/1" {
		t.Fatalf("got %+v", doc)
	}
}

func TestAIInvoiceSchema(t *testing.T) {
	var v struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(aiInvoiceSchema, &v); err != nil {
		t.Fatal(err)
	}
	// Every field of aiInvoice is in the schema and required.
	for _, f := range []string{"invoice_number", "invoice_date", "supplier_name", "supplier_gstin", "buyer_gstin", "invoice_total", "total_quantity", "lines_total", "lines"} {
		if _, ok := v.Properties[f]; !ok || !contains(v.Required, f) {
			t.Errorf("%s missing or not required", f)
		}
	}
}

// One page to a page reader still goes the page way (page prompt, schema).
func TestReadWithAIOnePage(t *testing.T) {
	r := &pageReader{answers: []string{`{"invoice_number":"A1","lines":[{"item":"Bat","quantity":"1","rate":"100","line_total":"105"}]}`}}
	doc, err := (&Handler{Reader: r}).readWithAI(context.Background(), []attachment{{"image/jpeg", []byte{1}}}, invoiceTemplate{})
	if err != nil || len(doc.Rows) != 1 {
		t.Fatalf("%v %+v", err, doc)
	}
	if !strings.Contains(r.prompts[0], "page 1 of 1") || !strings.Contains(r.prompts[0], "line_total") {
		t.Errorf("not the page prompt: %q", r.prompts[0])
	}
}
