// erpctl: one-off administration for an installed system (installer/,
// docs/phase0_1_design.md §3.94). Not part of the API.
//
//	erpctl setup   onboard the business on its subscription plan, through
//	               the same code as the SaaS console's "New merchant"
//	               (subscriptions.PlatformHandler.CreateMerchant): its
//	               chart of accounts, roles, first branch, owner account
//	               and subscription; create (or reset) the platform admin
//	               who manages plans; and switch off the demo merchant the
//	               migrations seed (acme-sports), so its known test logins
//	               can't be used.
//	erpctl plans   list the active plans (code, name, trial days), for the
//	               installer to offer.
//
// It connects as the API does (DATABASE_DSN, the app role), so it is held
// to row-level security like the API. Passwords come from the environment
// (ERP_ADMIN_PASSWORD, ERP_PLATFORM_PASSWORD), never the command line,
// so they don't show in the process list.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"erp-core-go/internal/authn"
	"erp-core-go/internal/db"
	"erp-core-go/internal/subscriptions"
)

// demoMerchantCode: the merchant migrations/002_seed.sql creates for
// development; later migrations seed data for it, so it stays, suspended.
const demoMerchantCode = "acme-sports"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var err error
	switch os.Args[1] {
	case "setup":
		err = setup(ctx, os.Args[2:])
	case "plans":
		err = plans(ctx, os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "erpctl:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: erpctl setup|plans [flags]   (DATABASE_DSN must be set)")
	os.Exit(2)
}

func connect(ctx context.Context) (*db.DB, error) {
	dsn := os.Getenv("DATABASE_DSN")
	if dsn == "" {
		return nil, errors.New("DATABASE_DSN is not set")
	}
	return db.New(ctx, dsn)
}

func plans(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("plans", flag.ExitOnError)
	_ = fs.Parse(args)
	database, err := connect(ctx)
	if err != nil {
		return err
	}
	defer database.Close()
	rows, err := database.Pool.Query(ctx, `SELECT code, name, trial_days FROM plans WHERE active ORDER BY sort_order, code`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var code, name string
		var trial int
		if err := rows.Scan(&code, &name, &trial); err != nil {
			return err
		}
		fmt.Printf("%s\t%s\t%d\n", code, name, trial)
	}
	return rows.Err()
}

func setup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	code := fs.String("merchant-code", "", "merchant code people sign in with (3-40 lower-case letters, digits, hyphens)")
	legal := fs.String("legal-name", "", "the business's legal name")
	trade := fs.String("trade-name", "", "trade name (optional)")
	gstin := fs.String("gstin", "", "GSTIN (optional)")
	branchName := fs.String("branch-name", "Main", "first branch's name")
	branchCode := fs.String("branch-code", "MAIN", "first branch's code")
	adminName := fs.String("admin-name", "", "owner's name (Merchant Admin)")
	adminEmail := fs.String("admin-email", "", "owner's email (sign-in)")
	plan := fs.String("plan", "freemium", "subscription plan code")
	trial := fs.Bool("trial", false, "start the plan's free trial")
	platformEmail := fs.String("platform-email", "", "platform admin's email (subscription console)")
	platformName := fs.String("platform-name", "Platform Admin", "platform admin's name")
	keepDemo := fs.Bool("keep-demo", false, "leave the demo merchant active (development only)")
	_ = fs.Parse(args)

	adminPassword := os.Getenv("ERP_ADMIN_PASSWORD")
	platformPassword := os.Getenv("ERP_PLATFORM_PASSWORD")
	switch {
	case *platformEmail == "" || !strings.Contains(*platformEmail, "@"):
		return errors.New("--platform-email is required")
	case len(platformPassword) < 8 || len(platformPassword) > 72:
		return errors.New("ERP_PLATFORM_PASSWORD must be 8 to 72 characters")
	case adminPassword == "":
		return errors.New("ERP_ADMIN_PASSWORD is not set")
	}

	database, err := connect(ctx)
	if err != nil {
		return err
	}
	defer database.Close()

	// 1. The platform admin who manages plans and subscriptions.
	staffID, err := upsertPlatformStaff(ctx, database, *platformEmail, *platformName, platformPassword)
	if err != nil {
		return fmt.Errorf("platform admin: %w", err)
	}

	// 2. The business, on its plan — the console's own onboarding handler.
	body := map[string]any{
		"code": *code, "legal_name": *legal, "trade_name": *trade, "gstin": *gstin,
		"plan_code": *plan, "start_trial": *trial,
		"branch": map[string]string{"name": *branchName, "code": *branchCode},
		"admin":  map[string]string{"name": *adminName, "email": *adminEmail, "password": adminPassword},
		"reason": "Installed on this computer (erpctl setup)",
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/platform/merchants", bytes.NewReader(raw)).
		WithContext(authn.WithClaims(ctx, &authn.Claims{UserID: staffID}))
	rec := httptest.NewRecorder()
	(&subscriptions.PlatformHandler{DB: database}).CreateMerchant(rec, req)
	if rec.Code != http.StatusCreated {
		var e struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		if e.Error.Message == "" {
			e.Error.Message = strings.TrimSpace(rec.Body.String())
		}
		return fmt.Errorf("could not set up the business: %s %s", e.Error.Code, e.Error.Message)
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// 3. The demo merchant's well-known test accounts must not work here.
	if !*keepDemo {
		if err := switchOffDemo(ctx, database, staffID); err != nil {
			return fmt.Errorf("demo merchant: %w", err)
		}
	}

	out, _ := json.MarshalIndent(map[string]any{
		"merchant_code": created["code"], "merchant_id": created["merchant_id"], "branch_id": created["branch_id"],
		"plan": created["plan"], "trial": *trial, "admin_email": strings.ToLower(strings.TrimSpace(*adminEmail)),
		"platform_admin": strings.ToLower(*platformEmail), "demo_merchant_suspended": !*keepDemo,
	}, "", "  ")
	fmt.Println(string(out))
	return nil
}

// upsertPlatformStaff sets the platform admin's password (creating the
// account if needed) and returns its id.
func upsertPlatformStaff(ctx context.Context, database *db.DB, email, name, password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	var id string
	err = database.Pool.QueryRow(ctx, `
		INSERT INTO platform_staff (email, name, password_hash, status)
		VALUES ($1, $2, $3, 'active')
		ON CONFLICT (email) DO UPDATE SET password_hash = EXCLUDED.password_hash, status = 'active',
		    failed_login_attempts = 0, locked_until = NULL
		RETURNING id::text`, email, strings.TrimSpace(name), string(hash)).Scan(&id)
	return id, err
}

// switchOffDemo suspends the seeded demo merchant (login needs an active
// merchant), deactivates its users and clears their passwords and PINs,
// and disables every other platform account (the seed's ops@ account) but
// the one just set up.
func switchOffDemo(ctx context.Context, database *db.DB, keepStaffID string) error {
	var demoID string
	err := database.Pool.QueryRow(ctx, `
		UPDATE merchants SET status = 'suspended', status_changed_at = now(),
		       status_reason = 'Demo data from the database setup; not used on this installation'
		WHERE code = $1 RETURNING id::text`, demoMerchantCode).Scan(&demoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if err := database.WithTenant(ctx, demoID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE users SET status = 'inactive', password_hash = NULL, pin_hash = NULL`)
		return err
	}); err != nil {
		return err
	}
	_, err = database.Pool.Exec(ctx, `UPDATE platform_staff SET status = 'disabled' WHERE id::text <> $1`, keepStaffID)
	return err
}
