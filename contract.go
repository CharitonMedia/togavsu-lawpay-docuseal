package lawpaydocuseal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

// signature.request.v1 (PRD 11.7): the module provides the contract for any document.
// The core forwards a consumer's call here, signed with the module's webhook secret and
// naming the consumer; the answer is always HTTP 200 with {"ok", "result"} or
// {"ok": false, "error"}.

// sigContract is the contract the module provides.
const sigContract = "signature.request.v1"

// contractSigner is one signer as the contract takes it. DeliverBy and PhoneE164 are the
// batch 3 optional fields.
type contractSigner struct {
	Role      string   `json:"role"`
	ContactID *string  `json:"contact_id"`
	UserID    *string  `json:"user_id"`
	Order     int      `json:"order"`
	DeliverBy []string `json:"deliver_by"`
	PhoneE164 string   `json:"phone_e164"`
}

// contractCreate is create's input. DocuSealTemplateID, Fields, ExpireDays and Reminders
// are the batch 3 optional fields; a consumer that sends none gets the batch 1 behavior.
type contractCreate struct {
	MatterID             string           `json:"matter_id"`
	FileID               string           `json:"file_id"`
	Title                string           `json:"title"`
	Signers              []contractSigner `json:"signers"`
	Message              *string          `json:"message"`
	NotifyClientByPortal bool             `json:"notify_client_by_portal"`
	DocuSealTemplateID   int64            `json:"docuseal_template_id"`
	Fields               []FieldInput     `json:"fields"`
	ExpireDays           *int             `json:"expire_days"`
	Reminders            *ReminderInput   `json:"reminders"`
	SignatureRequestID   string           `json:"signature_request_id"`
	Reason               string           `json:"reason"`
}

type contractAnswer struct {
	OK     bool           `json:"ok"`
	Result any            `json:"result,omitempty"`
	Error  *contractError `json:"error,omitempty"`
}

type contractError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// contractHook serves POST /contracts/signature.request.v1/{op}.
func (s *Server) contractHook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	skew := time.Duration(s.c.SkewSeconds) * second
	sender, err := modulekit.VerifyWebhookSender(s.c.WebhookSecret, r.Header, body, s.now(), skew)
	if err != nil || sender == "core" || sender != r.Header.Get("X-Togavsu-Contract-Consumer") ||
		r.Header.Get("X-Togavsu-Contract") != sigContract {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	op := r.PathValue("op")
	var env struct {
		RequestID string          `json:"request_id"`
		Input     json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &env); err != nil || strings.TrimSpace(env.RequestID) == "" {
		writeJSON(w, http.StatusOK, contractAnswer{Error: &contractError{Code: "invalid_input", Message: "Send request_id and input."}})
		return
	}
	ctx := r.Context()
	// The request id is claimed before any work, so a retry that arrives while the first
	// call is still running (the core gave up waiting) is told to try again instead of
	// sending the document a second time. A claim left by a call that never finished is
	// taken over once it is older than contractClaimStale.
	now := s.now()
	claimed, err := s.claimContractRequest(ctx, sender, op, env.RequestID, now)
	if err != nil {
		writeJSON(w, http.StatusOK, contractAnswer{Error: &contractError{Code: "unavailable", Message: "Try again."}})
		return
	}
	if !claimed {
		var stored []byte
		var at time.Time
		var linked string
		err := s.c.DB.QueryRowContext(ctx, `SELECT CASE WHEN response #>> '{result,status}' = 'sending'
			THEN jsonb_set(response, '{result,status}', '"sent"') ELSE response END,
			c.created_at, COALESCE(c.document_request_id, '') FROM contract_requests c
			WHERE c.consumer = $1 AND c.operation = $2 AND c.request_id = $3`, sender, op, env.RequestID).
			Scan(&stored, &at, &linked)
		switch {
		case err != nil:
			writeJSON(w, http.StatusOK, contractAnswer{Error: &contractError{Code: "unavailable", Message: "Try again."}})
			return
		case op == "create" && linked != "":
			if err := s.authorizeCreateReplay(ctx, r, sender, env.RequestID, linked); err != nil {
				writeJSON(w, http.StatusOK, contractAnswer{Error: contractErr(err)})
				return
			}
			if strings.TrimSpace(string(stored)) != "null" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(stored)
				return
			}
			g, err := s.requestView(ctx, linked)
			if err != nil {
				writeJSON(w, http.StatusOK, contractAnswer{Error: contractErr(err)})
				return
			}
			if g.State == "error" {
				writeJSON(w, http.StatusOK, contractAnswer{Error: &contractError{Code: "unavailable", Message: g.LastError}})
				return
			}
			if g.State == "sending" {
				writeJSON(w, http.StatusOK, contractAnswer{Error: &contractError{Code: "unavailable", Message: "This request is still being handled. Try again shortly."}})
				return
			}
			writeJSON(w, http.StatusOK, contractAnswer{OK: true, Result: contractCreated(linked)})
			return
		case strings.TrimSpace(string(stored)) != "null":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(stored)
			return
		}
		taken, err := s.c.DB.ExecContext(ctx, `UPDATE contract_requests SET created_at = $5 WHERE consumer = $1 AND operation = $2 AND request_id = $3
			AND response = 'null'::jsonb AND document_request_id IS NULL AND created_at = $4 AND created_at < $6`,
			sender, op, env.RequestID, at, now, now.Add(-contractClaimStale))
		if err != nil {
			writeJSON(w, http.StatusOK, contractAnswer{Error: &contractError{Code: "unavailable", Message: "Try again."}})
			return
		}
		if n, _ := taken.RowsAffected(); n == noRows {
			writeJSON(w, http.StatusOK, contractAnswer{Error: &contractError{Code: "unavailable", Message: "This request is still being handled. Try again shortly."}})
			return
		}
	}
	bg := context.WithoutCancel(ctx)
	release := func() {
		_, _ = s.c.DB.ExecContext(bg, `DELETE FROM contract_requests WHERE consumer = $1 AND operation = $2 AND request_id = $3
			AND response = 'null'::jsonb AND document_request_id IS NULL`,
			sender, op, env.RequestID)
	}
	var in contractCreate
	if len(env.Input) > zero {
		if err := json.Unmarshal(env.Input, &in); err != nil {
			release()
			writeJSON(w, http.StatusOK, contractAnswer{Error: &contractError{Code: "invalid_input", Message: "The input isn't valid JSON for " + op + "."}})
			return
		}
	}
	a, err := s.contractActor(ctx, r, sender, env.RequestID)
	var result any
	if err == nil {
		switch op {
		case "create":
			result, err = s.contractCreate(ctx, a, in)
		case "status":
			result, err = s.contractStatus(ctx, a, in.SignatureRequestID)
		case "void":
			result, err = s.contractVoid(ctx, a, in)
		case "resend":
			result, err = s.contractResend(ctx, a, in.SignatureRequestID)
		default:
			err = &appError{Code: "unsupported", Message: "signature.request.v1 has no operation " + op + "."}
		}
	}
	ans := contractAnswer{OK: err == nil, Result: result}
	if err != nil {
		ans = contractAnswer{Error: contractErr(err)}
	}
	raw, _ := json.Marshal(ans)
	// A refusal that may pass on a retry (unavailable) is not kept, so the retry runs.
	if ans.OK || ans.Error.Code != "unavailable" {
		_, _ = s.c.DB.ExecContext(bg, `UPDATE contract_requests SET response = $4 WHERE consumer = $1 AND operation = $2 AND request_id = $3`,
			sender, op, env.RequestID, raw)
	} else {
		release()
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func (s *Server) claimContractRequest(ctx context.Context, consumer, op, requestID string, now time.Time) (bool, error) {
	const insert = `INSERT INTO contract_requests (consumer, operation, request_id, response, created_at)
		VALUES ($1, $2, $3, 'null'::jsonb, $4) ON CONFLICT DO NOTHING`
	if op != "create" {
		res, err := s.c.DB.ExecContext(ctx, insert, consumer, op, requestID, now)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n == oneRow, err
	}

	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	claim, err := tx.ExecContext(ctx, insert, consumer, op, requestID, now)
	if err != nil {
		return false, err
	}
	inserted, err := claim.RowsAffected()
	if err != nil {
		return false, err
	}
	// An older create may have committed its document before saving a response.
	adoption, err := tx.ExecContext(ctx, `UPDATE contract_requests c SET document_request_id = d.id
		FROM (SELECT id FROM document_requests WHERE consumer_module = $1 AND consumer_request_id = $2
			ORDER BY created_at, id LIMIT 1) d
		WHERE c.consumer = $1 AND c.operation = 'create' AND c.request_id = $2 AND c.document_request_id IS NULL`, consumer, requestID)
	if err != nil {
		return false, err
	}
	adopted, err := adoption.RowsAffected()
	if err != nil {
		return false, err
	}
	return inserted == oneRow && adopted == noRows, tx.Commit()
}

func (s *Server) authorizeCreateReplay(ctx context.Context, r *http.Request, consumer, requestID, linked string) error {
	a, err := s.contractActor(ctx, r, consumer, requestID)
	if err != nil {
		return err
	}
	var matter string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT matter_id FROM document_requests WHERE id = $1`, linked).Scan(&matter); err != nil {
		return err
	}
	if err := s.authorizeContractCreate(ctx, a, matter); err != nil {
		return err
	}
	if err := s.reconcileRequestDispatch(ctx, linked, a); err != nil {
		s.c.Logf("lawpay-docuseal: recovering request %s: %v", linked, err)
	}
	return nil
}

func (s *Server) authorizeContractCreate(ctx context.Context, a actor, matter string) error {
	if a.auth.Context == "" || !a.canEdit() {
		return &appError{Code: "not_allowed", Message: "Forward the context of the staff user who sends the request."}
	}
	_, err := s.core.GetMatter(ctx, a.auth, matter)
	if coreapi.Is(err, http.StatusNotFound) || coreapi.Is(err, http.StatusForbidden) {
		return &appError{Code: "not_allowed", Message: "That matter isn't open to this user."}
	}
	return err
}

// contractActor is the consumer, acting as the viewer whose context it forwarded, or as
// itself when it forwarded none.
func (s *Server) contractActor(ctx context.Context, r *http.Request, consumer, requestID string) (actor, error) {
	a := actor{auth: coreapi.Service, consumer: consumer, requestID: requestID}
	tok := r.Header.Get(coreapi.ContextHeader)
	if tok == "" {
		return a, nil
	}
	info, err := s.core.Verify(ctx, tok)
	if err != nil {
		return a, &appError{Code: "not_allowed", Message: "The forwarded viewer context isn't valid."}
	}
	a.auth, a.userID, a.roles = coreapi.Viewer(tok), info.UserID, info.Roles
	return a, nil
}

// contractErr turns a refusal into the contract's error codes.
func contractErr(err error) *contractError {
	ae := asAppError(err)
	code := ae.Code
	switch code {
	case "not_found", "not_allowed":
	case "forbidden":
		code = "not_allowed"
	case "validation_failed", "signer_missing", "no_portal_access", "template_not_mapped", "signer_missing_phone":
		code = "invalid_input"
	case "signer_missing_email", "file_not_signable", "matter_closed", "already_completed", "invalid_input", "unsupported":
	case "needs_pro":
		code = "unsupported"
	case "not_voidable", "not_sent", "fee_agreement":
		code = "invalid_input"
	default:
		code = "unavailable"
	}
	return &contractError{Code: code, Message: ae.Message}
}

func str0(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// contractCreate sends a request for a consumer.
func (s *Server) contractCreate(ctx context.Context, a actor, in contractCreate) (any, error) {
	if err := s.authorizeContractCreate(ctx, a, in.MatterID); err != nil {
		return nil, err
	}
	send := SendInput{MatterID: in.MatterID, Title: in.Title, FileID: in.FileID, DocuSealTemplateID: in.DocuSealTemplateID,
		Fields: in.Fields, ExpireDays: in.ExpireDays, Reminders: in.Reminders, Message: str0(in.Message)}
	if in.Reminders == nil {
		// A batch 1 consumer's request had no reminders.
		send.Reminders = &ReminderInput{}
	}
	if in.FileID != "" && len(in.Fields) == zero {
		send.AsIs = true
	}
	orders := map[int]bool{}
	labels := map[string]int{}
	// notify_client_by_portal adds the portal only for a client party on this matter with
	// active portal access, the test the send applies (portalAccess); anyone else keeps
	// email alone rather than having the whole request refused.
	var partyRole map[string]string
	for i, sg := range in.Signers {
		role := strings.ToLower(strings.TrimSpace(sg.Role))
		if role != kindClient && role != kindFirm && role != kindOther {
			return nil, invalidInput("invalid_input", "A signer's role is client, firm or other.", fmt.Sprintf("signers[%d].role", i))
		}
		label := map[string]string{kindClient: "Client", kindFirm: "Firm", kindOther: "Other"}[role]
		labels[label]++
		if labels[label] > one {
			label = fmt.Sprintf("%s %d", label, labels[label])
		}
		ways := sg.DeliverBy
		if len(ways) == zero {
			ways = []string{byEmail}
			if role == kindClient && in.NotifyClientByPortal && sg.ContactID != nil {
				if partyRole == nil {
					var err error
					if partyRole, err = s.partyRoles(ctx, a.auth, in.MatterID); err != nil {
						return nil, err
					}
				}
				r := resolvedSigner{SignerInput: SignerInput{ContactID: *sg.ContactID}, kind: kindOther}
				if partyRole[r.ContactID] == kindClient {
					r.kind = kindClient
				}
				if ok, err := s.portalAccess(ctx, a.auth, r); err == nil && ok {
					ways = append(ways, byPortal)
				}
			}
		}
		order := sg.Order
		if order <= zero {
			order = one
		}
		orders[order] = true
		send.Signers = append(send.Signers, SignerInput{Role: label, ContactID: str0(sg.ContactID), UserID: str0(sg.UserID),
			DeliverBy: ways, PhoneE164: sg.PhoneE164, Order: order})
	}
	send.Order = orderInOrder
	if len(orders) <= one {
		send.Order = orderAllAtOnce
	}
	if in.DocuSealTemplateID != zero {
		// The template's roles take the signers by their signer type, in turn.
		tm, err := s.templateMapFor(ctx, "", in.DocuSealTemplateID)
		if err != nil {
			return nil, err
		}
		used := map[string]bool{}
		for i, sg := range in.Signers {
			want := strings.ToLower(strings.TrimSpace(sg.Role))
			for _, rm := range tm.RoleMap {
				if rm.SignerType == want && !used[rm.Role] {
					send.Signers[i].Role, used[rm.Role] = rm.Role, true
					break
				}
			}
		}
	}
	g, err := s.SendRequest(ctx, a, send)
	if err != nil {
		if id, ok := asAppError(err).Extra["request_id"].(string); ok {
			return contractCreated(id), nil
		}
		return nil, err
	}
	return contractCreated(g.ID), nil
}

func contractCreated(id string) map[string]any {
	return map[string]any{"signature_request_id": id, "status": "sent"}
}

// contractOwnedRequest checks ownership without reconciling a pending dispatch.
func (s *Server) contractOwnedRequest(ctx context.Context, a actor, id string) (Request, error) {
	g, found, err := s.requestByID(ctx, id)
	if err != nil {
		return g, err
	}
	if !found || g.consumer != a.consumer {
		return g, errNotFound
	}
	return g, nil
}

func (s *Server) contractRequest(ctx context.Context, a actor, id string) (Request, error) {
	g, err := s.contractOwnedRequest(ctx, a, id)
	if err == nil && a.auth.Context != "" {
		return s.GetRequest(ctx, a, id)
	}
	return g, err
}

// contractStatusOf is the contract's status: expired and errored requests read voided,
// since the contract has no other ended status.
func contractStatusOf(g Request) string {
	switch g.Status {
	case "sending", "pending":
		return "sent"
	case "expired", "error":
		return "voided"
	}
	return g.Status
}

func (s *Server) contractStatus(ctx context.Context, a actor, id string) (any, error) {
	g, err := s.contractRequest(ctx, a, id)
	if err != nil {
		return nil, err
	}
	signers := []map[string]any{}
	for _, sg := range g.Signers {
		signers = append(signers, map[string]any{"role": sg.Kind, "contact_id": nullable(sg.ContactID), "user_id": nullable(sg.UserID),
			"signed_at": sg.SignedAt})
	}
	result := map[string]any{"status": contractStatusOf(g), "signers": signers, "signed_file_id": nullable(g.ExecutedFileID)}
	if g.State == "error" && g.LastError != "" {
		result["last_error"] = g.LastError
	}
	return result, nil
}

func (s *Server) contractVoid(ctx context.Context, a actor, in contractCreate) (any, error) {
	g, err := s.contractOwnedRequest(ctx, a, in.SignatureRequestID)
	if err != nil {
		return nil, err
	}
	if a.auth.Context == "" {
		a.roles = []string{"staff"}
	}
	if _, err := s.VoidRequest(ctx, a, g.ID, in.Reason); err != nil {
		if err == errVoidBusy {
			return nil, fail(http.StatusServiceUnavailable, "request_busy", errVoidBusy.Message)
		}
		return nil, err
	}
	return map[string]any{"status": "voided"}, nil
}

func (s *Server) contractResend(ctx context.Context, a actor, id string) (any, error) {
	g, err := s.contractOwnedRequest(ctx, a, id)
	if err != nil {
		return nil, err
	}
	if a.auth.Context == "" {
		a.roles = []string{"staff"}
	}
	if _, err := s.ResendSigner(ctx, a, g.ID, ""); err != nil {
		return nil, err
	}
	return map[string]any{"status": "sent"}, nil
}

// contractEvent writes one event for the consumer that created the request into the
// outbox, once per request, event and signer, and pushes it.
func (s *Server) contractEvent(ctx context.Context, g Request, event, signer string, extra map[string]any) {
	if g.consumer == "" {
		return
	}
	data := map[string]any{"event": event, "signature_request_id": g.ID, "matter_id": g.MatterID, "file_id": nullable(g.FileID)}
	for k, v := range extra {
		data[k] = v
	}
	payload, _ := json.Marshal(data)
	id := s.id()
	body, _ := json.Marshal(map[string]any{"id": id, "consumer_id": g.consumer, "contract": sigContract,
		"occurred_at": s.now().Format(time.RFC3339Nano), "action": sigContract + "." + strings.TrimPrefix(event, "signature."),
		"payload": json.RawMessage(payload)})
	res, err := s.c.DB.ExecContext(ctx, `INSERT INTO contract_outbox (event_id, dedupe_key, request_id, body, created_at)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, id, g.ID+":"+event+":"+signer, g.ID, body, s.now())
	if err != nil {
		s.c.Logf("lawpay-docuseal: contract event %s for %s not stored: %v", event, g.ID, err)
		return
	}
	if n, _ := res.RowsAffected(); n == oneRow {
		s.pushEvent(ctx, id, body)
	}
}

func (s *Server) pushEvent(ctx context.Context, id string, body []byte) {
	err := s.core.PushContractEvent(ctx, sigContract, body)
	if err != nil {
		_, _ = s.c.DB.ExecContext(ctx, `UPDATE contract_outbox SET attempts = attempts + 1, last_error = $2 WHERE event_id = $1`,
			id, asAppError(err).Message)
		s.c.Logf("lawpay-docuseal: contract event %s not pushed: %v", id, err)
		return
	}
	_, _ = s.c.DB.ExecContext(ctx, `UPDATE contract_outbox SET attempts = attempts + 1, pushed_at = $2, last_error = '' WHERE event_id = $1`,
		id, s.now())
}

// sweepOutbox pushes the events the core hasn't taken yet, oldest first.
func (s *Server) sweepOutbox(ctx context.Context, limit int) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT event_id, body FROM contract_outbox WHERE pushed_at IS NULL AND ($1 <= 0 OR attempts < $1)
		ORDER BY created_at`, limit)
	if err != nil {
		return err
	}
	type ev struct {
		id   string
		body []byte
	}
	var evs []ev
	for rows.Next() {
		var e ev
		if err := rows.Scan(&e.id, &e.body); err != nil {
			rows.Close()
			return err
		}
		evs = append(evs, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, e := range evs {
		s.pushEvent(ctx, e.id, e.body)
	}
	return nil
}
