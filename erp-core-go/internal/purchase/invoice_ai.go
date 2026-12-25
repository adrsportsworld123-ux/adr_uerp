package purchase

// The invoice reader's AI path (§3.90): photos and scanned PDFs, which
// carry no text to read. The model transcribes the invoice into the same
// printed rows the PDF-text path finds (rawRow) — cell by cell, as
// printed, no rules applied — and the supplier's template then turns
// them into lines exactly as it does for a typed PDF (buildLines). So the
// template decides the names, sizes, cost and brand either way, and the
// model is only ever asked to copy what is on the page.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"erp-core-go/internal/ai/llm"
)

type attachment struct {
	mediaType string
	data      []byte
}

func aiMediaType(t string) bool {
	switch t {
	case "image/jpeg", "image/png", "image/webp", "application/pdf":
		return true
	}
	return false
}

const aiSystemPrompt = `You transcribe supplier purchase invoices (Indian GST tax invoices) for a retail shop's purchase entry.
Copy exactly what is printed. Never guess, total, convert or correct anything. Reply with JSON only, no prose.`

// aiNumber accepts what a model may answer for a number: a number, a
// numeric string, or null.
type aiNumber string

func (n *aiNumber) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" || s == `""` {
		*n = ""
		return nil
	}
	var str string
	if json.Unmarshal(b, &str) == nil {
		*n = aiNumber(strings.TrimSpace(str))
		return nil
	}
	var f float64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	*n = aiNumber(strconv.FormatFloat(f, 'f', -1, 64))
	return nil
}

type aiInvoice struct {
	InvoiceNumber string   `json:"invoice_number"`
	InvoiceDate   string   `json:"invoice_date"`
	SupplierName  string   `json:"supplier_name"`
	SupplierGSTIN string   `json:"supplier_gstin"`
	BuyerGSTIN    string   `json:"buyer_gstin"`
	Total         aiNumber `json:"invoice_total"`
	TotalQuantity aiNumber `json:"total_quantity"`
	LinesTotal    aiNumber `json:"lines_total"`
	Lines         []struct {
		Item      string   `json:"item"`
		Variant   string   `json:"variant"`
		HSN       string   `json:"hsn"`
		Quantity  aiNumber `json:"quantity"`
		Unit      string   `json:"unit"`
		MRP       aiNumber `json:"mrp"`
		Rate      aiNumber `json:"rate"`
		TaxAmount aiNumber `json:"tax_amount"`
		GSTRate   aiNumber `json:"gst_rate"`
		LineTotal aiNumber `json:"line_total"`
	} `json:"lines"`
}

// aiInvoiceSchema: aiInvoice as a JSON schema, for a reader that can be
// held to one (a local Ollama model): every field required, so none is
// dropped. Values are strings or null (aiNumber reads both), which keeps
// the grammar simple; the prompt says what goes in each.
var aiInvoiceSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "invoice_number": {"type": "string"},
    "invoice_date": {"type": "string"},
    "supplier_name": {"type": "string"},
    "supplier_gstin": {"type": "string"},
    "buyer_gstin": {"type": "string"},
    "lines": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "item": {"type": "string"},
          "variant": {"type": "string"},
          "hsn": {"type": "string"},
          "quantity": {"type": ["string", "null"]},
          "unit": {"type": "string"},
          "mrp": {"type": ["string", "null"]},
          "rate": {"type": ["string", "null"]},
          "tax_amount": {"type": ["string", "null"]},
          "gst_rate": {"type": ["string", "null"]},
          "line_total": {"type": ["string", "null"]}
        },
        "required": ["item", "variant", "hsn", "quantity", "unit", "mrp", "rate", "tax_amount", "gst_rate", "line_total"]
      }
    },
    "total_quantity": {"type": ["string", "null"]},
    "lines_total": {"type": ["string", "null"]},
    "invoice_total": {"type": ["string", "null"]}
  },
  "required": ["invoice_number", "invoice_date", "supplier_name", "supplier_gstin", "buyer_gstin", "lines", "total_quantity", "lines_total", "invoice_total"]
}`)

func aiPrompt(tpl invoiceTemplate) string {
	var b strings.Builder
	b.WriteString(`Transcribe this invoice (every page / photo given, in order) into this JSON:
{
  "invoice_number": "as printed",
  "invoice_date": "YYYY-MM-DD (the invoice date; Indian invoices print the day first)",
  "supplier_name": "the seller's name",
  "supplier_gstin": "the seller's GSTIN",
  "buyer_gstin": "the buyer's GSTIN, or empty",
  "invoice_total": the grand total payable as printed,
  "total_quantity": the quantity on the item table's total row, or null,
  "lines_total": the amount on the item table's total row, or null,
  "lines": [ one entry per item line of the item table, in printed order:
    {"item": "the item name, with all its wrapped rows joined",
     "variant": "the text in a batch / size / variant column, as printed, or empty",
     "hsn": "HSN code or empty",
     "quantity": number, "unit": "PCS / KG / ... as printed, or empty",
     "mrp": number or null, "rate": the printed rate number or null,
     "tax_amount": number or null, "gst_rate": the GST percent printed for the line, or null,
     "line_total": the line's printed total amount}
  ]
}
Rules: numbers without currency signs or thousands separators. Do not include the total row, taxes summary, bank details or anything outside the item table in "lines". If a value isn't printed, use null or "". If a photo is cut off, transcribe what is visible only.`)
	var heads []string
	for _, f := range tpl.Columns.fields() {
		if f.field == "serial" {
			continue
		}
		heads = append(heads, f.field+" = "+strings.Join(f.labels, " / "))
	}
	if tpl.Saved {
		fmt.Fprintf(&b, "\nThis supplier (%s) prints these column headings: %s.", tpl.Supplier, strings.Join(heads, "; "))
	}
	if tpl.Options.VariantUse == "size" {
		b.WriteString("\nA column headed like \"BATCH NO.\" may hold sizes or the MRP instead of a batch: copy it into \"variant\" exactly as printed.")
	}
	if tpl.Options.AIHints != "" {
		b.WriteString("\nAbout this supplier's invoices: " + tpl.Options.AIHints)
	}
	return b.String()
}

// jsonObject: the outermost {...} in a model's answer (which may come in a
// ```json fence or with a sentence around it).
func jsonObject(s string) (string, error) {
	i := strings.Index(s, "{")
	j := strings.LastIndex(s, "}")
	if i < 0 || j <= i {
		return "", errors.New("no JSON object in the answer")
	}
	return s[i : j+1], nil
}

// decodeAIInvoice: the model's answer as the invoice JSON.
func decodeAIInvoice(answer string) (aiInvoice, error) {
	var inv aiInvoice
	obj, err := jsonObject(answer)
	if err != nil {
		return inv, err
	}
	if err := json.Unmarshal([]byte(obj), &inv); err != nil {
		return inv, fmt.Errorf("the answer isn't the invoice JSON: %w", err)
	}
	return inv, nil
}

// mergeAIPages joins the answers for an invoice read a page at a time
// (a local model): the header from the first page that prints it, the
// totals from the last page that prints them (the grand total is at the
// end), and every page's lines in page order.
func mergeAIPages(pages []aiInvoice) aiInvoice {
	var m aiInvoice
	first := func(dst *string, v string) {
		if *dst == "" {
			*dst = strings.TrimSpace(v)
		}
	}
	for _, p := range pages {
		first(&m.InvoiceNumber, p.InvoiceNumber)
		first(&m.InvoiceDate, p.InvoiceDate)
		first(&m.SupplierName, p.SupplierName)
		first(&m.SupplierGSTIN, p.SupplierGSTIN)
		first(&m.BuyerGSTIN, p.BuyerGSTIN)
		if p.Total != "" {
			m.Total = p.Total
		}
		if p.TotalQuantity != "" {
			m.TotalQuantity = p.TotalQuantity
		}
		if p.LinesTotal != "" {
			m.LinesTotal = p.LinesTotal
		}
		m.Lines = append(m.Lines, p.Lines...)
	}
	return m
}

// parseAIInvoice turns the model's answer into the printed rows.
func parseAIInvoice(answer string) (rawDoc, error) {
	inv, err := decodeAIInvoice(answer)
	if err != nil {
		return rawDoc{Columns: map[string]string{}}, err
	}
	return aiRawDoc(inv)
}

// aiRawDoc: the invoice JSON as the printed rows the template reads.
func aiRawDoc(inv aiInvoice) (rawDoc, error) {
	doc := rawDoc{Columns: map[string]string{}}
	if len(inv.Lines) == 0 {
		return doc, errNoTable
	}
	doc.InvoiceNumber = strings.TrimSpace(inv.InvoiceNumber)
	doc.InvoiceDate = parseDocDate(inv.InvoiceDate)
	doc.SupplierName = strings.TrimSpace(inv.SupplierName)
	for _, g := range []string{inv.SupplierGSTIN, inv.BuyerGSTIN} {
		if g = strings.ToUpper(strings.ReplaceAll(g, " ", "")); gstinRE.MatchString(g) && !contains(doc.GSTINs, g) {
			doc.GSTINs = append(doc.GSTINs, g)
		}
	}
	if v, ok := firstNumber(string(inv.Total)); ok {
		doc.Total = money(v)
	}
	if v, ok := firstNumber(string(inv.TotalQuantity)); ok {
		doc.SubtotalQty = qtyText(v)
	}
	if v, ok := firstNumber(string(inv.LinesTotal)); ok {
		doc.SubtotalTotal = money(v)
	}
	for _, l := range inv.Lines {
		qty := string(l.Quantity)
		if l.Unit != "" && qty != "" {
			qty += " " + l.Unit
		}
		gst := string(l.GSTRate)
		if gst != "" && !strings.Contains(gst, "%") {
			gst += "%"
		}
		doc.Rows = append(doc.Rows, rawRow{
			Item: l.Item, Variant: l.Variant, HSN: l.HSN, Quantity: qty, MRP: string(l.MRP), Rate: string(l.Rate),
			Tax: string(l.TaxAmount), GSTRate: gst, Total: string(l.LineTotal),
		})
	}
	return doc, nil
}

// readWithAI sends the files to the configured model and reads its answer.
// A reader that wants fewer pages per call (a local Ollama model) gets
// them in turn, and the answers are merged.
func (h *Handler) readWithAI(ctx context.Context, files []attachment, tpl invoiceTemplate) (rawDoc, error) {
	var att []llm.Attachment
	for _, f := range files {
		att = append(att, llm.Attachment{MediaType: f.mediaType, Data: f.data})
	}
	// A page reader (a local model) always goes page by page, even for one
	// page: that path carries the page prompt and the schema.
	pr, paged := h.Reader.(llm.PageReader)
	if !paged || pr.PagesPerRequest() <= 0 {
		answer, err := h.Reader.ReadDocument(ctx, aiSystemPrompt, aiPrompt(tpl), att)
		if err != nil {
			return rawDoc{}, err
		}
		return parseAIInvoice(answer)
	}
	per := pr.PagesPerRequest()
	var pages []aiInvoice
	for i := 0; i < len(att); i += per {
		part := att[i:min(i+per, len(att))]
		prompt := pagePrompt(tpl, i/per+1, (len(att)+per-1)/per)
		var answer string
		var err error
		if sr, ok := h.Reader.(llm.SchemaReader); ok {
			answer, err = sr.ReadDocumentWithSchema(ctx, aiSystemPrompt, prompt, part, aiInvoiceSchema)
		} else {
			answer, err = h.Reader.ReadDocument(ctx, aiSystemPrompt, prompt, part)
		}
		if err != nil {
			return rawDoc{}, fmt.Errorf("page %d: %w", i/per+1, err)
		}
		inv, err := decodeAIInvoice(answer)
		if err != nil {
			return rawDoc{}, fmt.Errorf("page %d: %w", i/per+1, err)
		}
		if invented(inv) {
			log.Printf("purchase: AI invoice read: page %d's lines carry no amounts — page ignored", i/per+1)
			continue
		}
		pages = append(pages, inv)
	}
	return aiRawDoc(mergeAIPages(pages))
}

// invented: a page's answer whose lines carry neither a rate nor an
// amount. A small local model asked about a blank or nearly blank page
// can make up a line (and a total) rather than answer "nothing"; a real
// item line always prints at least one of the two. Such a page is left
// out entirely, its header and totals too.
func invented(inv aiInvoice) bool {
	if len(inv.Lines) == 0 {
		return false
	}
	for _, l := range inv.Lines {
		if _, ok := firstNumber(string(l.Rate)); ok {
			return false
		}
		if _, ok := firstNumber(string(l.LineTotal)); ok {
			return false
		}
	}
	return true
}

// pagePrompt: the prompt for one page of an invoice read a page at a time
// (a local model). Small models tend to drop the last field of each line,
// so the line total is asked for by name.
func pagePrompt(tpl invoiceTemplate, page, pages int) string {
	return aiPrompt(tpl) + fmt.Sprintf("\nThis is page %d of %d of one invoice: transcribe this page only. "+
		"Leave a header or total field empty (or null) when this page doesn't print it, and \"lines\" empty when this page has no item table. "+
		"Every entry in \"lines\" must include \"line_total\": the amount printed in that line's last column (Total / Amount / Net Amount), never left out.",
		page, pages)
}

// aiReads: whether the configured reader reads this file as it is (a
// local model reads images only; the web admin then sends a scanned PDF's
// pages as images).
func (h *Handler) aiReads(mediaType string) bool {
	if c, ok := h.Reader.(llm.MediaTypeChecker); ok {
		return c.Reads(mediaType)
	}
	return true
}
