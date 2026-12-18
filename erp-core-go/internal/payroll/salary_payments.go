package payroll

// Salary paid (migrations/088, phase0_1_design.md §3.93): money actually
// handed to an employee as their salary for a month, by cash, bank
// transfer or cheque. A payroll run says what is owed; this records what
// was paid, so a month shows paid / partly paid / due per employee.
//
//   - Against a finalized payslip it can't exceed the payslip's net pay
//     less what was already paid. Recorded without one, a finalized
//     payslip for the same employee and month is linked automatically,
//     so the same month can't be paid twice by mistake; a draft run for
//     that month has to be finalized first.
//   - With no payroll at all (a shop that pays fixed wages by hand) it is
//     simply the employee, the month and the amount.
//   - Posting: Dr 5300 Salaries & Wages (party: the employee), Cr Cash /
//     the bank account. A cheque goes on the issued-cheque register.
//   - Cancelling posts the reverse, dated today, and cancels a cheque not
//     yet cleared; nothing is deleted.
//
// Payroll runs, payslips and the loan recoveries finalizing a run posts
// are untouched.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"erp-core-go/internal/accounting"
	"erp-core-go/internal/audit"
	"erp-core-go/internal/authn"
	"erp-core-go/internal/banking"
	"erp-core-go/internal/httpx"
	"erp-core-go/internal/locale"
)

// AccountSalariesWages is the expense salary paid posts to (migrations/088).
const AccountSalariesWages = "5300"

type salaryErr struct {
	status int
	code   string
	msg    string
}

func (e salaryErr) Error() string { return e.msg }

func salaryInvalid(format string, a ...any) error {
	return salaryErr{http.StatusBadRequest, "INVALID_REQUEST", fmt.Sprintf(format, a...)}
}

func salaryConflict(code, format string, a ...any) error {
	return salaryErr{http.StatusConflict, code, fmt.Sprintf(format, a...)}
}

func salaryRespond(w http.ResponseWriter, err error, what string) {
	var m salaryErr
	switch {
	case errors.As(err, &m):
		httpx.Error(w, m.status, m.code, m.msg)
	case errors.Is(err, pgx.ErrNoRows):
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "salary payment not found")
	case errors.Is(err, accounting.ErrNoBankAccount):
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "bank account not found")
	case errors.Is(err, accounting.ErrBankAccountInactive):
		httpx.Error(w, http.StatusConflict, "BANK_ACCOUNT_INACTIVE", "that bank account is inactive")
	case errors.Is(err, accounting.ErrPeriodLocked):
		httpx.Error(w, http.StatusConflict, "PERIOD_LOCKED", "that date is in a locked accounting period")
	case banking.IsClientError(err):
		banking.WriteClientError(w, err)
	default:
		httpx.Error(w, http.StatusInternalServerError, "INTERNAL_ERROR", "could not "+what)
	}
}

// SalaryPayment is one payment as the API returns it.
type SalaryPayment struct {
	ID             string  `json:"salary_payment_id"`
	Number         string  `json:"payment_number"`
	UserID         string  `json:"user_id"`
	EmployeeName   string  `json:"employee_name"`
	EmployeeCode   *string `json:"employee_code"`
	BranchID       *string `json:"branch_id"`
	PayslipID      *string `json:"payslip_id"`
	PayrollRunID   *string `json:"payroll_run_id"`
	PeriodMonth    int     `json:"period_month"`
	PeriodYear     int     `json:"period_year"`
	Amount         string  `json:"amount"`
	PaidOn         string  `json:"paid_on"`
	Method         string  `json:"method"`
	BankAccountID  *string `json:"bank_account_id"`
	BankAccount    *string `json:"bank_account"`
	IssuedChequeID *string `json:"issued_cheque_id"`
	ChequeNumber   *string `json:"cheque_number"`
	ReferenceNo    *string `json:"reference_no"`
	Notes          *string `json:"notes"`
	Status         string  `json:"status"`
	CancelReason   *string `json:"cancel_reason"`
	CancelledAt    *string `json:"cancelled_at"`
	CreatedByName  *string `json:"created_by_name"`
	CreatedAt      string  `json:"created_at"`
	// Against a payslip: its net pay and, after this payment, what is
	// still due on it.
	NetPay *string `json:"net_pay,omitempty"`
	Due    *string `json:"due,omitempty"`
}

const salarySelect = `
	SELECT sp.id::text, sp.payment_number, sp.user_id::text, u.name, u.employee_code, sp.branch_id::text,
	       sp.payslip_id::text, sp.payroll_run_id::text, sp.period_month, sp.period_year, sp.amount::text, sp.paid_on::text,
	       sp.method, sp.bank_account_id::text,
	       (SELECT ba.bank_name || ' ••' || right(ba.account_number, 4) FROM bank_accounts ba WHERE ba.id = sp.bank_account_id),
	       sp.issued_cheque_id::text, (SELECT ic.cheque_number FROM issued_cheques ic WHERE ic.id = sp.issued_cheque_id),
	       sp.reference_no, sp.notes, sp.status, sp.cancel_reason, sp.cancelled_at::text, uc.name, sp.created_at::text,
	       p.net_pay::text,
	       CASE WHEN p.id IS NULL THEN NULL ELSE (p.net_pay - COALESCE((SELECT sum(x.amount) FROM salary_payments x
	            WHERE x.payslip_id = p.id AND x.status = 'posted'), 0))::text END
	FROM salary_payments sp
	JOIN users u ON u.id = sp.user_id
	LEFT JOIN users uc ON uc.id = sp.created_by
	LEFT JOIN payslips p ON p.id = sp.payslip_id`

func scanSalary(row pgx.Row) (SalaryPayment, error) {
	var s SalaryPayment
	err := row.Scan(&s.ID, &s.Number, &s.UserID, &s.EmployeeName, &s.EmployeeCode, &s.BranchID,
		&s.PayslipID, &s.PayrollRunID, &s.PeriodMonth, &s.PeriodYear, &s.Amount, &s.PaidOn,
		&s.Method, &s.BankAccountID, &s.BankAccount, &s.IssuedChequeID, &s.ChequeNumber,
		&s.ReferenceNo, &s.Notes, &s.Status, &s.CancelReason, &s.CancelledAt, &s.CreatedByName, &s.CreatedAt,
		&s.NetPay, &s.Due)
	return s, err
}

func loadSalary(ctx context.Context, tx pgx.Tx, id string) (SalaryPayment, error) {
	return scanSalary(tx.QueryRow(ctx, salarySelect+` WHERE sp.id::text = $1`, id))
}

func salaryToday(ctx context.Context, tx pgx.Tx) string {
	return time.Now().In(locale.Location(ctx, tx)).Format("2006-01-02")
}

// salaryLedger is the account the salary leaves through.
func salaryLedger(ctx context.Context, tx pgx.Tx, method, bankAccountID string) (accounting.JournalLine, error) {
	switch method {
	case "cash":
		return accounting.JournalLine{AccountCode: accounting.AccountCash}, nil
	case "bank_transfer", "cheque":
		code, err := accounting.BankLedgerCode(ctx, tx, bankAccountID)
		if err != nil {
			return accounting.JournalLine{}, err
		}
		l := accounting.JournalLine{AccountCode: code}
		if bankAccountID != "" {
			l.PartyType, l.PartyID = "bank_account", bankAccountID
		}
		return l, nil
	}
	return accounting.JournalLine{}, salaryInvalid("method must be cash, bank_transfer or cheque")
}

type salaryPaymentRequest struct {
	UserID         string  `json:"user_id"`
	PayslipID      string  `json:"payslip_id"`
	PeriodMonth    int     `json:"period_month"`
	PeriodYear     int     `json:"period_year"`
	Amount         float64 `json:"amount"`
	PaidOn         string  `json:"paid_on"`
	Method         string  `json:"method"`
	BankAccountID  string  `json:"bank_account_id"`
	ChequeBookID   string  `json:"cheque_book_id"`
	ChequeNumber   string  `json:"cheque_number"`
	ChequeDate     string  `json:"cheque_date"`
	ReferenceNo    string  `json:"reference_no"`
	Notes          string  `json:"notes"`
	IdempotencyKey string  `json:"idempotency_key"`
}

// CreateSalaryPayment: POST /payroll/salary-payments — payroll.manage.
// Records salary paid to one employee (see the file comment). A retry with
// the same idempotency_key returns the first payment.
func (h *Handler) CreateSalaryPayment(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	var req salaryPaymentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	req.UserID = strings.TrimSpace(req.UserID)
	req.PayslipID = strings.TrimSpace(req.PayslipID)
	req.Method = strings.TrimSpace(req.Method)
	req.ReferenceNo = strings.TrimSpace(req.ReferenceNo)
	req.Notes = strings.TrimSpace(req.Notes)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	req.Amount = math.Round(req.Amount*100) / 100
	msg := ""
	switch {
	case req.UserID == "" && req.PayslipID == "":
		msg = "choose the employee (user_id) or the payslip (payslip_id)"
	case req.Amount <= 0:
		msg = "the amount must be above 0"
	case req.Amount > 99999999:
		msg = "the amount is too large"
	case req.Method != "cash" && req.Method != "bank_transfer" && req.Method != "cheque":
		msg = "method must be cash, bank_transfer or cheque"
	case req.PayslipID == "" && (req.PeriodMonth < 1 || req.PeriodMonth > 12 || req.PeriodYear < 2000 || req.PeriodYear > 2100):
		msg = "choose the month the salary is for (period_month 1-12, period_year)"
	case req.PaidOn != "" && !validYMD(req.PaidOn):
		msg = "paid_on must be YYYY-MM-DD"
	case req.ChequeDate != "" && !validYMD(req.ChequeDate):
		msg = "cheque_date must be YYYY-MM-DD"
	case len(req.ReferenceNo) > 100 || len(req.Notes) > 500:
		msg = "the reference is at most 100 characters and the notes 500"
	case len(req.IdempotencyKey) > 100:
		msg = "idempotency_key is at most 100 characters"
	}
	if msg != "" {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", msg)
		return
	}
	if req.Method == "cash" {
		req.BankAccountID = ""
	}

	status := http.StatusCreated
	var resp SalaryPayment
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		if req.IdempotencyKey != "" {
			var id string
			err := tx.QueryRow(ctx, `SELECT id::text FROM salary_payments WHERE idempotency_key = $1`, req.IdempotencyKey).Scan(&id)
			if err == nil {
				status = http.StatusOK
				resp, err = loadSalary(ctx, tx, id)
				return err
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		today := salaryToday(ctx, tx)
		if req.PaidOn == "" {
			req.PaidOn = today
		}
		if req.PaidOn > today {
			return salaryInvalid("paid_on can't be in the future")
		}

		// The payslip: named, or the finalized one for this employee and month.
		var runID, runStatus string
		if req.PayslipID != "" {
			var userID string
			if err := tx.QueryRow(ctx, `
				SELECT p.user_id::text, pr.id::text, pr.status, pr.period_month, pr.period_year
				FROM payslips p JOIN payroll_runs pr ON pr.id = p.payroll_run_id WHERE p.id::text = $1`, req.PayslipID).
				Scan(&userID, &runID, &runStatus, &req.PeriodMonth, &req.PeriodYear); errors.Is(err, pgx.ErrNoRows) {
				return salaryInvalid("payslip not found")
			} else if err != nil {
				return err
			}
			if req.UserID != "" && req.UserID != userID {
				return salaryInvalid("that payslip is another employee's")
			}
			req.UserID = userID
			if runStatus != "finalized" {
				return salaryConflict("PAYROLL_RUN_NOT_FINALIZED", "finalize the %s payroll run before paying its salaries", monthName(req.PeriodMonth, req.PeriodYear))
			}
		} else {
			err := tx.QueryRow(ctx, `
				SELECT p.id::text, pr.id::text, pr.status
				FROM payslips p JOIN payroll_runs pr ON pr.id = p.payroll_run_id
				WHERE p.user_id::text = $1 AND pr.period_month = $2 AND pr.period_year = $3
				ORDER BY pr.status = 'finalized' DESC LIMIT 1`, req.UserID, req.PeriodMonth, req.PeriodYear).
				Scan(&req.PayslipID, &runID, &runStatus)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil && runStatus != "finalized" {
				return salaryConflict("PAYROLL_RUN_NOT_FINALIZED",
					"the %s payroll run is still a draft: finalize it, then pay against the payslip (a payment before the month ends is a salary advance, under Employee Loans)",
					monthName(req.PeriodMonth, req.PeriodYear))
			}
		}

		// An employee who has since left can still be paid what they're owed,
		// so their status isn't checked.
		var name string
		var branchID *string
		if err := tx.QueryRow(ctx, `SELECT name, branch_id::text FROM users WHERE id::text = $1 AND employee_code IS NOT NULL`, req.UserID).
			Scan(&name, &branchID); errors.Is(err, pgx.ErrNoRows) {
			return salaryInvalid("user_id is not an employee")
		} else if err != nil {
			return err
		}

		if req.PayslipID != "" {
			// Lock the payslip so two payments can't both fit under its net pay.
			var due string
			if err := tx.QueryRow(ctx, `
				SELECT (p.net_pay - COALESCE((SELECT sum(x.amount) FROM salary_payments x WHERE x.payslip_id = p.id AND x.status = 'posted'), 0))::text
				FROM payslips p WHERE p.id::text = $1 FOR UPDATE`, req.PayslipID).Scan(&due); err != nil {
				return err
			}
			d, _ := strconv.ParseFloat(due, 64)
			if d <= 0.004 {
				return salaryConflict("SALARY_ALREADY_PAID", "%s's salary for %s is already paid in full", name, monthName(req.PeriodMonth, req.PeriodYear))
			}
			if req.Amount > d+0.004 {
				return salaryConflict("SALARY_OVERPAYMENT", "only %s is due on %s's %s payslip", due, name, monthName(req.PeriodMonth, req.PeriodYear))
			}
		}

		credit, err := salaryLedger(ctx, tx, req.Method, req.BankAccountID)
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('salary_payments:' || current_setting('app.tenant_id')))`); err != nil {
			return err
		}
		var seq int
		if err := tx.QueryRow(ctx, `SELECT count(*) + 1 FROM salary_payments WHERE payment_number LIKE $1`, "SAL-"+req.PaidOn[:4]+"-%").Scan(&seq); err != nil {
			return err
		}
		number := fmt.Sprintf("SAL-%s-%05d", req.PaidOn[:4], seq)
		var id string
		if err := tx.QueryRow(ctx, `
			INSERT INTO salary_payments (merchant_id, payment_number, user_id, branch_id, payslip_id, payroll_run_id, period_month, period_year,
			                             amount, paid_on, method, bank_account_id, reference_no, notes, idempotency_key, created_by)
			VALUES (current_setting('app.tenant_id')::uuid, $1, $2::uuid, $3::uuid, NULLIF($4, '')::uuid, NULLIF($5, '')::uuid, $6, $7,
			        $8, $9::date, $10, NULLIF($11, '')::uuid, NULLIF($12, ''), NULLIF($13, ''), NULLIF($14, ''), $15::uuid)
			RETURNING id::text`,
			number, req.UserID, branchID, req.PayslipID, runID, req.PeriodMonth, req.PeriodYear,
			req.Amount, req.PaidOn, req.Method, req.BankAccountID, req.ReferenceNo, req.Notes, req.IdempotencyKey, claims.UserID).Scan(&id); err != nil {
			return err
		}
		period := monthName(req.PeriodMonth, req.PeriodYear)
		if req.Method == "cheque" && req.BankAccountID != "" {
			chequeDate := req.ChequeDate
			if chequeDate == "" {
				chequeDate = req.PaidOn
			}
			chequeID, err := banking.Issue(ctx, tx, banking.IssueRequest{BankAccountID: req.BankAccountID, ChequeBookID: req.ChequeBookID,
				ChequeNumber: req.ChequeNumber, ChequeDate: chequeDate, PayeeName: name, Amount: req.Amount,
				PartyType: "employee", PartyID: req.UserID, BranchID: derefString(branchID), Memo: "Salary " + period + " " + number}, claims.UserID)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE salary_payments SET issued_cheque_id = $2::uuid WHERE id::text = $1`, id, chequeID); err != nil {
				return err
			}
		}
		credit.Credit = req.Amount
		if _, err := accounting.PostJournalEntryOnDate(ctx, tx, derefString(branchID), "salary_payment", id,
			fmt.Sprintf("Salary %s paid to %s (%s)", period, name, number), claims.UserID, req.PaidOn, []accounting.JournalLine{
				{AccountCode: AccountSalariesWages, Debit: req.Amount, PartyType: "employee", PartyID: req.UserID},
				credit,
			}); err != nil {
			return err
		}
		if resp, err = loadSalary(ctx, tx, id); err != nil {
			return err
		}
		return audit.Log(ctx, tx, audit.Entry{EntityType: "salary_payment", EntityID: id, Action: "create", PerformedBy: claims.UserID, After: resp})
	})
	if err != nil {
		salaryRespond(w, err, "record the salary payment")
		return
	}
	httpx.JSON(w, status, resp)
}

// ListSalaryPayments: GET /payroll/salary-payments?user_id=&month=&year=&status=&q=&limit=
// — payroll.manage. total is the sum of the posted payments listed.
func (h *Handler) ListSalaryPayments(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	q := r.URL.Query()
	month, _ := strconv.Atoi(q.Get("month"))
	year, _ := strconv.Atoi(q.Get("year"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	list := []SalaryPayment{}
	total := "0.00"
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		where := `
			WHERE ($1 = '' OR sp.user_id::text = $1)
			  AND ($2 = 0 OR sp.period_month = $2)
			  AND ($3 = 0 OR sp.period_year = $3)
			  AND ($4 = '' OR sp.status = $4)
			  AND ($5 = '' OR u.name ILIKE '%' || $5 || '%' OR u.employee_code ILIKE '%' || $5 || '%' OR sp.payment_number ILIKE '%' || $5 || '%')`
		args := []any{q.Get("user_id"), month, year, q.Get("status"), strings.TrimSpace(q.Get("q"))}
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(sp.amount) FILTER (WHERE sp.status = 'posted'), 0)::text
			FROM salary_payments sp JOIN users u ON u.id = sp.user_id`+where, args...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, salarySelect+where+` ORDER BY sp.paid_on DESC, sp.created_at DESC LIMIT `+strconv.Itoa(limit), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			s, err := scanSalary(rows)
			if err != nil {
				return err
			}
			list = append(list, s)
		}
		return rows.Err()
	})
	if err != nil {
		salaryRespond(w, err, "list the salary payments")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"salary_payments": list, "total_paid": total})
}

// EmployeeSalaryPayments: GET /payroll/employees/{id}/salary-payments —
// the salary paid to one employee, newest first, and the total. Like
// GetMyPayslips the gate depends on whose id was asked for, so it is
// checked here: your own (posted only), or anyone's with payroll.manage
// (cancelled ones too, so the employee's record shows the full story).
func (h *Handler) EmployeeSalaryPayments(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	employeeID := chi.URLParam(r, "id")
	list := []SalaryPayment{}
	total := "0.00"
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		codes, err := authn.FetchPermissions(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		manager := authn.HasPermission(codes, "payroll.manage")
		if employeeID != claims.UserID && !manager {
			return salaryErr{http.StatusForbidden, "FORBIDDEN", "you don't have the payroll.manage permission"}
		}
		where := ` WHERE sp.user_id::text = $1 AND ($2 OR sp.status = 'posted')`
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(sp.amount) FILTER (WHERE sp.status = 'posted'), 0)::text
			FROM salary_payments sp`+where, employeeID, manager).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, salarySelect+where+` ORDER BY sp.period_year DESC, sp.period_month DESC, sp.paid_on DESC, sp.created_at DESC LIMIT 120`, employeeID, manager)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			s, err := scanSalary(rows)
			if err != nil {
				return err
			}
			list = append(list, s)
		}
		return rows.Err()
	})
	if err != nil {
		salaryRespond(w, err, "list the salary payments")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"salary_payments": list, "total_paid": total})
}

// RunSalaryStatus: GET /payroll/runs/{id}/salary-status — payroll.manage.
// Per payslip of the run: net pay, paid so far, due and paid / partly paid
// / unpaid; and the run's totals.
func (h *Handler) RunSalaryStatus(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	type row struct {
		PayslipID string `json:"payslip_id"`
		UserID    string `json:"user_id"`
		Name      string `json:"name"`
		NetPay    string `json:"net_pay"`
		Paid      string `json:"paid"`
		Due       string `json:"due"`
		Status    string `json:"payment_status"` // paid | partly_paid | unpaid
	}
	out := []row{}
	var runStatus, totalNet, totalPaid, totalDue string
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT status FROM payroll_runs WHERE id::text = $1`, chi.URLParam(r, "id")).Scan(&runStatus); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			WITH s AS (
			    SELECT p.id, p.user_id, u.name, p.net_pay,
			           COALESCE((SELECT sum(x.amount) FROM salary_payments x WHERE x.payslip_id = p.id AND x.status = 'posted'), 0) AS paid
			    FROM payslips p JOIN users u ON u.id = p.user_id WHERE p.payroll_run_id::text = $1)
			SELECT id::text, user_id::text, name, net_pay::text, paid::text, GREATEST(net_pay - paid, 0)::text,
			       CASE WHEN paid >= net_pay THEN 'paid' WHEN paid > 0 THEN 'partly_paid' ELSE 'unpaid' END
			FROM s ORDER BY name`, chi.URLParam(r, "id"))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var x row
			if err := rows.Scan(&x.PayslipID, &x.UserID, &x.Name, &x.NetPay, &x.Paid, &x.Due, &x.Status); err != nil {
				return err
			}
			out = append(out, x)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT COALESCE(sum(p.net_pay), 0)::text,
			       COALESCE(sum(LEAST(p.net_pay, paid)), 0)::text,
			       COALESCE(sum(GREATEST(p.net_pay - paid, 0)), 0)::text
			FROM (SELECT p.net_pay, COALESCE((SELECT sum(x.amount) FROM salary_payments x WHERE x.payslip_id = p.id AND x.status = 'posted'), 0) AS paid
			      FROM payslips p WHERE p.payroll_run_id::text = $1) p`, chi.URLParam(r, "id")).Scan(&totalNet, &totalPaid, &totalDue)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "no payroll run with this id")
		return
	} else if err != nil {
		salaryRespond(w, err, "load the salary status")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"run_status": runStatus, "payslips": out, "total_net": totalNet, "total_paid": totalPaid, "total_due": totalDue})
}

// CancelSalaryPayment: POST /payroll/salary-payments/{id}/cancel {reason}
// — payroll.manage. Posts the reverse (dated today) and cancels the cheque
// if one was written and hasn't cleared.
func (h *Handler) CancelSalaryPayment(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" || len(req.Reason) > 500 {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "give the reason for cancelling (up to 500 characters)")
		return
	}
	var resp SalaryPayment
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		id := chi.URLParam(r, "id")
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM salary_payments WHERE id::text = $1 FOR UPDATE`, id).Scan(&status); err != nil {
			return err
		}
		if status != "posted" {
			return salaryConflict("INVALID_STATE", "this payment is already cancelled")
		}
		before, err := loadSalary(ctx, tx, id)
		if err != nil {
			return err
		}
		if before.IssuedChequeID != nil {
			var chequeStatus string
			if err := tx.QueryRow(ctx, `SELECT status FROM issued_cheques WHERE id::text = $1 FOR UPDATE`, *before.IssuedChequeID).Scan(&chequeStatus); err != nil {
				return err
			}
			switch chequeStatus {
			case "cleared":
				return salaryConflict("CHEQUE_CLEARED", "the cheque has cleared: the money has left the bank, so this payment can't be cancelled")
			case "issued":
				if _, err := tx.Exec(ctx, `UPDATE issued_cheques SET status = 'cancelled', status_reason = $2 WHERE id::text = $1`,
					*before.IssuedChequeID, "salary payment "+before.Number+" cancelled: "+req.Reason); err != nil {
					return err
				}
			}
			// A cheque bounced or cancelled on the Cheques page posts nothing
			// for a salary (only bill payments are reversed there), so the
			// salary entry is reversed in full here either way.
		}
		bankID := ""
		if before.BankAccountID != nil {
			bankID = *before.BankAccountID
		}
		debit, err := salaryLedger(ctx, tx, before.Method, bankID)
		if errors.Is(err, accounting.ErrBankAccountInactive) {
			// Reversing an old payment still goes back to its account.
			var code string
			code, err = lookupBankCodeAnyStatus(ctx, tx, bankID)
			debit = accounting.JournalLine{AccountCode: code, PartyType: "bank_account", PartyID: bankID}
		}
		if err != nil {
			return err
		}
		amount, err := strconv.ParseFloat(before.Amount, 64)
		if err != nil {
			return err
		}
		debit.Debit = amount
		if _, err := accounting.PostJournalEntryOnDate(ctx, tx, derefString(before.BranchID), "salary_payment_cancel", id,
			fmt.Sprintf("Cancelled salary payment %s to %s: %s", before.Number, before.EmployeeName, req.Reason), claims.UserID,
			salaryToday(ctx, tx), []accounting.JournalLine{
				debit,
				{AccountCode: AccountSalariesWages, Credit: amount, PartyType: "employee", PartyID: before.UserID},
			}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE salary_payments SET status = 'cancelled', cancel_reason = $2, cancelled_at = now(), cancelled_by = $3::uuid
			WHERE id::text = $1`, id, req.Reason, claims.UserID); err != nil {
			return err
		}
		if resp, err = loadSalary(ctx, tx, id); err != nil {
			return err
		}
		return audit.Log(ctx, tx, audit.Entry{EntityType: "salary_payment", EntityID: id, Action: "update", PerformedBy: claims.UserID,
			Before: before, After: resp, Reason: "cancelled: " + req.Reason})
	})
	if err != nil {
		salaryRespond(w, err, "cancel the salary payment")
		return
	}
	httpx.JSON(w, http.StatusOK, resp)
}

func lookupBankCodeAnyStatus(ctx context.Context, tx pgx.Tx, bankAccountID string) (string, error) {
	var code string
	err := tx.QueryRow(ctx, `SELECT coa.code FROM bank_accounts ba JOIN chart_of_accounts coa ON coa.id = ba.ledger_account_id WHERE ba.id::text = $1`,
		bankAccountID).Scan(&code)
	return code, err
}

func validYMD(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func monthName(m, y int) string {
	if m < 1 || m > 12 {
		return fmt.Sprintf("%d/%d", m, y)
	}
	return time.Month(m).String()[:3] + " " + strconv.Itoa(y)
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
