// Command api is the Go transactional-core service's entry point for
// Phase 0/1: auth (login) + the barcode-scan catalog lookup, wired against
// a real Postgres instance with row-level-security tenant isolation.
package main

import (
	"context"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // IANA zones for merchant and branch clocks (migrations/064), whatever the container ships

	"erp-core-go/internal/activity"
	"erp-core-go/internal/ai/llm"
	"erp-core-go/internal/authn"
	"erp-core-go/internal/config"
	"erp-core-go/internal/customers"
	"erp-core-go/internal/db"
	"erp-core-go/internal/einvoice"
	"erp-core-go/internal/httpserver"
	"erp-core-go/internal/inventory"
	"erp-core-go/internal/notifications"
	"erp-core-go/internal/pricing"
	"erp-core-go/internal/purchase"
	"erp-core-go/internal/quotations"
	"erp-core-go/internal/reportbuilder"
	"erp-core-go/internal/sales"
	"erp-core-go/internal/search"
	"erp-core-go/internal/subscriptions"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg := config.Load()

	database, err := db.New(ctx, cfg.DatabaseDSN)
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	defer database.Close()

	issuer := authn.NewTokenIssuer(cfg.JWTSecret, "erp-core-go", 24*time.Hour)

	searchClient := search.NewClient(cfg.OpenSearchURL)
	if searchClient.Enabled() {
		// Best-effort: OpenSearch being briefly unreachable at boot must
		// never stop the whole API from starting — search is layered on
		// top of Postgres, not load-bearing for it. GET /products/search
		// and POST /search/reindex retry EnsureIndex themselves.
		if err := searchClient.EnsureIndex(ctx); err != nil {
			log.Printf("search: ensure index at startup: %v (will retry lazily)", err)
		} else if count, err := searchClient.Count(ctx); err != nil {
			log.Printf("search: count documents at startup: %v", err)
		} else if stale, err := searchClient.CountStale(ctx); count == 0 || (err == nil && stale > 0) {
			// An index with zero documents at boot means either this is a
			// brand-new environment or OpenSearch's data was lost since
			// the last run (no volume, a wiped volume, disaster recovery)
			// — found live exactly this way once already. Backfill from
			// Postgres now rather than leaving search silently empty
			// until someone remembers POST /search/reindex exists.
			// Also when documents predate a field the search now sorts on
			// (open_price, migrations/063): a one-time refresh.
			log.Printf("search: index is empty or out of date at startup, backfilling from Postgres...")
			if indexed, err := search.BackfillAllTenants(ctx, database, searchClient); err != nil {
				log.Printf("search: startup backfill: %v", err)
			} else {
				log.Printf("search: startup backfill indexed %d document(s) across all tenants", indexed)
			}
		}
	}

	notifyProvider := notifications.NewProviderFromConfig(cfg.SMTPHost, notifications.SMTPConfig{
		Host: cfg.SMTPHost, Port: cfg.SMTPPort, Username: cfg.SMTPUsername, Password: cfg.SMTPPassword, From: cfg.SMTPFrom,
	})
	notify := &notifications.Handler{DB: database, Provider: notifyProvider, PhoneChannel: cfg.NotificationsPhoneChannel}

	// einvoice.NewStubGSPClient is the only GSPClient today — real IRN/
	// e-way-bill generation needs a licensed GSP (GST Suvidha Provider)
	// vendor decision the operator hasn't made yet (see
	// migrations/022_einvoice.sql's header comment). Swapping in a real
	// vendor later is a new GSPClient implementation constructed here,
	// nothing else in the stack changes.
	einv := &einvoice.Handler{DB: database, GSP: einvoice.NewStubGSPClient(), Provider: einvoice.ProviderStub}

	// llm.NewFromConfig returns ErrNotConfigured when LLM_PROVIDER is
	// unset — logged and left nil, not a startup failure, matching
	// OpenSearchURL's graceful-disable pattern above: NLP-BI and the AI
	// Copilot (internal/ai's Ask/CopilotChat) just answer 503
	// LLM_UNAVAILABLE until a provider is configured.
	llmClient, err := llm.NewFromConfig(llm.Config{
		Provider:        cfg.LLMProvider,
		AnthropicAPIKey: cfg.AnthropicAPIKey,
		AnthropicModel:  cfg.AnthropicModel,
		OllamaBaseURL:   cfg.OllamaBaseURL,
		OllamaModel:     cfg.OllamaModel,
	})
	if err != nil {
		if err == llm.ErrNotConfigured {
			log.Printf("llm: no provider configured — NLP-BI and the AI Copilot will answer 503 LLM_UNAVAILABLE")
		} else {
			log.Printf("llm: %v — NLP-BI and the AI Copilot will answer 503 LLM_UNAVAILABLE", err)
		}
	}

	// The purchase invoice reader's AI path (photos, scanned PDFs):
	// INVOICE_READER_PROVIDER picks Anthropic or a local Ollama vision
	// model; unset = Anthropic when a key is set, else off, and those reads
	// answer 503 AI_READER_UNAVAILABLE. Typed PDFs are read without it.
	invoiceReader, readerName, err := llm.NewDocumentReaderFromConfig(llm.DocumentReaderConfig{
		Provider:           cfg.InvoiceReaderProvider,
		AnthropicAPIKey:    cfg.AnthropicAPIKey,
		AnthropicModel:     cfg.InvoiceReaderModel,
		OllamaBaseURL:      cfg.OllamaBaseURL,
		OllamaModel:        cfg.InvoiceReaderOllamaModel,
		OllamaTimeout:      time.Duration(cfg.InvoiceReaderOllamaTimeoutSeconds) * time.Second,
		OllamaMaxImageSide: cfg.InvoiceReaderOllamaMaxSide,
	})
	switch {
	case err != nil:
		log.Printf("purchase: invoice reader off: %v (typed PDFs and CSV still import)", err)
	case invoiceReader == nil:
		log.Printf("purchase: no invoice reader (INVOICE_READER_PROVIDER / ANTHROPIC_API_KEY) — photos and scanned invoices can't be read (typed PDFs and CSV still import)")
	default:
		log.Printf("purchase: invoice reader: %s", readerName)
	}

	go sales.RunExpirySweeper(ctx, database, time.Minute)
	go quotations.RunExpirySweeper(ctx, database, time.Hour)
	go inventory.RunLowStockSweeper(ctx, database, notify, 15*time.Minute)
	go purchase.RunPaymentReminderSweeper(ctx, database, notify, time.Hour)
	go customers.RunReceivableReminderSweeper(ctx, database, notify, time.Hour)
	// Phase 10: applies due scheduled price changes. Every minute, so a
	// change set for 09:00 is live by 09:01 at the latest.
	go (&pricing.Handler{DB: database, Search: searchClient}).RunScheduledPriceSweeper(ctx, time.Minute)
	// Phase 16: subscription lifecycle transitions and renewal invoices.
	go subscriptions.RunSweeper(ctx, database, time.Hour)
	// Phase 16: background report exports (and pick-up after a restart).
	reportRunner := reportbuilder.NewRunner(database)
	go reportRunner.Run(ctx, 30*time.Second)

	// Every POS and web-admin action (internal/activity), written off the
	// request path; drained after the server stops accepting requests.
	activityLog := activity.NewRecorder(database)

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           httpserver.NewRouter(database, issuer, cfg.DevAuthToolsEnabled, searchClient, notify, einv, llmClient, cfg.HoldDurationMinutes, reportRunner, activityLog, invoiceReader),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("erp-core-go listening on %s", cfg.HTTPAddr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	activityLog.Close()
}
