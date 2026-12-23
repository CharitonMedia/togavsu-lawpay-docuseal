package lawpaydocuseal

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

// Clock is the module's time source; tests drive it.
type Clock interface{ Now() time.Time }

// IDs makes record ids; tests may make them predictable.
type IDs interface{ New() string }

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// uuid7 is a time-ordered random id (UUID version 7).
type uuid7 struct{ clock Clock }

func (u uuid7) New() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	ms := uint64(u.clock.Now().UnixMilli())
	var t [8]byte
	binary.BigEndian.PutUint64(t[:], ms)
	copy(b[:uuidTimeBytes], t[uuidTimeSkip:])
	b[uuidVersionAt] = b[uuidVersionAt]&0x0f | 0x70
	b[uuidVariantAt] = b[uuidVariantAt]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:uuidGroupOne] + "-" + h[uuidGroupOne:uuidGroupTwo] + "-" + h[uuidGroupTwo:uuidGroupThree] + "-" +
		h[uuidGroupThree:uuidGroupFour] + "-" + h[uuidGroupFour:]
}

// Config is what the container gets: the core's address, its secrets, its own database
// login, and (in tests) the fake DocuSeal adapter, clock and ids. A nil DocuSeal means
// the live adapter, built from the module settings at the moment of each call.
type Config struct {
	Core          string
	Token         string
	WebhookSecret string
	DB            *sql.DB
	// RequestLockConnector opens advisory-lock sessions outside DB. A nil connector
	// uses the configuration of DB's pgx connections.
	RequestLockConnector driver.Connector
	HTTP                 *http.Client
	DocuSeal             adapters.DocuSeal
	Clock                Clock
	IDs                  IDs
	// SkewSeconds is how far a core webhook timestamp may be from the module's clock.
	SkewSeconds int
	// Logf receives operational log lines; nil logs to the standard logger. No line carries
	// a secret or a client detail.
	Logf func(format string, args ...any)
}

// Server is the module's HTTP server and background worker.
type Server struct {
	c     Config
	core  *coreapi.Client
	pages pageCache

	requestOwnerMu        sync.Mutex
	requestOwner          *requestClaimOwner
	requestLockMu         sync.Mutex
	requestLockDB         *sql.DB
	requestAttempts       sync.Map // Attempt ID to bool. True means a release is pending.
	requestWrites         sync.WaitGroup
	requestRecoveryCancel context.CancelFunc
	requestRecoveryDone   chan struct{}

	// test hooks for fault injection; nil in production.
	failStoreIDs func() error
	failFileSent func() error
	duringVoid   func()
}

// New returns the server.
func New(c Config) *Server {
	if c.HTTP == nil {
		c.HTTP = http.DefaultClient
	}
	if c.Clock == nil {
		c.Clock = wallClock{}
	}
	if c.IDs == nil {
		c.IDs = uuid7{clock: c.Clock}
	}
	if c.Logf == nil {
		c.Logf = log.Printf
	}
	return &Server{c: c, core: &coreapi.Client{Base: c.Core, Token: c.Token, Module: ID, HTTP: c.HTTP}}
}

func (s *Server) now() time.Time { return s.c.Clock.Now().UTC() }

func (s *Server) id() string { return s.c.IDs.New() }

// Handler serves pages, the agent API, core events and the DocuSeal webhook.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	m.HandleFunc("POST /events", s.events)
	m.HandleFunc("POST /hooks/docuseal", s.docusealHook)
	m.HandleFunc("GET /hooks/docuseal", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, map[string]bool{"ok": true}) })
	s.pageRoutes(m)
	s.apiRoutes(m)
	s.requestRoutes(m)
	s.screenRoutes(m)
	s.layoutRoutes(m)
	s.screenLayoutRoutes(m)
	return m
}

// ---- settings ----

// Settings are the module settings as the module's own token reads them.
type Settings struct {
	DocuSealBase, DocuSealKey, DocuSealHookToken string
	TemplateID                                   int64
	SignerName, SignerEmail                      string
	ExpireDays, RetryLimit, SweepMinutes         int

	// Signing any document (PRD 11.9).
	Edition                        string
	DocExpireDays                  int
	ReminderEvery, ReminderMax     int
	EmailSubject, EmailBody, Order string
}

func atoi(v string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(v))
	return n
}

func atoi64(v string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	return n
}

func parseSettings(m map[string]string) Settings {
	return Settings{
		DocuSealBase: m["docuseal_base_url"], DocuSealKey: m["docuseal_api_key"], DocuSealHookToken: m["docuseal_webhook_token"],
		TemplateID: atoi64(m["docuseal_template_id"]), SignerName: m["firm_signer_name"], SignerEmail: m["firm_signer_email"],
		ExpireDays: atoi(m["signing_expire_days"]), RetryLimit: atoi(m["retry_limit"]), SweepMinutes: atoi(m["reconcile_interval_minutes"]),
		Edition: orDefault(m, "docuseal_edition"), DocExpireDays: atoi(orDefault(m, "expire_days")),
		ReminderEvery: atoi(orDefault(m, "reminder_every_days")), ReminderMax: atoi(orDefault(m, "reminder_max")),
		EmailSubject: orDefault(m, "email_subject"), EmailBody: orDefault(m, "email_body"), Order: orDefault(m, "default_order"),
	}
}

// orDefault is the setting's value, or its manifest default when the core has none.
func orDefault(m map[string]string, key string) string {
	if v, ok := m[key]; ok && strings.TrimSpace(v) != "" {
		return v
	}
	return settingDefault(key)
}

// DocumentsReady reports whether DocuSeal is set up for sending any document: its
// address, API key and webhook token. The fee agreement settings aren't needed.
func (st Settings) DocumentsReady() bool {
	return st.DocuSealBase != "" && st.DocuSealKey != "" && st.DocuSealHookToken != ""
}

// Pro reports whether the firm's DocuSeal sends uploaded files (docuseal_edition pro).
func (st Settings) Pro() bool { return st.Edition == "pro" }

// DocuSealReady reports whether every DocuSeal setting is set.
func (st Settings) DocuSealReady() bool {
	return st.DocuSealBase != "" && st.DocuSealKey != "" && st.DocuSealHookToken != "" && st.TemplateID > zero &&
		st.SignerName != "" && st.SignerEmail != ""
}

// String never prints a secret.
func (st Settings) String() string {
	red := func(v string) string {
		if v == "" {
			return "unset"
		}
		return "redacted"
	}
	return fmt.Sprintf("docuseal_api_key=%s docuseal_webhook_token=%s docuseal_base_url=%q", red(st.DocuSealKey), red(st.DocuSealHookToken), st.DocuSealBase)
}

// GoString keeps %#v from printing secrets too.
func (st Settings) GoString() string { return st.String() }

// settings reads the module settings.
func (s *Server) settings(ctx context.Context) (Settings, error) {
	m, err := s.core.Settings(ctx)
	if err != nil {
		return Settings{}, err
	}
	return parseSettings(m), nil
}

func (s *Server) docuseal(st Settings) adapters.DocuSeal {
	if s.c.DocuSeal != nil {
		return s.c.DocuSeal
	}
	d := adapters.NewDocuSealHTTP(st.DocuSealBase, st.DocuSealKey, s.c.HTTP)
	d.Logf = s.c.Logf
	return d
}

// ---- errors and responses ----

var errNoRows = sql.ErrNoRows

// maxBody bounds a request body the module reads; the core's inbound limit
// (modules.inbound_webhook_max_bytes) is lower, so this only guards a direct caller.
const maxBody = 1 << 20

// scanner is a row or rows a record is scanned from.
type scanner interface{ Scan(dest ...any) error }

// appError is a refusal the payer or staff user sees.
type appError struct {
	Status     int
	Code       string
	Message    string
	Fields     []string
	Extra      map[string]any
	RetryAfter string
}

func (e *appError) Error() string { return e.Code + ": " + e.Message }

func fail(status int, code, msg string) *appError {
	return &appError{Status: status, Code: code, Message: msg}
}

var (
	errNotFound   = fail(http.StatusNotFound, "not_found", "Not found.")
	errForbidden  = fail(http.StatusForbidden, "forbidden", "You can't do that.")
	errNoDocuSeal = &appError{Status: http.StatusConflict, Code: "not_configured", Message: "DocuSeal isn't set up.", Extra: map[string]any{"settings_link": settingsLink}}
)

// settingsLink is the core's module settings page.
const settingsLink = "/admin?tab=modules"

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// asAppError turns any error into what a caller sees: an appError as is, a core refusal
// with its status and code, and anything else as a 502 with no internal detail.
func asAppError(err error) *appError {
	var ae *appError
	if errors.As(err, &ae) {
		return ae
	}
	var ce *coreapi.Error
	if errors.As(err, &ce) {
		code := ce.Code
		if ce.ErrorCode != "" {
			code = ce.ErrorCode
		}
		return &appError{Status: ce.Status, Code: code, Message: ce.Message}
	}
	return fail(http.StatusBadGateway, "upstream_failed", "Something went wrong. Try again.")
}

func (s *Server) writeErr(w http.ResponseWriter, err error) {
	ae := asAppError(err)
	if ae.Status >= http.StatusInternalServerError {
		s.c.Logf("lawpay-docuseal: %v", err)
	}
	body := map[string]any{"code": ae.Code, "message": ae.Message}
	if len(ae.Fields) > 0 {
		body["fields"] = ae.Fields
	}
	for k, v := range ae.Extra {
		body[k] = v
	}
	if ae.RetryAfter != "" {
		w.Header().Set("Retry-After", ae.RetryAfter)
	}
	writeJSON(w, ae.Status, body)
}

// ---- viewers ----

func contextToken(r *http.Request) string {
	if t := r.Header.Get(coreapi.ContextHeader); t != "" {
		return t
	}
	if t := r.URL.Query().Get("context"); t != "" {
		return t
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return r.PostFormValue("context")
	}
	return ""
}

// viewer is a verified frame viewer and the token to forward.
type viewer struct {
	coreapi.ViewerInfo
	Token string
}

func (v viewer) auth() coreapi.Auth { return coreapi.Viewer(v.Token) }

// staff reports whether the viewer holds a firm role.
func (v viewer) staff() bool { return v.Has("admin", "attorney", "staff", "accountant") }

// canEdit is who may draft, send, resend and void a fee agreement.
func (v viewer) canEdit() bool { return v.firm() }

// firm reports whether the viewer is an attorney, a staff member or an admin. They all
// get the same work tools; only the module's setup stays with admins.
func (v viewer) firm() bool { return v.Has("admin", "attorney", "staff") }

func (s *Server) viewer(r *http.Request) (viewer, error) {
	return s.viewerFor(r, contextToken(r))
}

// viewerFor checks one context token with the core and answers the person it names.
func (s *Server) viewerFor(r *http.Request, tok string) (viewer, error) {
	if tok == "" {
		return viewer{}, fail(http.StatusUnauthorized, "unauthenticated", "Open this page from Togavsu.")
	}
	info, err := s.core.Verify(r.Context(), tok)
	if err != nil {
		if coreapi.Is(err, http.StatusUnauthorized) || coreapi.Is(err, http.StatusForbidden) || coreapi.Is(err, http.StatusNotFound) {
			return viewer{}, fail(http.StatusUnauthorized, "unauthenticated", "Open this page from Togavsu.")
		}
		// Only the core's refusal of the token means the person must open the page again.
		// A core that can't be reached, or fails, answers the module's core-unavailable
		// error so the caller retries.
		if coreapi.Is(err, http.StatusTooManyRequests) {
			return viewer{}, err
		}
		s.c.Logf("lawpay-docuseal: check the context token: %v", err)
		return viewer{}, errNoCore
	}
	if info.Client() && info.ContactID == "" {
		// The core's verify answer names no contact, so a client's comes from getMeContact.
		// A client user with no linked contact has none: client pages then answer 404.
		id, err := s.core.MyContact(r.Context(), coreapi.Viewer(tok))
		if err != nil && !coreapi.Is(err, http.StatusNotFound) {
			return viewer{}, err
		}
		info.ContactID = id
	}
	return viewer{ViewerInfo: info, Token: tok}, nil
}

// tokenEqual compares a presented token in constant time.
func tokenEqual(got, want string) bool {
	if want == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == sameText
}

// ---- exceptions and notifications ----

// exception is a fee agreement signing problem that needs a person.
type exception struct {
	Kind, MatterID, SigningID, TransactionID, Detail string
}

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// openException opens one exception per kind and record and notifies the admins (and the
// matter's responsible attorney) once. A second open of the same one does nothing.
func (s *Server) openException(ctx context.Context, e exception) (string, bool) {
	id := s.id()
	res, err := s.c.DB.ExecContext(ctx, `INSERT INTO exceptions (id, kind, matter_id, signing_id, transaction_id, detail, status, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'open', $7) ON CONFLICT DO NOTHING`,
		id, e.Kind, nullable(e.MatterID), nullable(e.SigningID), e.TransactionID, e.Detail, s.now())
	if err != nil {
		s.c.Logf("lawpay-docuseal: exception %s not stored: %v", e.Kind, err)
		return "", false
	}
	if n, _ := res.RowsAffected(); n == noRows {
		return "", false
	}
	audience := "admins"
	if e.MatterID != "" {
		audience = "admins_and_responsible_attorney"
	}
	if e.Kind == "signing_error" {
		audience = "responsible_attorney"
	}
	link := "/modules/" + ID + "/agreements?kind=" + e.Kind
	if err := s.core.Notify(ctx, coreapi.Service, "exception", exceptionTitle(e.Kind), link, audience, e.MatterID); err != nil {
		s.c.Logf("lawpay-docuseal: notification for %s failed: %v", e.Kind, err)
		return id, true
	}
	_, _ = s.c.DB.ExecContext(ctx, `UPDATE exceptions SET notified_at = $2 WHERE id = $1`, id, s.now())
	return id, true
}

// signingKinds are the exception kinds the module opens. Rows of the payment kinds the
// module no longer handles (0007_drop_payments.sql) stay in the table and are never read.
var signingKinds = []string{"signed_pdf_failed", "docuseal_orphan", "signing_error"}

func exceptionTitle(kind string) string {
	switch kind {
	case "signed_pdf_failed":
		return "The signed fee agreement couldn't be stored"
	case "docuseal_orphan":
		return "A DocuSeal submission was left behind"
	case "signing_error":
		return "A fee agreement signing needs attention"
	}
	return "A fee agreement signing needs attention"
}

// eventFor writes a timeline event and logs a failure instead of failing the caller.
func (s *Server) event(ctx context.Context, a coreapi.Auth, action, recordType, recordID, matter, summary string, clientVisible bool) {
	if err := s.core.Event(ctx, a, action, recordType, recordID, matter, summary, clientVisible); err != nil {
		s.c.Logf("lawpay-docuseal: timeline event %s failed: %v", action, err)
	}
}
