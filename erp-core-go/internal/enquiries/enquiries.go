// Package enquiries is the customer enquiry register (migrations/088,
// phase0_1_design.md §3.93): what a customer asked about, taken at the
// till or in the back office, and worked through
//
//	new -> reviewed -> acknowledged -> addressed
//
// (forward only; a step may be skipped and is then stamped with the later
// one; addressing needs a resolution; an addressed enquiry can be reopened
// to 'reviewed' with a reason). Every change is a customer_enquiry_events
// row, so the enquiry carries its own history.
//
// enquiries.create takes one and lists your own; enquiries.manage sees
// everyone's and moves them along. The checks are in-handler because what
// a list returns depends on which of the two the caller has.
package enquiries

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"erp-core-go/internal/audit"
	"erp-core-go/internal/authn"
	"erp-core-go/internal/db"
	"erp-core-go/internal/httpx"
	"erp-core-go/internal/locale"
)

type Handler struct {
	DB *db.DB
}

const (
	PermCreate = "enquiries.create"
	PermManage = "enquiries.manage"
)

// The workflow, in order.
var statusRank = map[string]int{"new": 0, "reviewed": 1, "acknowledged": 2, "addressed": 3}

var (
	validTypes    = set("product", "price", "availability", "order", "service", "complaint", "feedback", "other")
	validContact  = set("phone", "whatsapp", "sms", "email", "visit")
	validPriority = set("low", "normal", "high", "urgent")
	validAckVia   = set("phone", "whatsapp", "sms", "email", "in_person")
	ackViaLabel   = map[string]string{"phone": "phone", "whatsapp": "WhatsApp", "sms": "SMS", "email": "email", "in_person": "in person"}
)

func set(v ...string) map[string]bool {
	m := make(map[string]bool, len(v))
	for _, s := range v {
		m[s] = true
	}
	return m
}

// clientErr is an error the caller can fix (or a state conflict); its
// message is shown as is.
type clientErr struct {
	status int
	code   string
	msg    string
}

func (e clientErr) Error() string { return e.msg }

func invalid(format string, a ...any) error {
	return clientErr{http.StatusBadRequest, "INVALID_REQUEST", fmt.Sprintf(format, a...)}
}

func conflict(format string, a ...any) error {
	return clientErr{http.StatusConflict, "INVALID_STATE", fmt.Sprintf(format, a...)}
}

var errForbidden = clientErr{http.StatusForbidden, "FORBIDDEN", "you need the enquiries.manage permission for this"}

func respond(w http.ResponseWriter, err error, what string) {
	var c clientErr
	switch {
	case errors.As(err, &c):
		httpx.Error(w, c.status, c.code, c.msg)
	case errors.Is(err, pgx.ErrNoRows):
		httpx.Error(w, http.StatusNotFound, "NOT_FOUND", "enquiry not found")
	default:
		httpx.Error(w, http.StatusInternalServerError, "INTERNAL_ERROR", "could not "+what)
	}
}

// Enquiry is one enquiry as the API returns it.
type Enquiry struct {
	ID               string  `json:"enquiry_id"`
	Number           string  `json:"enquiry_number"`
	BranchID         *string `json:"branch_id"`
	Branch           *string `json:"branch"`
	CustomerID       *string `json:"customer_id"`
	CustomerName     string  `json:"customer_name"`
	Phone            *string `json:"phone"`
	Email            *string `json:"email"`
	Type             string  `json:"enquiry_type"`
	Subject          string  `json:"subject"`
	Details          *string `json:"details"`
	ItemText         *string `json:"item_text"`
	Quantity         *string `json:"quantity"`
	PreferredContact string  `json:"preferred_contact"`
	Priority         string  `json:"priority"`
	FollowUpOn       *string `json:"follow_up_on"`
	Source           string  `json:"source"`
	Status           string  `json:"status"`
	AssignedTo       *string `json:"assigned_to"`
	AssignedName     *string `json:"assigned_name"`
	ReviewedAt       *string `json:"reviewed_at"`
	ReviewedBy       *string `json:"reviewed_by"`
	AcknowledgedAt   *string `json:"acknowledged_at"`
	AcknowledgedBy   *string `json:"acknowledged_by"`
	AcknowledgedVia  *string `json:"acknowledged_via"`
	AddressedAt      *string `json:"addressed_at"`
	AddressedBy      *string `json:"addressed_by"`
	Resolution       *string `json:"resolution"`
	CreatedBy        *string `json:"created_by"`
	CreatedByName    *string `json:"created_by_name"`
	CreatedAt        string  `json:"created_at"`
	UpdatedAt        string  `json:"updated_at"`
	Events           []Event `json:"events,omitempty"`
}

// Event is one line of an enquiry's history.
type Event struct {
	Event      string  `json:"event"`
	FromStatus *string `json:"from_status"`
	ToStatus   *string `json:"to_status"`
	Note       *string `json:"note"`
	By         *string `json:"performed_by"`
	ByName     *string `json:"performed_by_name"`
	At         string  `json:"created_at"`
}

const enquirySelect = `
	SELECT e.id::text, e.enquiry_number, e.branch_id::text, b.name, e.customer_id::text, e.customer_name, e.phone, e.email,
	       e.enquiry_type, e.subject, e.details, e.item_text, e.quantity, e.preferred_contact, e.priority, e.follow_up_on::text,
	       e.source, e.status, e.assigned_to::text, ua.name,
	       e.reviewed_at::text, ur.name, e.acknowledged_at::text, uk.name, e.acknowledged_via,
	       e.addressed_at::text, ud.name, e.resolution, e.created_by::text, uc.name, e.created_at::text, e.updated_at::text
	FROM customer_enquiries e
	LEFT JOIN branches b ON b.id = e.branch_id
	LEFT JOIN users ua ON ua.id = e.assigned_to
	LEFT JOIN users ur ON ur.id = e.reviewed_by
	LEFT JOIN users uk ON uk.id = e.acknowledged_by
	LEFT JOIN users ud ON ud.id = e.addressed_by
	LEFT JOIN users uc ON uc.id = e.created_by`

func scan(row pgx.Row) (Enquiry, error) {
	var e Enquiry
	err := row.Scan(&e.ID, &e.Number, &e.BranchID, &e.Branch, &e.CustomerID, &e.CustomerName, &e.Phone, &e.Email,
		&e.Type, &e.Subject, &e.Details, &e.ItemText, &e.Quantity, &e.PreferredContact, &e.Priority, &e.FollowUpOn,
		&e.Source, &e.Status, &e.AssignedTo, &e.AssignedName,
		&e.ReviewedAt, &e.ReviewedBy, &e.AcknowledgedAt, &e.AcknowledgedBy, &e.AcknowledgedVia,
		&e.AddressedAt, &e.AddressedBy, &e.Resolution, &e.CreatedBy, &e.CreatedByName, &e.CreatedAt, &e.UpdatedAt)
	return e, err
}

func load(ctx context.Context, tx pgx.Tx, id string, withEvents bool) (Enquiry, error) {
	e, err := scan(tx.QueryRow(ctx, enquirySelect+` WHERE e.id::text = $1`, id))
	if err != nil || !withEvents {
		return e, err
	}
	rows, err := tx.Query(ctx, `
		SELECT ev.event, ev.from_status, ev.to_status, ev.note, ev.performed_by::text, u.name, ev.created_at::text
		FROM customer_enquiry_events ev LEFT JOIN users u ON u.id = ev.performed_by
		WHERE ev.enquiry_id::text = $1 ORDER BY ev.created_at, ev.id`, id)
	if err != nil {
		return e, err
	}
	defer rows.Close()
	e.Events = []Event{}
	for rows.Next() {
		var v Event
		if err := rows.Scan(&v.Event, &v.FromStatus, &v.ToStatus, &v.Note, &v.By, &v.ByName, &v.At); err != nil {
			return e, err
		}
		e.Events = append(e.Events, v)
	}
	return e, rows.Err()
}

// access resolves the caller's two enquiry permissions.
func access(ctx context.Context, tx pgx.Tx, userID string) (canCreate, canManage bool, err error) {
	codes, err := authn.FetchPermissions(ctx, tx, userID)
	if err != nil {
		return false, false, err
	}
	canManage = authn.HasPermission(codes, PermManage)
	return canManage || authn.HasPermission(codes, PermCreate), canManage, nil
}

// visible loads an enquiry the caller may see: any with enquiries.manage,
// otherwise only one they took.
func visible(ctx context.Context, tx pgx.Tx, id, userID string, manage bool, withEvents bool) (Enquiry, error) {
	e, err := load(ctx, tx, id, withEvents)
	if err != nil {
		return e, err
	}
	if !manage && (e.CreatedBy == nil || *e.CreatedBy != userID) {
		return Enquiry{}, pgx.ErrNoRows
	}
	return e, nil
}

func addEvent(ctx context.Context, tx pgx.Tx, enquiryID, event, from, to, note, userID string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO customer_enquiry_events (merchant_id, enquiry_id, event, from_status, to_status, note, performed_by)
		VALUES (current_setting('app.tenant_id')::uuid, $1::uuid, $2, NULLIF($3, ''), NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, '')::uuid)`,
		enquiryID, event, from, to, note, userID)
	return err
}

func today(ctx context.Context, tx pgx.Tx) string {
	return time.Now().In(locale.Location(ctx, tx)).Format("2006-01-02")
}

type createRequest struct {
	CustomerID       string `json:"customer_id"`
	CustomerName     string `json:"customer_name"`
	Phone            string `json:"phone"`
	Email            string `json:"email"`
	Type             string `json:"enquiry_type"`
	Subject          string `json:"subject"`
	Details          string `json:"details"`
	ItemText         string `json:"item_text"`
	Quantity         string `json:"quantity"`
	PreferredContact string `json:"preferred_contact"`
	Priority         string `json:"priority"`
	FollowUpOn       string `json:"follow_up_on"`
	BranchID         string `json:"branch_id"`
	POSTerminalID    string `json:"pos_terminal_id"`
	Source           string `json:"source"`
	IdempotencyKey   string `json:"idempotency_key"`
}

func (req *createRequest) normalize() {
	for _, p := range []*string{&req.CustomerID, &req.CustomerName, &req.Phone, &req.Email, &req.Type, &req.Subject, &req.Details,
		&req.ItemText, &req.Quantity, &req.PreferredContact, &req.Priority, &req.FollowUpOn, &req.BranchID, &req.POSTerminalID,
		&req.Source, &req.IdempotencyKey} {
		*p = strings.TrimSpace(*p)
	}
	if req.Type == "" {
		req.Type = "product"
	}
	if req.PreferredContact == "" {
		req.PreferredContact = "phone"
	}
	if req.Priority == "" {
		req.Priority = "normal"
	}
	if req.Source == "" {
		req.Source = "web_admin"
		if req.POSTerminalID != "" {
			req.Source = "pos"
		}
	}
}

func (req *createRequest) check() error {
	switch {
	case !validTypes[req.Type]:
		return invalid("enquiry_type must be product, price, availability, order, service, complaint, feedback or other")
	case !validContact[req.PreferredContact]:
		return invalid("preferred_contact must be phone, whatsapp, sms, email or visit")
	case !validPriority[req.Priority]:
		return invalid("priority must be low, normal, high or urgent")
	case req.Source != "pos" && req.Source != "web_admin":
		return invalid("source must be pos or web_admin")
	case req.Subject == "":
		return invalid("say what the customer asked about (subject)")
	case len(req.Subject) > 200:
		return invalid("the subject is at most 200 characters")
	case len(req.Details) > 4000:
		return invalid("the details are at most 4000 characters")
	case len(req.CustomerName) > 120 || len(req.Phone) > 30 || len(req.Email) > 160 || len(req.ItemText) > 200 || len(req.Quantity) > 60:
		return invalid("a field is too long")
	case len(req.IdempotencyKey) > 100:
		return invalid("idempotency_key is at most 100 characters")
	}
	if req.Email != "" {
		if _, err := mail.ParseAddress(req.Email); err != nil {
			return invalid("the email address isn't valid")
		}
	}
	if req.FollowUpOn != "" {
		if _, err := time.Parse("2006-01-02", req.FollowUpOn); err != nil {
			return invalid("follow_up_on must be YYYY-MM-DD")
		}
	}
	return nil
}

// Create: POST /customer-enquiries — enquiries.create (or manage). The
// customer is one on file (customer_id; their name, phone and email fill
// in what isn't typed) or a name with a phone or email to answer them on.
// A retry with the same idempotency_key returns the first enquiry.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	req.normalize()
	if err := req.check(); err != nil {
		respond(w, err, "save the enquiry")
		return
	}
	status := http.StatusCreated
	var resp Enquiry
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		canCreate, _, err := access(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if !canCreate {
			return clientErr{http.StatusForbidden, "FORBIDDEN", "you need the enquiries.create permission to take an enquiry"}
		}
		if req.IdempotencyKey != "" {
			var id string
			err := tx.QueryRow(ctx, `SELECT id::text FROM customer_enquiries WHERE idempotency_key = $1`, req.IdempotencyKey).Scan(&id)
			if err == nil {
				status = http.StatusOK
				resp, err = load(ctx, tx, id, true)
				return err
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if req.CustomerID != "" {
			var name, phone, email *string
			if err := tx.QueryRow(ctx, `SELECT name, phone, email FROM customers WHERE id::text = $1`, req.CustomerID).
				Scan(&name, &phone, &email); errors.Is(err, pgx.ErrNoRows) {
				return invalid("customer not found")
			} else if err != nil {
				return err
			}
			if req.CustomerName == "" && name != nil {
				req.CustomerName = strings.TrimSpace(*name)
			}
			if req.Phone == "" && phone != nil {
				req.Phone = strings.TrimSpace(*phone)
			}
			if req.Email == "" && email != nil {
				req.Email = strings.TrimSpace(*email)
			}
		}
		if req.CustomerName == "" {
			return invalid("enter the customer's name, or choose a customer")
		}
		if req.Phone == "" && req.Email == "" {
			return invalid("enter a phone number or an email, so the customer can be answered")
		}
		if req.BranchID == "" && req.POSTerminalID != "" {
			if err := tx.QueryRow(ctx, `SELECT branch_id::text FROM pos_terminals WHERE id::text = $1`, req.POSTerminalID).Scan(&req.BranchID); errors.Is(err, pgx.ErrNoRows) {
				return invalid("pos_terminal_id is not a till of this business")
			} else if err != nil {
				return err
			}
		}
		if req.BranchID == "" {
			req.BranchID = claims.BranchID
		}
		if req.BranchID == "" {
			var b *string
			if err := tx.QueryRow(ctx, `SELECT branch_id::text FROM users WHERE id::text = $1`, claims.UserID).Scan(&b); err != nil {
				return err
			}
			if b != nil {
				req.BranchID = *b
			}
		}
		if req.BranchID != "" {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM branches WHERE id::text = $1`, req.BranchID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return invalid("branch not found")
			}
		}
		// One number sequence per merchant; the lock keeps two enquiries
		// taken at the same moment from drawing the same number.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('customer_enquiries:' || current_setting('app.tenant_id')))`); err != nil {
			return err
		}
		year := today(ctx, tx)[:4]
		var seq int
		if err := tx.QueryRow(ctx, `SELECT count(*) + 1 FROM customer_enquiries WHERE enquiry_number LIKE $1`, "ENQ-"+year+"-%").Scan(&seq); err != nil {
			return err
		}
		number := fmt.Sprintf("ENQ-%s-%05d", year, seq)
		var id string
		if err := tx.QueryRow(ctx, `
			INSERT INTO customer_enquiries (merchant_id, enquiry_number, branch_id, customer_id, customer_name, phone, email, enquiry_type,
			                                subject, details, item_text, quantity, preferred_contact, priority, follow_up_on, source,
			                                pos_terminal_id, idempotency_key, created_by)
			VALUES (current_setting('app.tenant_id')::uuid, $1, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, $4, NULLIF($5, ''), NULLIF($6, ''), $7,
			        $8, NULLIF($9, ''), NULLIF($10, ''), NULLIF($11, ''), $12, $13, NULLIF($14, '')::date, $15,
			        NULLIF($16, '')::uuid, NULLIF($17, ''), $18::uuid)
			RETURNING id::text`,
			number, req.BranchID, req.CustomerID, req.CustomerName, req.Phone, req.Email, req.Type,
			req.Subject, req.Details, req.ItemText, req.Quantity, req.PreferredContact, req.Priority, req.FollowUpOn, req.Source,
			req.POSTerminalID, req.IdempotencyKey, claims.UserID).Scan(&id); err != nil {
			return err
		}
		if err := addEvent(ctx, tx, id, "created", "", "new", "", claims.UserID); err != nil {
			return err
		}
		if resp, err = load(ctx, tx, id, true); err != nil {
			return err
		}
		return audit.Log(ctx, tx, audit.Entry{EntityType: "customer_enquiry", EntityID: id, Action: "create", PerformedBy: claims.UserID, After: resp})
	})
	if err != nil {
		respond(w, err, "save the enquiry")
		return
	}
	httpx.JSON(w, status, resp)
}

// List: GET /customer-enquiries?status=&type=&priority=&branch_id=&q=&assigned=me&mine=1&overdue=1&limit=&offset=
// — with enquiries.manage, everyone's (mine=1 narrows to your own);
// otherwise only the ones you took. counts are per status over the same
// filters except status, for the tabs.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	if offset < 0 {
		offset = 0
	}
	status := q.Get("status")
	open := status == "open"
	if open {
		status = ""
	}
	if _, known := statusRank[status]; status != "" && !known {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "status must be new, reviewed, acknowledged, addressed or open")
		return
	}

	list := []Enquiry{}
	counts := map[string]int{"new": 0, "reviewed": 0, "acknowledged": 0, "addressed": 0}
	total := 0
	var manage bool
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		canCreate, canManage, err := access(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if !canCreate {
			return clientErr{http.StatusForbidden, "FORBIDDEN", "you need the enquiries.create or enquiries.manage permission"}
		}
		manage = canManage
		mineOnly := !canManage || q.Get("mine") == "1"
		assignedMe := q.Get("assigned") == "me"
		where := `
			WHERE ($1 = false OR e.created_by::text = $2)
			  AND ($3 = false OR e.assigned_to::text = $2)
			  AND ($4 = '' OR e.enquiry_type = $4)
			  AND ($5 = '' OR e.priority = $5)
			  AND ($6 = '' OR e.branch_id::text = $6)
			  AND ($7 = '' OR e.enquiry_number ILIKE '%' || $7 || '%' OR e.customer_name ILIKE '%' || $7 || '%'
			       OR e.phone ILIKE '%' || $7 || '%' OR e.subject ILIKE '%' || $7 || '%' OR e.item_text ILIKE '%' || $7 || '%')
			  AND ($8 = false OR (e.status <> 'addressed' AND e.follow_up_on < $9::date))`
		args := []any{mineOnly, claims.UserID, assignedMe, q.Get("type"), q.Get("priority"), q.Get("branch_id"),
			strings.TrimSpace(q.Get("q")), q.Get("overdue") == "1", today(ctx, tx)}

		rows, err := tx.Query(ctx, `SELECT e.status, count(*) FROM customer_enquiries e`+where+` GROUP BY e.status`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var s string
			var n int
			if err := rows.Scan(&s, &n); err != nil {
				rows.Close()
				return err
			}
			counts[s] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		where += ` AND ($10 = '' OR e.status = $10) AND ($11 = false OR e.status <> 'addressed')`
		args = append(args, status, open)
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM customer_enquiries e`+where, args...).Scan(&total); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, enquirySelect+where+`
			ORDER BY CASE e.status WHEN 'new' THEN 0 WHEN 'reviewed' THEN 1 WHEN 'acknowledged' THEN 2 ELSE 3 END,
			         CASE e.priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'normal' THEN 2 ELSE 3 END,
			         e.created_at DESC
			LIMIT `+strconv.Itoa(limit)+` OFFSET `+strconv.Itoa(offset), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scan(rows)
			if err != nil {
				return err
			}
			list = append(list, e)
		}
		return rows.Err()
	})
	if err != nil {
		respond(w, err, "list the enquiries")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"enquiries": list, "counts": counts, "total": total, "can_manage": manage})
}

// Get: GET /customer-enquiries/{id} — with its history.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	var resp Enquiry
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		canCreate, canManage, err := access(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if !canCreate {
			return pgx.ErrNoRows
		}
		resp, err = visible(ctx, tx, chi.URLParam(r, "id"), claims.UserID, canManage, true)
		return err
	})
	if err != nil {
		respond(w, err, "load the enquiry")
		return
	}
	httpx.JSON(w, http.StatusOK, resp)
}

type statusRequest struct {
	Status          string `json:"status"`
	Note            string `json:"note"`
	AcknowledgedVia string `json:"acknowledged_via"`
	Resolution      string `json:"resolution"`
}

// SetStatus: POST /customer-enquiries/{id}/status — enquiries.manage.
// Moves the enquiry forward to reviewed, acknowledged (how the customer
// was told: acknowledged_via) or addressed (resolution required). A step
// skipped is stamped with this one: addressing an enquiry means it was
// reviewed. Backwards is only through reopen.
func (h *Handler) SetStatus(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	var req statusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	req.Status = strings.TrimSpace(req.Status)
	req.Note = strings.TrimSpace(req.Note)
	req.AcknowledgedVia = strings.TrimSpace(req.AcknowledgedVia)
	req.Resolution = strings.TrimSpace(req.Resolution)
	target, known := statusRank[req.Status]
	switch {
	case !known || req.Status == "new":
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "status must be reviewed, acknowledged or addressed")
		return
	case req.AcknowledgedVia != "" && !validAckVia[req.AcknowledgedVia]:
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "acknowledged_via must be phone, whatsapp, sms, email or in_person")
		return
	case req.Status == "addressed" && req.Resolution == "":
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "say how the enquiry was addressed (resolution)")
		return
	case len(req.Note) > 2000 || len(req.Resolution) > 4000:
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "the note is at most 2000 characters and the resolution 4000")
		return
	}
	var resp Enquiry
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		_, canManage, err := access(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if !canManage {
			return errForbidden
		}
		var current string
		if err := tx.QueryRow(ctx, `SELECT status FROM customer_enquiries WHERE id::text = $1 FOR UPDATE`, chi.URLParam(r, "id")).Scan(&current); err != nil {
			return err
		}
		if statusRank[current] >= target {
			return conflict("the enquiry is already %s", current)
		}
		before, err := load(ctx, tx, chi.URLParam(r, "id"), false)
		if err != nil {
			return err
		}
		// Stamp the target and every step skipped on the way to it.
		if _, err := tx.Exec(ctx, `
			UPDATE customer_enquiries SET
			    status = $2,
			    reviewed_at = CASE WHEN reviewed_at IS NULL AND $3 >= 1 THEN now() ELSE reviewed_at END,
			    reviewed_by = CASE WHEN reviewed_at IS NULL AND $3 >= 1 THEN $4::uuid ELSE reviewed_by END,
			    acknowledged_at = CASE WHEN acknowledged_at IS NULL AND $3 >= 2 THEN now() ELSE acknowledged_at END,
			    acknowledged_by = CASE WHEN acknowledged_at IS NULL AND $3 >= 2 THEN $4::uuid ELSE acknowledged_by END,
			    acknowledged_via = CASE WHEN $3 >= 2 AND $5 <> '' THEN $5 ELSE acknowledged_via END,
			    addressed_at = CASE WHEN $3 = 3 THEN now() ELSE addressed_at END,
			    addressed_by = CASE WHEN $3 = 3 THEN $4::uuid ELSE addressed_by END,
			    resolution = CASE WHEN $3 = 3 THEN $6 ELSE resolution END,
			    updated_at = now()
			WHERE id::text = $1`,
			chi.URLParam(r, "id"), req.Status, target, claims.UserID, req.AcknowledgedVia, req.Resolution); err != nil {
			return err
		}
		note := req.Note
		if req.Status == "addressed" {
			note = strings.TrimSpace(req.Resolution + "\n" + req.Note)
		} else if req.AcknowledgedVia != "" {
			note = strings.TrimSpace("Customer told by " + ackViaLabel[req.AcknowledgedVia] + ". " + req.Note)
		}
		if err := addEvent(ctx, tx, before.ID, req.Status, current, req.Status, note, claims.UserID); err != nil {
			return err
		}
		if resp, err = load(ctx, tx, before.ID, true); err != nil {
			return err
		}
		return audit.Log(ctx, tx, audit.Entry{EntityType: "customer_enquiry", EntityID: before.ID, Action: "update", PerformedBy: claims.UserID,
			Before: before, After: resp, Reason: "status " + current + " -> " + req.Status})
	})
	if err != nil {
		respond(w, err, "update the enquiry")
		return
	}
	httpx.JSON(w, http.StatusOK, resp)
}

// Reopen: POST /customer-enquiries/{id}/reopen {reason} — enquiries.manage.
// An addressed (or acknowledged) enquiry goes back to 'reviewed': it has to
// be acknowledged and addressed again. The old resolution stays in the
// history.
func (h *Handler) Reopen(w http.ResponseWriter, r *http.Request) {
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
	if req.Reason == "" || len(req.Reason) > 2000 {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "give the reason for reopening (up to 2000 characters)")
		return
	}
	var resp Enquiry
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		_, canManage, err := access(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if !canManage {
			return errForbidden
		}
		id := chi.URLParam(r, "id")
		var current string
		if err := tx.QueryRow(ctx, `SELECT status FROM customer_enquiries WHERE id::text = $1 FOR UPDATE`, id).Scan(&current); err != nil {
			return err
		}
		if current != "addressed" && current != "acknowledged" {
			return conflict("only an acknowledged or addressed enquiry can be reopened (it is %s)", current)
		}
		before, err := load(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE customer_enquiries SET status = 'reviewed', acknowledged_at = NULL, acknowledged_by = NULL, acknowledged_via = NULL,
			       addressed_at = NULL, addressed_by = NULL, resolution = NULL, updated_at = now()
			WHERE id::text = $1`, id); err != nil {
			return err
		}
		if err := addEvent(ctx, tx, id, "reopened", current, "reviewed", req.Reason, claims.UserID); err != nil {
			return err
		}
		if resp, err = load(ctx, tx, id, true); err != nil {
			return err
		}
		return audit.Log(ctx, tx, audit.Entry{EntityType: "customer_enquiry", EntityID: id, Action: "update", PerformedBy: claims.UserID,
			Before: before, After: resp, Reason: "reopened: " + req.Reason})
	})
	if err != nil {
		respond(w, err, "reopen the enquiry")
		return
	}
	httpx.JSON(w, http.StatusOK, resp)
}

// AddNote: POST /customer-enquiries/{id}/notes {note} — whoever took it,
// or enquiries.manage. A note doesn't change the status.
func (h *Handler) AddNote(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	var req struct {
		Note string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	req.Note = strings.TrimSpace(req.Note)
	if req.Note == "" || len(req.Note) > 2000 {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "the note is 1 to 2000 characters")
		return
	}
	var resp Enquiry
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		canCreate, canManage, err := access(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if !canCreate {
			return pgx.ErrNoRows
		}
		e, err := visible(ctx, tx, chi.URLParam(r, "id"), claims.UserID, canManage, false)
		if err != nil {
			return err
		}
		if err := addEvent(ctx, tx, e.ID, "note", "", "", req.Note, claims.UserID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE customer_enquiries SET updated_at = now() WHERE id::text = $1`, e.ID); err != nil {
			return err
		}
		resp, err = load(ctx, tx, e.ID, true)
		return err
	})
	if err != nil {
		respond(w, err, "add the note")
		return
	}
	httpx.JSON(w, http.StatusOK, resp)
}

type updateRequest struct {
	AssignedTo *string `json:"assigned_to"` // "" unassigns
	Priority   *string `json:"priority"`
	FollowUpOn *string `json:"follow_up_on"` // "" clears
}

// Update: PATCH /customer-enquiries/{id} — enquiries.manage: who follows it
// up, its priority and follow-up date.
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	claims, ok := authn.FromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "MISSING_TOKEN", "authentication required")
		return
	}
	var req updateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "could not parse request body")
		return
	}
	if req.Priority != nil && !validPriority[*req.Priority] {
		httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "priority must be low, normal, high or urgent")
		return
	}
	if req.FollowUpOn != nil && *req.FollowUpOn != "" {
		if _, err := time.Parse("2006-01-02", *req.FollowUpOn); err != nil {
			httpx.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "follow_up_on must be YYYY-MM-DD")
			return
		}
	}
	var resp Enquiry
	err := h.DB.WithTenant(r.Context(), claims.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		_, canManage, err := access(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if !canManage {
			return errForbidden
		}
		id := chi.URLParam(r, "id")
		before, err := load(ctx, tx, id, false)
		if err != nil {
			return err
		}
		var changes []string
		if req.AssignedTo != nil {
			a := strings.TrimSpace(*req.AssignedTo)
			if a != "" {
				var name, status string
				if err := tx.QueryRow(ctx, `SELECT name, status FROM users WHERE id::text = $1`, a).Scan(&name, &status); errors.Is(err, pgx.ErrNoRows) {
					return invalid("the user to assign isn't found")
				} else if err != nil {
					return err
				}
				if status != "active" {
					return invalid("%s is not an active user", name)
				}
				changes = append(changes, "assigned to "+name)
			} else {
				changes = append(changes, "unassigned")
			}
			if _, err := tx.Exec(ctx, `UPDATE customer_enquiries SET assigned_to = NULLIF($2, '')::uuid WHERE id::text = $1`, id, a); err != nil {
				return err
			}
		}
		if req.Priority != nil {
			changes = append(changes, "priority "+*req.Priority)
			if _, err := tx.Exec(ctx, `UPDATE customer_enquiries SET priority = $2 WHERE id::text = $1`, id, *req.Priority); err != nil {
				return err
			}
		}
		if req.FollowUpOn != nil {
			if *req.FollowUpOn == "" {
				changes = append(changes, "follow-up cleared")
			} else {
				changes = append(changes, "follow up on "+*req.FollowUpOn)
			}
			if _, err := tx.Exec(ctx, `UPDATE customer_enquiries SET follow_up_on = NULLIF($2, '')::date WHERE id::text = $1`, id, *req.FollowUpOn); err != nil {
				return err
			}
		}
		if len(changes) == 0 {
			return invalid("nothing to change")
		}
		if _, err := tx.Exec(ctx, `UPDATE customer_enquiries SET updated_at = now() WHERE id::text = $1`, id); err != nil {
			return err
		}
		note := strings.Join(changes, "; ")
		if err := addEvent(ctx, tx, id, "updated", "", "", note, claims.UserID); err != nil {
			return err
		}
		if resp, err = load(ctx, tx, id, true); err != nil {
			return err
		}
		return audit.Log(ctx, tx, audit.Entry{EntityType: "customer_enquiry", EntityID: id, Action: "update", PerformedBy: claims.UserID,
			Before: before, After: resp, Reason: note})
	})
	if err != nil {
		respond(w, err, "update the enquiry")
		return
	}
	httpx.JSON(w, http.StatusOK, resp)
}
