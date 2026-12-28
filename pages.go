package lawpaydocuseal

import (
	"context"
	_ "embed"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

//go:embed web/pages.html
var pagesHTML string

var pages = template.Must(template.New("pages").Funcs(template.FuncMap{
	"dollars":     dollars,
	"deref":       func(p *int64) int64 { return *p },
	"amountInput": func(c int64) string { return strings.TrimPrefix(feeAmount(c), "$") },
	"isNewCase":   func(p *bool) bool { return p != nil && *p },
	// top says a link leaves the frame: an address from the root does, a relative one
	// stays on the module's pages.
	"top": func(href string) bool { return strings.HasPrefix(href, "/") },
	// panels draws a screen's panels in the viewer's order (layouts.go).
	"panels": func(d data, screen, tab string) (template.HTML, error) { return drawPanelsFn(d, screen, tab, false) },
	// formpanels draws the panels of a screen that is one form.
	"formpanels": func(d data, screen, tab string) (template.HTML, error) { return drawPanelsFn(d, screen, tab, true) },
	"stylesheet": func() string { return modulekit.CoreStylesheet },
}).Parse(pagesHTML))

type data map[string]any

// returnTo honors return_to only inside the client portal module; anything else is /portal.
func returnTo(v string) string {
	if strings.HasPrefix(v, "/portal/client-portal/") && !strings.Contains(v, "//") && !strings.Contains(v, "\\") {
		return v
	}
	return "/portal"
}

func (s *Server) render(w http.ResponseWriter, status int, name string, d data) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := pages.ExecuteTemplate(w, name, d); err != nil {
		s.c.Logf("lawpay-docuseal: page %s: %v", name, err)
	}
}

// pageErr shows an error as a page: not set up with the settings link, 404 as not found,
// and anything else as its message.
func (s *Server) pageErr(w http.ResponseWriter, err error, back string) {
	e := *asAppError(err)
	ae := &e
	if ae.Code == "not_configured" {
		s.render(w, http.StatusOK, "notsetup", data{"Title": "Not set up", "Message": ae.Message, "SettingsLink": settingsLink})
		return
	}
	if ae.Status >= http.StatusInternalServerError {
		s.c.Logf("lawpay-docuseal: %v", err)
	}
	title := "Can't do that"
	if ae.Status == http.StatusNotFound {
		title, ae.Message = "Not found", "This page isn't available."
	}
	s.render(w, ae.Status, "message", data{"Title": title, "Message": ae.Message, "Error": true, "Back": back})
}

type pageFunc func(ctx context.Context, v viewer, r *http.Request) (string, data, error)

func (s *Server) page(f pageFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := s.viewer(r)
		if err != nil {
			s.pageErr(w, err, "")
			return
		}
		name, d, err := f(r.Context(), v, r)
		if err != nil {
			back := ""
			if d != nil {
				back, _ = d["Back"].(string)
			}
			s.pageErr(w, err, back)
			return
		}
		d["Context"] = v.Token
		d["CSRF"] = r.Header.Get(modulekit.FrameSessionCSRFHeader)
		if r.Method == http.MethodPost {
			d["CSRF"] = r.FormValue("csrf")
		}
		if l := s.layoutFor(r, name, d); l != nil {
			d["Layout"] = l
		}
		s.render(w, http.StatusOK, name, d)
	}
}

func (s *Server) staffOnly(f pageFunc) pageFunc {
	return func(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
		if !v.staff() {
			return "", nil, errNotFound
		}
		return f(ctx, v, r)
	}
}

func clientOnly(f pageFunc) pageFunc {
	return func(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
		if !v.Client() {
			return "", nil, errNotFound
		}
		return f(ctx, v, r)
	}
}

func matterOf(v viewer, r *http.Request) string {
	if m := v.Matter(); m != "" {
		return m
	}
	if m := r.FormValue("matter_id"); m != "" {
		return m
	}
	return r.URL.Query().Get("matter_id")
}

func (s *Server) pageRoutes(m *http.ServeMux) {
	// Client tab.
	m.HandleFunc("GET /client/sign", s.page(clientOnly(s.clientSign)))
	// Staff pages.
	m.HandleFunc("GET /matter/fee-agreement", s.page(s.staffOnly(s.panel)))
	m.HandleFunc("POST /matter/fee-agreement", s.page(s.staffOnly(s.draftPost)))
	m.HandleFunc("GET /matter/send", s.page(s.staffOnly(s.panel)))
	m.HandleFunc("POST /matter/send", s.page(s.staffOnly(s.sendPost)))
	m.HandleFunc("POST /matter/resend", s.page(s.staffOnly(s.resendPost)))
	m.HandleFunc("POST /matter/void", s.page(s.staffOnly(s.voidPost)))
	m.HandleFunc("GET /tab/agreements", s.page(s.staffOnly(s.agreementsTab)))
	m.HandleFunc("POST /tab/resolve", s.page(s.staffOnly(s.resolvePost)))
	m.HandleFunc("GET /tab/setup", s.page(s.staffOnly(s.setupTab)))
	m.HandleFunc("POST /tab/setup", s.page(s.staffOnly(s.setupTab)))
	m.HandleFunc("GET /widget/awaiting-signature", s.page(s.staffOnly(s.awaitingWidget)))
	m.HandleFunc("GET /widget/exceptions", s.page(s.staffOnly(s.exceptionsWidget)))
}

// clientSign is the sign tab.
func (s *Server) clientSign(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	back := returnTo(r.FormValue("return_to"))
	d := data{"Back": back}
	g, found, err := s.signingBy(ctx, "id", r.FormValue("signing_request_id"))
	if err != nil {
		return "", d, err
	}
	if !found {
		return s.clientSignDocument(ctx, v, r.FormValue("signing_request_id"), back)
	}
	if v.ContactID == "" || g.ClientContactID != v.ContactID || g.State == "sending" || g.State == "error" {
		return "", d, errNotFound
	}
	return "sign", data{"Title": "Fee agreement", "Signing": g, "URL": template.URL(g.signingURL), "Back": back}, nil
}

// clientSignDocument is the sign tab for a document request: the viewer's own signer
// slot, when its link goes to the portal or by text (a texted link is the portal's
// signing page, CORE-42). The tab is framed only with a signed-in client's context
// token, so no one reaches it without the portal sign-in. The core then decides, as
// that client, whether they may read the request's shared copy: client parties and the
// client access window after a matter closes apply. A client who can't read
// it gets no page and no link.
func (s *Server) clientSignDocument(ctx context.Context, v viewer, id, back string) (string, data, error) {
	d := data{"Back": back}
	g, found, err := s.requestByID(ctx, id)
	if err != nil {
		return "", d, err
	}
	if !found || v.ContactID == "" || g.State == "sending" || g.State == "pending" || g.State == "error" {
		return "", d, errNotFound
	}
	for _, sg := range g.Signers {
		if sg.ContactID != v.ContactID || !portalSigner(g, sg) || sg.Status == "waiting" {
			continue
		}
		if _, err := s.core.GetFileInfo(ctx, v.auth(), g.SentFileID); err != nil {
			if coreapi.Is(err, http.StatusNotFound) || coreapi.Is(err, http.StatusForbidden) {
				return "", d, errNotFound
			}
			return "", d, err
		}
		// Past its expiry the request is closed, even before DocuSeal's expired webhook.
		lapsed := g.ExpiresAt != nil && !g.ExpiresAt.After(s.now())
		open := g.State == "sent" && sg.Status == "sent" && !lapsed
		var url string
		if open {
			st, err := s.settings(ctx)
			if err != nil {
				return "", d, err
			}
			if url, err = s.signingLink(ctx, st, g, sg); err != nil {
				return "", d, err
			}
		}
		status := g.Label
		switch {
		case sg.Status == "signed" && g.Status != "completed":
			status = "You signed. Waiting for the others."
		case lapsed && g.State == "sent":
			status = "This signing link has expired. Contact the firm for a new one."
		}
		return "signdoc", data{"Title": g.Title, "Open": open, "Status": status,
			"URL": template.URL(url), "Back": back}, nil
	}
	return "", d, errNotFound
}

// panel is the fee agreement panel (and the Send action's page).
func (s *Server) panel(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	st, err := s.settings(ctx)
	if err != nil {
		return "", nil, err
	}
	if !st.DocuSealReady() && strings.HasSuffix(r.URL.Path, "/send") {
		return "", nil, errNoDocuSeal
	}
	matter := matterOf(v, r)
	m, err := s.core.GetMatter(ctx, v.auth(), matter)
	if err != nil {
		return "", nil, notFoundAs(err)
	}
	fas, err := s.core.FeeAgreements(ctx, v.auth(), matter)
	if err != nil {
		return "", nil, err
	}
	draft := Agreement{}
	for _, fa := range fas {
		if fa.Status == "draft" {
			cn, nc, err := s.details(ctx, fa.ID)
			if err != nil {
				return "", nil, err
			}
			draft = Agreement{FeeAgreement: fa, CaseNumber: cn, NewCase: nc}
			break
		}
	}
	gs, err := s.signings(ctx, `matter_id = $1`, matter)
	if err != nil {
		return "", nil, err
	}
	return "panel", data{"Title": "Fee agreement", "MatterID": matter, "Agreements": fas, "Signings": gs, "DraftID": draft.ID, "Draft": draft,
		"ReadOnly": m.Status == "closed" || !v.canEdit()}, nil
}

func formAmount(r *http.Request) (*int64, error) {
	a := strings.TrimSpace(r.FormValue("amount"))
	if a == "" {
		return nil, nil
	}
	c, err := ParseDollars(a)
	if err != nil {
		return nil, fail(http.StatusUnprocessableEntity, "validation_failed", "Enter the amount, like 1500.00.")
	}
	return &c, nil
}

// Stay within the staff sandbox and retain the authenticated frame context.
func feeAgreementBack(matter, context string) string {
	return "fee-agreement?" + url.Values{"matter_id": {matter}, "context": {context}}.Encode()
}

func (s *Server) draftPost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	amount, err := formAmount(r)
	if err != nil {
		return "", nil, err
	}
	nc := r.FormValue("new_case") == "true"
	saved, err := s.SaveDraft(ctx, v, AgreementRequest{ID: r.FormValue("id"), MatterID: matterOf(v, r), FeeType: r.FormValue("fee_type"),
		AmountCents: amount, ServicesDescription: r.FormValue("services_description"), CaseNumber: r.FormValue("case_number"), NewCase: &nc})
	if err != nil {
		return "", nil, err
	}
	return "message", data{"Title": "Fee agreement", "Message": "Draft saved.", "Back": feeAgreementBack(saved.MatterID, v.Token)}, nil
}

func (s *Server) sendPost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	g, err := s.Send(ctx, v, r.FormValue("agreement_id"))
	if err != nil {
		return "", data{"Back": "fee-agreement"}, err
	}
	msg := "Sent for signature. The client gets an email with a link to sign in the portal."
	if g.InviteError != "" {
		msg = "Sent for signature, but " + strings.ToLower(g.InviteError[:one]) + g.InviteError[one:]
	}
	return "message", data{"Title": "Fee agreement", "Message": msg, "Back": "fee-agreement"}, nil
}

func (s *Server) resendPost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	if _, err := s.Resend(ctx, v, r.FormValue("signing_id")); err != nil {
		return "", data{"Back": "fee-agreement"}, err
	}
	return "message", data{"Title": "Fee agreement", "Message": "The signing link was sent again.", "Back": "fee-agreement"}, nil
}

func (s *Server) voidPost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	if _, err := s.Void(ctx, v, r.FormValue("signing_id"), r.FormValue("reason")); err != nil {
		return "", data{"Back": "fee-agreement"}, err
	}
	return "message", data{"Title": "Fee agreement", "Message": "Voided. The client was told they don't need to sign.", "Back": "fee-agreement"}, nil
}

// agreementsTab lists the fee agreements by state and, for attorneys, staff and admins,
// the open signing exceptions (kind narrows them, as a notification link does).
func (s *Server) agreementsTab(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	gs, err := s.Agreements(ctx, v, "", r.FormValue("state"))
	if err != nil {
		return "", nil, err
	}
	var es []Exception
	if v.firm() {
		if es, err = s.Exceptions(ctx, v, r.FormValue("kind"), ""); err != nil {
			return "", nil, err
		}
	}
	return "agreements", data{"Title": "Fee agreements", "Signings": gs, "Exceptions": es, "ShowExceptions": v.firm()}, nil
}

func backTo(r *http.Request) string {
	return "agreements?" + url.Values{"context": {contextToken(r)}}.Encode()
}

func (s *Server) resolvePost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	if err := s.Resolve(ctx, v, r.FormValue("exception_id"), r.FormValue("note")); err != nil {
		return "", data{"Back": backTo(r)}, err
	}
	return "message", data{"Title": "Resolved", "Message": "The exception is resolved.", "Back": backTo(r)}, nil
}

func (s *Server) setupTab(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	st, err := s.Setup(ctx, v)
	if err != nil {
		return "", nil, err
	}
	d := data{"Title": "DocuSeal setup", "SettingsLink": st.SettingsLink, "DocuSeal": st.DocuSeal, "DocuSealBase": st.DocuSealBase}
	if r.Method == http.MethodPost {
		res, err := s.TestConnection(ctx, v)
		if err != nil {
			return "", nil, err
		}
		d["DocuSeal"] = res.DocuSeal
	}
	return "setup", d, nil
}

func (s *Server) awaitingWidget(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	n, err := s.AwaitingCount(ctx, v)
	if err != nil {
		return "", nil, err
	}
	return "widget_awaiting", data{"Title": "Fee agreements awaiting signature", "Sent": n["sent"], "ClientSigned": n["client_signed"],
		"Link": "/modules/" + ID + "/agreements?state="}, nil
}

func (s *Server) exceptionsWidget(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	es, err := s.Exceptions(ctx, v, "", "open")
	if err != nil {
		if errors.Is(err, errForbidden) {
			return "", nil, errNotFound
		}
		return "", nil, err
	}
	counts := map[string]int{}
	for _, e := range es {
		counts[e.Kind]++
	}
	type kind struct {
		Kind, Title string
		Count       int
	}
	var ks []kind
	for k, n := range counts {
		ks = append(ks, kind{Kind: k, Title: exceptionTitle(k), Count: n})
	}
	sort.Slice(ks, func(i, j int) bool { return ks[i].Kind < ks[j].Kind })
	return "widget_exceptions", data{"Title": "Signing exceptions", "Kinds": ks, "Link": "/modules/" + ID + "/agreements?kind="}, nil
}
