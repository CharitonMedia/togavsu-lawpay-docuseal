package lawpaydocuseal

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

// The screens for signing any document (PRD 11.3 to 11.5): the send screen, the field
// placement screen, the template mapping screen, and the request list and status pages.
// Every screen posts plain forms that carry every field the server needs; the placement
// screen's dragging is script on top of a form that also works by typing.

//go:embed web/place.js
var placeJS []byte

//go:embed web/screens.html
var screensHTML string

// The screens' templates join the page set so they share its top, bottom and ctx.
var _ = template.Must(pages.Parse(screensHTML))

func (s *Server) screenRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /static/place.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(placeJS)
	})
	// The send screen and the field placement screen (a matter action).
	m.HandleFunc("GET /matter/sign", s.page(s.staffOnly(s.sendPage)))
	m.HandleFunc("POST /matter/sign", s.page(s.staffOnly(s.sendDocPost)))
	m.HandleFunc("GET /matter/place", s.page(s.staffOnly(s.placePage)))
	m.HandleFunc("POST /matter/place", s.page(s.staffOnly(s.placePost)))
	m.HandleFunc("GET /matter/page-image", s.pageImage)
	// The request list and status pages: a matter panel and a home tab.
	for _, base := range []string{"/matter", "/tab"} {
		m.HandleFunc("GET "+base+"/requests", s.page(s.staffOnly(s.requestsPage)))
		m.HandleFunc("GET "+base+"/request", s.page(s.staffOnly(s.requestPage)))
		m.HandleFunc("POST "+base+"/request-resend", s.page(s.staffOnly(s.resendRequestPost)))
		m.HandleFunc("POST "+base+"/request-void", s.page(s.staffOnly(s.voidRequestPost)))
	}
	// Template mapping (admins).
	m.HandleFunc("GET /tab/templates", s.page(s.staffOnly(s.templatesPage)))
	m.HandleFunc("GET /tab/template", s.page(s.staffOnly(s.templatePage)))
	m.HandleFunc("POST /tab/template", s.page(s.staffOnly(s.templatePost)))
	// Page sizes for agents placing fields by API.
	m.HandleFunc("GET /api/files/{file_id}/pages", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		ps, err := s.FilePages(ctx, v, r.PathValue("file_id"))
		return http.StatusOK, map[string]any{"data": ps}, err
	}))
}

// q is a link's query: the viewer's context and the pairs given.
func q(v viewer, kv ...string) string {
	vals := url.Values{"context": {v.Token}}
	for i := zero; i+one < len(kv); i += two {
		if kv[i+one] != "" {
			vals.Set(kv[i], kv[i+one])
		}
	}
	return "?" + vals.Encode()
}

// ---- people and names ----

// personValue names a signer in a form: contact:<id> or user:<id>.
func personValue(p OptionPerson) string {
	if p.UserID != "" {
		return "user:" + p.UserID
	}
	return "contact:" + p.ContactID
}

// personLabel is a person as a choice shows them, with what's missing for a link.
func personLabel(p OptionPerson) string {
	var notes []string
	if p.Kind == kindFirm {
		notes = append(notes, "firm")
	} else if p.Role != "" {
		notes = append(notes, p.Role)
	}
	if !p.HasEmail {
		notes = append(notes, "no email")
	}
	if p.Kind != kindFirm && p.HasMobile {
		notes = append(notes, "mobile on file")
	}
	if p.PortalAccess {
		notes = append(notes, "portal access")
	}
	return p.Name + " (" + strings.Join(notes, ", ") + ")"
}

// names reads the display names of a request's signers as the viewer: contacts from the
// core, firm users from the user directory. A name that can't be read shows its role.
func (s *Server) names(ctx context.Context, v viewer, signers []RequestSigner) map[string]string {
	out := map[string]string{}
	var users map[string]string
	for _, sg := range signers {
		switch {
		case sg.ContactID != "":
			if c, err := s.core.GetContact(ctx, v.auth(), sg.ContactID); err == nil {
				out[sg.ID] = c.Name()
			}
		case sg.UserID != "":
			if users == nil {
				users = map[string]string{}
				if list, err := s.core.Directory(ctx, v.auth()); err == nil {
					for _, u := range list {
						users[u.ID] = u.Name
					}
				}
			}
			out[sg.ID] = users[sg.UserID]
		}
		if out[sg.ID] == "" {
			out[sg.ID] = sg.Role
		}
	}
	return out
}

// fileName is a core file's name as the viewer reads it, or "" when they can't.
func (s *Server) fileName(ctx context.Context, v viewer, id string) string {
	if id == "" {
		return ""
	}
	f, err := s.core.GetFileInfo(ctx, v.auth(), id)
	if err != nil {
		return ""
	}
	return f.Name
}

// ---- the send screen (PRD 11.5) ----

// signerRow is one signer line of the send form.
type signerRow struct {
	Index                int
	Key, Role            string
	RoleFixed            bool
	ShowInclude, Include bool
	Person               string
	PersonFixed          bool
	PersonName           string
	Choices              []choice
	Email, Text, Portal  bool
	TextAllowed          bool
	Order                string
	Error                string
}

// choice is one option of a select.
type choice struct {
	Value, Label string
	Selected     bool
}

// sendForm is the send screen's form: what goes, to whom, and how.
type sendForm struct {
	Mode                                  string
	MatterID, TemplateMapID, FileID, Key  string
	What                                  string
	Title, Order, Subject, Message        string
	ExpireDays, ReminderEvery, ReminderMx string
	Signers                               []signerRow
	Error                                 string
	FieldErrors                           map[string]string
	LayoutOld                             bool
}

// Send modes: a mapped template, a file with its saved layout, or a file sent as it is.
const (
	modeTemplate = "template"
	modeLayout   = "layout"
	modeAsIs     = "as_is"
)

func roleTitle(r string) string {
	r = strings.TrimSpace(strings.ReplaceAll(r, "_", " "))
	if r == "" {
		return r
	}
	return strings.ToUpper(r[:one]) + r[one:]
}

func choicesOf(people []OptionPerson, selected string) []choice {
	out := []choice{{Value: "", Label: "Pick someone"}}
	for _, p := range people {
		v := personValue(p)
		out = append(out, choice{Value: v, Label: personLabel(p), Selected: v == selected})
	}
	return out
}

func filterKind(people []OptionPerson, kind string) []OptionPerson {
	var out []OptionPerson
	for _, p := range people {
		if p.Kind == kind {
			out = append(out, p)
		}
	}
	return out
}

// sendPage is the send screen: first the picker (a mapped template, or on pro any PDF or
// DOCX on the matter), then the signers and how the link goes.
func (s *Server) sendPage(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	return s.sendScreen(ctx, v, r, nil, "")
}

// sendScreen draws the send screen. An empty key starts a new attempt.
func (s *Server) sendScreen(ctx context.Context, v viewer, r *http.Request, failed error, key string) (string, data, error) {
	if !v.canEdit() {
		return "", nil, errForbidden
	}
	matter := matterOf(v, r)
	o, err := s.SendOptionsFor(ctx, v, matter)
	if err != nil {
		return "", nil, err
	}
	m, err := s.core.GetMatter(ctx, v.auth(), matter)
	if err != nil {
		return "", nil, notFoundAs(err)
	}
	d := data{"Title": "Send for signature", "MatterID": matter, "MatterName": m.Name, "Options": o}
	if m.Status == "closed" {
		d["Message"] = "This matter is closed, so nothing on it can be sent for signature."
		return "message", d, nil
	}
	tmID, fileID := r.FormValue("template_map_id"), r.FormValue("file_id")
	var files []SignableFile
	if o.CanSendAnyFile {
		if files, err = s.SignableFiles(ctx, v, matter); err != nil {
			return "", nil, err
		}
	}
	f := sendForm{MatterID: matter, TemplateMapID: tmID, FileID: fileID, Order: o.Defaults["order"].(string),
		Subject: o.Defaults["subject"].(string), Message: o.Defaults["message"].(string),
		ExpireDays: fmt.Sprint(o.Defaults["expire_days"]), ReminderEvery: fmt.Sprint(o.Defaults["reminder_every_days"]),
		ReminderMx: fmt.Sprint(o.Defaults["reminder_max"]), FieldErrors: map[string]string{}}
	people := append(append([]OptionPerson{}, o.Parties...), o.FirmUsers...)
	switch {
	case tmID != "":
		var tm *TemplateMap
		for i := range o.Templates {
			if o.Templates[i].ID == tmID {
				tm = &o.Templates[i]
			}
		}
		if tm == nil {
			return "", nil, errNotFound
		}
		f.Mode, f.Title, f.What = modeTemplate, tm.Name, "DocuSeal template "+tm.Name
		for i, rm := range tm.RoleMap {
			pool := o.FirmUsers
			if rm.SignerType != kindFirm {
				pool = filterKind(o.Parties, rm.SignerType)
			}
			sel := ""
			if len(pool) == one {
				sel = personValue(pool[zero])
			}
			f.Signers = append(f.Signers, signerRow{Index: i, Role: rm.Role, RoleFixed: true, Person: sel, Choices: choicesOf(pool, sel),
				Email: true, TextAllowed: rm.SignerType != kindFirm, Order: strconv.Itoa(i + one)})
		}
	case fileID != "":
		if !o.CanSendAnyFile {
			d["Picker"], d["Form"] = true, f
			return "send", d, nil
		}
		var sf *SignableFile
		for i := range files {
			if files[i].ID == fileID {
				sf = &files[i]
			}
		}
		if sf == nil {
			return "", nil, invalidInput("file_not_signable", "That file can't be sent for signature. Pick a PDF, or a DOCX when the module may convert it.", "file_id")
		}
		f.Title = strings.TrimSuffix(strings.TrimSuffix(sf.Name, ".pdf"), ".docx")
		f.What = sf.Name
		l, found, err := s.layout(ctx, sf.ID)
		if err != nil {
			return "", nil, err
		}
		switch {
		case r.FormValue("as_is") == "true" || r.FormValue("mode") == modeAsIs:
			f.Mode = modeAsIs
			used := map[string]int{}
			for i, p := range people {
				role := roleTitle(p.Role)
				if p.Kind == kindFirm {
					role = "Firm"
				}
				// Role labels are unique on a request: a second Firm is Firm 2.
				if used[role]++; used[role] > one {
					role = fmt.Sprintf("%s %d", role, used[role])
				}
				f.Signers = append(f.Signers, signerRow{Index: i, Role: role, ShowInclude: true, Include: p.Kind == kindClient,
					Person: personValue(p), PersonFixed: true, PersonName: personLabel(p), Email: p.HasEmail || p.Kind == kindFirm,
					TextAllowed: p.Kind != kindFirm, Order: strconv.Itoa(i + one)})
			}
		case found:
			f.Mode, f.LayoutOld = modeLayout, l.VersionID != "" && l.VersionID != sf.VersionID
			clients := filterKind(o.Parties, kindClient)
			for i, ls := range l.Signers {
				sel := ""
				if strings.EqualFold(ls.Role, "client") && len(clients) == one {
					sel = personValue(clients[zero])
				}
				f.Signers = append(f.Signers, signerRow{Index: i, Key: ls.Key, Role: ls.Role, Person: sel, Choices: choicesOf(people, sel),
					Email: true, TextAllowed: true, Order: strconv.Itoa(i + one)})
			}
		default:
			d["File"], d["NoLayout"] = sf, true
			return "send", d, nil
		}
		d["File"] = sf
	default:
		d["Picker"], d["Files"], d["Form"] = true, files, f
		return "send", d, nil
	}
	if failed != nil {
		f = overlaySend(f, r, failed)
	}
	if key == "" {
		key = s.id()
	}
	f.Key = key
	d["Form"] = f
	return "send", d, nil
}

// signerFieldRe reads the signer index out of an API field name such as signers[2].user_id.
var signerFieldRe = regexp.MustCompile(`^signers\[([0-9]+)\]`)

// overlaySend puts the posted values back on the form and the refusal beside its field.
// A row that names its person takes the values posted for that person, whatever row
// they were posted on: the matter's people may be listed in another order, or have
// changed, since the posted form was drawn. A person the posted form didn't have keeps
// the fresh row.
func overlaySend(f sendForm, r *http.Request, failed error) sendForm {
	f.Title, f.Order, f.Subject, f.Message = r.FormValue("title"), r.FormValue("order"), r.FormValue("subject"), r.FormValue("message")
	f.ExpireDays, f.ReminderEvery, f.ReminderMx = r.FormValue("expire_days"), r.FormValue("reminder_every_days"), r.FormValue("reminder_max")
	// sent lists the posted rows the API counted as signers, in its order, and postedRow
	// finds the row a person was posted on.
	var sent []int
	postedRow := map[string]int{}
	for j, count := zero, atoi(r.FormValue("signer_count")); j < count; j++ {
		p := fmt.Sprintf("signer_%d_", j)
		if person := r.FormValue(p + "person"); person != "" {
			if _, twice := postedRow[person]; !twice {
				postedRow[person] = j
			}
		}
		if r.FormValue(p+"include_shown") != "true" || r.FormValue(p+"include") == "true" {
			sent = append(sent, j)
		}
	}
	// from is the posted row each row of the form took its values from, or -1.
	from := make([]int, len(f.Signers))
	for i := range f.Signers {
		row := &f.Signers[i]
		from[i] = row.Index
		if row.PersonFixed {
			j, ok := postedRow[row.Person]
			if !ok {
				from[i] = -one
				continue
			}
			from[i] = j
		}
		p := fmt.Sprintf("signer_%d_", from[i])
		if !row.RoleFixed {
			row.Role = r.FormValue(p + "role")
		}
		if !row.PersonFixed {
			row.Person = r.FormValue(p + "person")
			for j := range row.Choices {
				row.Choices[j].Selected = row.Choices[j].Value == row.Person
			}
		}
		row.Include = r.FormValue(p+"include") == "true"
		row.Email, row.Text, row.Portal = r.FormValue(p+"email") == "true", r.FormValue(p+"text") == "true", r.FormValue(p+"portal") == "true"
		row.Order = r.FormValue(p + "order")
	}
	ae := asAppError(failed)
	f.Error = ae.Message
	for _, fld := range ae.Fields {
		if mm := signerFieldRe.FindStringSubmatch(fld); mm != nil {
			// The API counts only the signers sent; the form counts every row.
			if n := atoi(mm[one]); n < len(sent) {
				for i := range f.Signers {
					if from[i] == sent[n] {
						f.Signers[i].Error = ae.Message
					}
				}
			}
			continue
		}
		f.FieldErrors[strings.SplitN(fld, ".", two)[zero]] = ae.Message
	}
	return f
}

// sendInputOf reads the send form into the API's input.
func sendInputOf(v viewer, r *http.Request) (SendInput, error) {
	in := SendInput{MatterID: matterOf(v, r), Title: r.FormValue("title"), Order: r.FormValue("order"),
		Subject: r.FormValue("subject"), Message: r.FormValue("message")}
	switch r.FormValue("mode") {
	case modeTemplate:
		in.TemplateMapID = r.FormValue("template_map_id")
	case modeLayout:
		in.FileID, in.UseLayout = r.FormValue("file_id"), true
	case modeAsIs:
		in.FileID, in.AsIs = r.FormValue("file_id"), true
	default:
		return in, invalidInput("validation_failed", "Pick a template or a file to send.", "file_id")
	}
	num := func(name, label string) (*int, error) {
		t := strings.TrimSpace(r.FormValue(name))
		if t == "" {
			return nil, nil
		}
		n, err := strconv.Atoi(t)
		if err != nil || n < zero {
			return nil, invalidInput("validation_failed", label+" is a whole number, 0 or more.", name)
		}
		return &n, nil
	}
	var err error
	if in.ExpireDays, err = num("expire_days", "Days before it expires"); err != nil {
		return in, err
	}
	every, err := num("reminder_every_days", "Days between reminders")
	if err != nil {
		return in, err
	}
	most, err := num("reminder_max", "Most reminders")
	if err != nil {
		return in, err
	}
	if every != nil && most != nil {
		in.Reminders = &ReminderInput{EveryDays: *every, Max: *most}
	} else if every != nil || most != nil {
		return in, invalidInput("validation_failed", "Fill in both reminder numbers, or leave both empty for the firm's defaults.", "reminders")
	}
	count := atoi(r.FormValue("signer_count"))
	for i := zero; i < count; i++ {
		p := fmt.Sprintf("signer_%d_", i)
		if r.FormValue(p+"include_shown") == "true" && r.FormValue(p+"include") != "true" {
			continue
		}
		sg := SignerInput{Key: r.FormValue(p + "key"), Role: strings.TrimSpace(r.FormValue(p + "role"))}
		kind, id, _ := strings.Cut(r.FormValue(p+"person"), ":")
		switch kind {
		case "contact":
			sg.ContactID = id
		case "user":
			sg.UserID = id
		default:
			label := sg.Role
			if label == "" {
				label = "each signer"
			}
			return in, invalidInput("validation_failed", "Pick who signs as "+label+".", fmt.Sprintf("signers[%d]", len(in.Signers)))
		}
		for _, w := range []string{byEmail, byText, byPortal} {
			if r.FormValue(p+w) == "true" {
				sg.DeliverBy = append(sg.DeliverBy, w)
			}
		}
		if len(sg.DeliverBy) == zero {
			return in, invalidInput("validation_failed", "Tick at least one way the link goes.", fmt.Sprintf("signers[%d].deliver_by", len(in.Signers)))
		}
		sg.Order = atoi(r.FormValue(p + "order"))
		in.Signers = append(in.Signers, sg)
	}
	if len(in.Signers) == zero {
		return in, invalidInput("validation_failed", "Add at least one signer.", "signers")
	}
	return in, nil
}

// sendDocPost sends the form once per one-time key: a second post of the same key answers
// with the request the first one made.
func (s *Server) sendDocPost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	if !v.canEdit() {
		return "", nil, errForbidden
	}
	key := strings.TrimSpace(r.FormValue("idempotency_key"))
	if key == "" {
		return s.sendScreen(ctx, v, r, invalidInput("validation_failed", "This form is out of date. Open Send for signature again.", "idempotency_key"), "")
	}
	lock, err := s.tryRequestLock(ctx, "lawpay-docuseal send form", key)
	if err != nil {
		return "", nil, err
	}
	if lock != nil {
		defer discardRequestConnection(lock)
		if _, err := s.c.DB.ExecContext(ctx, `INSERT INTO form_sends (idempotency_key, user_id, created_at) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, key, v.UserID, s.now()); err != nil {
			return "", nil, err
		}
	}
	var id *string
	var user string
	err = s.c.DB.QueryRowContext(ctx, `SELECT request_id, user_id FROM form_sends WHERE idempotency_key = $1`, key).Scan(&id, &user)
	if lock == nil && (errors.Is(err, errNoRows) || (err == nil && id == nil && user == v.UserID)) {
		return "message", data{"Title": "Send for signature", "Message": "This send is still being prepared. Check the signature requests in a moment.",
			"Back": "requests" + q(v)}, nil
	}
	if err != nil {
		return "", nil, err
	}
	if user != v.UserID {
		return "", nil, errNotFound
	}
	if id != nil {
		return s.replayFormSend(ctx, v, r, *id)
	}
	in, err := sendInputOf(v, r)
	if err != nil {
		return s.sendScreen(ctx, v, r, err, key)
	}
	a := v.actor()
	a.formKey = key
	g, err := s.SendRequest(ctx, a, in)
	if err != nil {
		if id, ok := asAppError(err).Extra["request_id"].(string); ok {
			return "message", data{"Title": "Send for signature", "Message": asAppError(err).Message,
				"Back": "request" + q(v, "request_id", id)}, nil
		}
		if readErr := s.c.DB.QueryRowContext(ctx, `SELECT request_id FROM form_sends WHERE idempotency_key = $1`, key).Scan(&id); readErr != nil {
			return "", nil, readErr
		}
		if id != nil {
			return s.replayFormSend(ctx, v, r, *id)
		}
		return s.sendScreen(ctx, v, r, err, key)
	}
	return s.sentResult(ctx, v, g, "Sent for signature.")
}

func (s *Server) replayFormSend(ctx context.Context, v viewer, r *http.Request, id string) (string, data, error) {
	g, err := s.GetRequest(ctx, v.actor(), id)
	if err != nil {
		return "", nil, err
	}
	switch g.State {
	case "error":
		return s.sendScreen(ctx, v, r, fail(http.StatusBadGateway, "send_failed", g.LastError), "")
	case "sending", "pending":
		return s.sentResult(ctx, v, g, "This send is still pending.")
	default:
		return s.sentResult(ctx, v, g, "The existing request was reused.")
	}
}

// sentResult is the plain page after a send: who gets the link and how.
func (s *Server) sentResult(ctx context.Context, v viewer, g Request, msg string) (string, data, error) {
	names := s.names(ctx, v, g.Signers)
	type line struct{ Name, Role, Ways, Status, Note string }
	var lines []line
	for _, sg := range g.Signers {
		lines = append(lines, line{Name: names[sg.ID], Role: sg.Role, Ways: waysLabel(sg.DeliverBy), Status: signerLabel(sg), Note: sg.DeliveryNote})
	}
	again := ""
	if g.State != "sending" && g.State != "pending" {
		again = "sign" + q(v)
	}
	return "sent", data{"Title": "Send for signature", "Message": msg, "Request": g, "Lines": lines,
		"RequestLink": "request" + q(v, "request_id", g.ID), "Again": again}, nil
}

func waysLabel(ways []string) string {
	names := map[string]string{byEmail: "email", byText: "text", byPortal: "client portal"}
	var out []string
	for _, w := range ways {
		out = append(out, names[w])
	}
	return strings.Join(out, ", ")
}

func signerLabel(sg RequestSigner) string {
	switch sg.Status {
	case "waiting":
		return "Waiting for an earlier signer"
	case "sent":
		if sg.invitationPending {
			return "Link pending"
		}
		return "Link sent"
	case "signed":
		return "Signed"
	case "declined":
		return "Declined"
	case "stopped":
		return "Stopped"
	}
	return sg.Status
}

// ---- the field placement screen (PRD 11.4) ----

// layoutColors are the signer colors the placement screen offers, in order.
var layoutColors = []choice{{Value: "#2f6fdf", Label: "Blue"}, {Value: "#1e8a4c", Label: "Green"}, {Value: "#d9731a", Label: "Orange"},
	{Value: "#7a4cc2", Label: "Purple"}, {Value: "#c4362c", Label: "Red"}, {Value: "#13808a", Label: "Teal"}}

// fieldKinds are the field types in the order the screen offers them.
var fieldKinds = []choice{{Value: "signature", Label: "Signature"}, {Value: "initials", Label: "Initials"},
	{Value: "date_signed", Label: "Date signed"}, {Value: "text", Label: "Text"}, {Value: "checkbox", Label: "Checkbox"}, {Value: "name", Label: "Name"}}

// layoutSignerRow is one signer line of the placement form.
type layoutSignerRow struct {
	Index         int
	Key, Role     string
	Color         string
	Colors        []choice
	Error         string
	PlaceholderNo int
}

// layoutFieldRow is one field line of the placement form; positions are percents of the
// page so they can be typed.
type layoutFieldRow struct {
	Index, No               int
	Signer, Type, Name      string
	Page, X, Y, W, H        string
	Required, Remove, Blank bool
	Signers, Types          []choice
}

// spareRows are the empty signer and field lines the form carries for adding without
// script.
const spareRows = three

func pct(f float64) string { return strconv.FormatFloat(f*hundred, 'f', -one, floatBits) }

func colorFor(i int) string { return layoutColors[i%len(layoutColors)].Value }

func colorChoices(sel string) []choice {
	out := make([]choice, len(layoutColors))
	for i, c := range layoutColors {
		out[i] = choice{Value: c.Value, Label: c.Label, Selected: c.Value == sel}
	}
	return out
}

func kindChoices(sel string) []choice {
	out := []choice{{Value: "", Label: "Pick a type", Selected: sel == ""}}
	for _, c := range fieldKinds {
		out = append(out, choice{Value: c.Value, Label: c.Label, Selected: c.Value == sel})
	}
	return out
}

// placeModel is what the placement screen draws.
type placeModel struct {
	File        coreapi.FileInfo
	Render      string
	Pages       []pageSize
	PagesNote   string
	Signers     []layoutSignerRow
	Fields      []layoutFieldRow
	Error       string
	LayoutOld   bool
	SignerCount int
	FieldCount  int
}

// placeFile reads the file for the placement screen and checks it can carry fields.
func (s *Server) placeFile(ctx context.Context, v viewer, r *http.Request) (coreapi.FileInfo, error) {
	if !v.canEdit() {
		return coreapi.FileInfo{}, errForbidden
	}
	f, err := s.core.GetFileInfo(ctx, v.auth(), r.FormValue("file_id"))
	if err != nil {
		return f, notFoundAs(err)
	}
	if m := v.Matter(); m != "" && f.Matter() != m {
		return f, errNotFound
	}
	if k := f.Kind(); k != "pdf" && k != "docx" {
		return f, invalidInput("file_not_signable", "Only a PDF or DOCX can carry fields.", "file_id")
	}
	return f, nil
}

// placePDF is the PDF the screen draws: the file itself, or a DOCX's PDF preview
// rendition of its current version from the core.
func (s *Server) placePDF(ctx context.Context, v viewer, f coreapi.FileInfo) ([]byte, string, error) {
	if f.Kind() == "pdf" {
		b, err := s.core.DownloadVersion(ctx, v.auth(), f.ID, f.CurrentVersionID)
		return b, "", err
	}
	rs, err := s.core.Renditions(ctx, v.auth(), f.ID, "pdf_preview")
	if err != nil {
		return nil, "", err
	}
	for i := len(rs) - one; i >= zero; i-- {
		if rs[i].Kind == "pdf_preview" && rs[i].FileVersionID == f.CurrentVersionID {
			b, err := s.core.DownloadRendition(ctx, v.auth(), f.ID, rs[i].ID)
			return b, "", err
		}
	}
	return nil, "This DOCX has no PDF preview yet, so its pages can't be shown. Place the fields by typing the page and position below.", nil
}

func (s *Server) placePage(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	f, err := s.placeFile(ctx, v, r)
	if err != nil {
		return "", nil, err
	}
	st, err := s.settings(ctx)
	if err != nil {
		return "", nil, err
	}
	if !st.Pro() {
		return "message", data{"Title": "Place fields", "Message": errNeedsPro.Message, "Back": "sign" + q(v)}, nil
	}
	l, found, err := s.layout(ctx, f.ID)
	if err != nil {
		return "", nil, err
	}
	pm := placeModel{File: f, LayoutOld: found && l.VersionID != "" && l.VersionID != f.CurrentVersionID}
	for i, ls := range l.Signers {
		color := ls.Color
		if color == "" {
			color = colorFor(i)
		}
		pm.Signers = append(pm.Signers, layoutSignerRow{Key: ls.Key, Role: ls.Role, Color: color})
	}
	for _, lf := range l.Fields {
		req := lf.Required == nil || *lf.Required
		pm.Fields = append(pm.Fields, layoutFieldRow{Signer: lf.Signer, Type: lf.Type, Name: lf.Name, Page: strconv.Itoa(lf.Page),
			X: pct(lf.X), Y: pct(lf.Y), W: pct(lf.W), H: pct(lf.H), Required: req})
	}
	if err := s.drawPages(ctx, v, f, &pm, ""); err != nil {
		return "", nil, err
	}
	return "place", s.placeData(v, pm), nil
}

// drawPages opens the file's PDF for the page pictures, or reuses the one render names.
func (s *Server) drawPages(ctx context.Context, v viewer, f coreapi.FileInfo, pm *placeModel, render string) error {
	if p, ok := s.pages.get(render, v.UserID); ok && p.file == f.ID {
		pm.Render, pm.Pages = p.key, p.pages
		return nil
	}
	pdf, note, err := s.placePDF(ctx, v, f)
	if err != nil {
		return asAppError(err)
	}
	if pdf == nil {
		pm.PagesNote = note
		return nil
	}
	sizes, err := pageSizes(ctx, pdf)
	if err != nil {
		pm.PagesNote = "This file's pages can't be shown. Place the fields by typing the page and position below."
		return nil
	}
	p := &placedPDF{key: s.id(), user: v.UserID, file: f.ID, pdf: pdf, pages: sizes, png: map[int][]byte{}}
	s.pages.put(p)
	pm.Render, pm.Pages = p.key, sizes
	return nil
}

// placeData fills in the spare rows and choices and makes the page data.
func (s *Server) placeData(v viewer, pm placeModel) data {
	keys := map[string]bool{}
	for _, sg := range pm.Signers {
		keys[sg.Key] = true
	}
	next := one
	for i := zero; i < spareRows; i++ {
		for keys[fmt.Sprintf("s%d", next)] {
			next++
		}
		key := fmt.Sprintf("s%d", next)
		keys[key] = true
		pm.Signers = append(pm.Signers, layoutSignerRow{Key: key, Color: colorFor(len(pm.Signers))})
	}
	var signerChoices []choice
	for i := range pm.Signers {
		sg := &pm.Signers[i]
		sg.Index = i
		sg.PlaceholderNo = i + one
		sg.Colors = colorChoices(sg.Color)
		label := sg.Role
		if label == "" {
			label = fmt.Sprintf("Signer %d", i+one)
		}
		signerChoices = append(signerChoices, choice{Value: sg.Key, Label: label})
	}
	for i := zero; i < spareRows; i++ {
		pm.Fields = append(pm.Fields, layoutFieldRow{Required: true, Blank: true})
	}
	for i := range pm.Fields {
		fr := &pm.Fields[i]
		fr.Index, fr.No = i, i+one
		fr.Types = kindChoices(fr.Type)
		fr.Signers = make([]choice, len(signerChoices))
		for j, c := range signerChoices {
			fr.Signers[j] = choice{Value: c.Value, Label: c.Label, Selected: c.Value == fr.Signer}
		}
	}
	pm.SignerCount, pm.FieldCount = len(pm.Signers), len(pm.Fields)
	type pageView struct {
		Page        int
		Ratio       string
		Src         string
		Width, High string
	}
	var pages []pageView
	for _, p := range pm.Pages {
		pages = append(pages, pageView{Page: p.Page, Ratio: strconv.FormatFloat(p.Width/p.Height, 'f', -one, floatBits),
			Src: "page-image" + q(v, "render", pm.Render, "page", strconv.Itoa(p.Page))})
	}
	return data{"Title": "Place fields", "Model": pm, "PageViews": pages, "Colors": layoutColors, "Kinds": fieldKinds,
		"SendLink": "sign" + q(v, "file_id", pm.File.ID), "ScriptSrc": "../static/place.js" + q(v)}
}

// parseFloatField reads a percent as a fraction of the page.
func parseFraction(v string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "%")), floatBits)
	if err != nil {
		return zero, false
	}
	return f / hundred, true
}

// layoutOf reads the placement form: signers with a role, and fields with a type.
func layoutOf(r *http.Request) (Layout, placeModel, error) {
	var pm placeModel
	var l Layout
	used := map[string]bool{}
	var firstErr error
	failRow := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	nf := atoi(r.FormValue("field_count"))
	for i := zero; i < nf; i++ {
		p := fmt.Sprintf("field_%d_", i)
		row := layoutFieldRow{Signer: r.FormValue(p + "signer"), Type: r.FormValue(p + "type"), Name: r.FormValue(p + "name"),
			Page: r.FormValue(p + "page"), X: r.FormValue(p + "x"), Y: r.FormValue(p + "y"), W: r.FormValue(p + "w"), H: r.FormValue(p + "h"),
			Required: r.FormValue(p+"required") == "true", Remove: r.FormValue(p+"remove") == "true"}
		if row.Remove || (row.Type == "" && strings.TrimSpace(row.Page) == "") {
			continue
		}
		pm.Fields = append(pm.Fields, row)
		page, err := strconv.Atoi(strings.TrimSpace(row.Page))
		x, okx := parseFraction(row.X)
		y, oky := parseFraction(row.Y)
		w, okw := parseFraction(row.W)
		h, okh := parseFraction(row.H)
		if row.Type == "" || err != nil || !okx || !oky || !okw || !okh {
			failRow(invalidInput("validation_failed", fmt.Sprintf("Field %d needs a type, a page, and its left, top, width and height as percents of the page.", len(pm.Fields)), "fields"))
			continue
		}
		req := row.Required
		l.Fields = append(l.Fields, FieldInput{Signer: row.Signer, Type: row.Type, Name: strings.TrimSpace(row.Name), Required: &req,
			Page: page, X: x, Y: y, W: w, H: h})
		used[row.Signer] = true
	}
	ns := atoi(r.FormValue("signer_count"))
	for i := zero; i < ns; i++ {
		p := fmt.Sprintf("signer_%d_", i)
		row := layoutSignerRow{Key: r.FormValue(p + "key"), Role: strings.TrimSpace(r.FormValue(p + "role")), Color: r.FormValue(p + "color")}
		if row.Role == "" && !used[row.Key] {
			continue
		}
		pm.Signers = append(pm.Signers, row)
		if row.Role == "" {
			failRow(invalidInput("validation_failed", "Give every signer with fields a role label, like Client.", "signers"))
		}
		l.Signers = append(l.Signers, LayoutSigner{Key: row.Key, Role: row.Role, Color: row.Color})
	}
	return l, pm, firstErr
}

func (s *Server) placePost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	f, err := s.placeFile(ctx, v, r)
	if err != nil {
		return "", nil, err
	}
	l, pm, err := layoutOf(r)
	if err == nil {
		_, err = s.SaveLayout(ctx, v, f.ID, l)
	}
	if err != nil {
		pm.File, pm.Error = f, asAppError(err).Message
		if derr := s.drawPages(ctx, v, f, &pm, r.FormValue("render")); derr != nil {
			return "", nil, derr
		}
		return "place", s.placeData(v, pm), nil
	}
	return "message", data{"Title": "Place fields", "Message": "The fields are saved on " + f.Name + ". A new version of this file uses them too.",
		"Links": []pageLink{{Label: "Send this file", Href: "sign" + q(v, "file_id", f.ID)}, {Label: "Change the fields", Href: "place" + q(v, "file_id", f.ID)}}}, nil
}

// pageLink is a link on a result page.
type pageLink struct{ Label, Href string }

// pageImage serves one page picture of a PDF the viewer opened on the placement screen.
// The viewer must still read the file: the core is asked again on every picture.
func (s *Server) pageImage(w http.ResponseWriter, r *http.Request) {
	v, err := s.viewer(r)
	if err != nil || !v.canEdit() {
		http.NotFound(w, r)
		return
	}
	p, ok := s.pages.get(r.FormValue("render"), v.UserID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if _, err := s.core.GetFileInfo(r.Context(), v.auth(), p.file); err != nil {
		http.NotFound(w, r)
		return
	}
	page := atoi(r.FormValue("page"))
	if page < one || page > len(p.pages) {
		http.NotFound(w, r)
		return
	}
	b, err := s.pages.image(r.Context(), p, page)
	if err != nil {
		s.c.Logf("lawpay-docuseal: page picture: %v", err)
		http.Error(w, "The page can't be drawn.", http.StatusUnprocessableEntity)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// FilePages reads the page sizes of a matter PDF (or a DOCX's PDF preview), for an agent
// placing fields by API.
func (s *Server) FilePages(ctx context.Context, v viewer, file string) ([]pageSize, error) {
	if !v.canEdit() {
		return nil, errForbidden
	}
	f, err := s.core.GetFileInfo(ctx, v.auth(), file)
	if err != nil {
		return nil, notFoundAs(err)
	}
	if k := f.Kind(); k != "pdf" && k != "docx" {
		return nil, invalidInput("file_not_signable", "Only a PDF or DOCX has pages to place fields on.", "file_id")
	}
	pdf, note, err := s.placePDF(ctx, v, f)
	if err != nil {
		return nil, err
	}
	if pdf == nil {
		return nil, invalidInput("no_preview", note, "file_id")
	}
	ps, err := pageSizes(ctx, pdf)
	if err != nil {
		return nil, invalidInput("file_not_signable", "The file's pages can't be read.", "file_id")
	}
	return ps, nil
}

// ---- requests: the list and the status page ----

type requestLine struct {
	Request
	MatterName, Link, Signed, Sent string
}

func dateOf(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("Jan 2, 2006")
}

// requestStatuses are the status filter's choices.
var requestStatuses = []choice{{Value: "", Label: "Any status"}, {Value: "sent", Label: "Awaiting signatures"},
	{Value: "partially_signed", Label: "Partly signed"}, {Value: "completed", Label: "Completed"}, {Value: "declined", Label: "Declined"},
	{Value: "pending", Label: "Send pending"}, {Value: "expired", Label: "Expired"}, {Value: "voided", Label: "Voided"}, {Value: "error", Label: "Error"}}

func (s *Server) requestsPage(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	if id := r.FormValue("request_id"); id != "" {
		// A notification links the tab with the request to open.
		return s.requestScreen(ctx, v, id, "", "")
	}
	onMatter := strings.HasPrefix(r.URL.Path, "/matter/")
	matter := ""
	if onMatter {
		matter = matterOf(v, r)
		if _, err := s.core.GetMatter(ctx, v.auth(), matter); err != nil {
			return "", nil, notFoundAs(err)
		}
	}
	status := r.FormValue("status")
	gs, err := s.Requests(ctx, v, matter, status)
	if err != nil {
		return "", nil, err
	}
	matters := map[string]string{}
	var lines []requestLine
	for _, g := range gs {
		if _, ok := matters[g.MatterID]; !ok && !onMatter {
			if m, err := s.core.GetMatter(ctx, v.auth(), g.MatterID); err == nil {
				matters[g.MatterID] = m.Name
			}
		}
		signed := zero
		for _, sg := range g.Signers {
			if sg.Status == "signed" {
				signed++
			}
		}
		lines = append(lines, requestLine{Request: g, MatterName: matters[g.MatterID], Link: "request" + q(v, "request_id", g.ID),
			Signed: fmt.Sprintf("%d of %d", signed, len(g.Signers)), Sent: dateOf(g.SentAt)})
	}
	statuses := make([]choice, len(requestStatuses))
	for i, c := range requestStatuses {
		statuses[i] = choice{Value: c.Value, Label: c.Label, Selected: c.Value == status}
	}
	return "requests", data{"Title": "Signature requests", "Lines": lines, "OnMatter": onMatter, "Statuses": statuses,
		"CanSend": onMatter && v.canEdit()}, nil
}

// requestPage is one request's status: each signer's state, with resend and void.
func (s *Server) requestPage(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	return s.requestScreen(ctx, v, r.FormValue("request_id"), "", "")
}

func (s *Server) requestScreen(ctx context.Context, v viewer, id, voidErr, reason string) (string, data, error) {
	g, err := s.GetRequest(ctx, v.actor(), id)
	if err != nil {
		return "", nil, err
	}
	if m := v.Matter(); m != "" && g.MatterID != m {
		return "", nil, errNotFound
	}
	matterName := ""
	if m, err := s.core.GetMatter(ctx, v.auth(), g.MatterID); err == nil {
		matterName = m.Name
	}
	names := s.names(ctx, v, g.Signers)
	type signerView struct {
		RequestSigner
		Name, Ways, State, Signed, Sent, Next string
		CanResend                             bool
	}
	open := g.Kind == "document" && g.State == "sent" && v.canEdit()
	var signers []signerView
	for _, sg := range g.Signers {
		signed := dateOf(sg.SignedAt)
		if sg.Status == "declined" {
			signed = dateOf(sg.DeclinedAt)
		}
		signers = append(signers, signerView{RequestSigner: sg, Name: names[sg.ID], Ways: waysLabel(sg.DeliverBy), State: signerLabel(sg),
			Signed: signed, Sent: dateOf(sg.SentAt), Next: dateOf(sg.NextReminder), CanResend: open && sg.Status == "sent"})
	}
	type fileView struct{ Label, Name, Href string }
	var files []fileView
	for _, f := range []struct{ label, id string }{{"Sent for signature", g.FileID}, {"Signed copy", g.ExecutedFileID}, {"Audit trail", g.AuditFileID}} {
		if n := s.fileName(ctx, v, f.id); n != "" {
			files = append(files, fileView{Label: f.label, Name: n, Href: "/files/" + url.PathEscape(f.id)})
		}
	}
	return "request", data{"Title": g.Title, "Request": g, "MatterName": matterName, "Signers": signers, "Files": files,
		"HasFiles": len(files) > zero, "CanVoid": open || (g.Kind == "document" && g.State == "pending" && v.canEdit()), "VoidError": voidErr, "Reason": reason, "Sent": dateOf(g.SentAt), "Expires": dateOf(g.ExpiresAt),
		"Completed": dateOf(g.CompletedAt), "Order": map[string]string{orderInOrder: "In order", orderAllAtOnce: "All at once"}[g.Order],
		"FeeAgreement": g.Kind == "fee_agreement", "Back": "requests" + q(v)}, nil
}

func (s *Server) resendRequestPost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	id, signer := r.FormValue("request_id"), r.FormValue("signer_id")
	back := "request" + q(v, "request_id", id)
	g, err := s.ResendSigner(ctx, v.actor(), id, signer)
	if err != nil {
		return "", data{"Back": back}, err
	}
	name := "the signer"
	for _, sg := range g.Signers {
		if sg.ID == signer {
			name = s.names(ctx, v, []RequestSigner{sg})[sg.ID]
		}
	}
	return "message", data{"Title": g.Title, "Message": "The signing link went to " + name + ".", "Back": back}, nil
}

func (s *Server) voidRequestPost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	id, reason := r.FormValue("request_id"), strings.TrimSpace(r.FormValue("reason"))
	back := "request" + q(v, "request_id", id)
	if reason == "" {
		return s.requestScreen(ctx, v, id, "Give a reason. The signers don't see it; it goes on the matter's timeline.", "")
	}
	g, err := s.VoidRequest(ctx, v.actor(), id, reason)
	if err != nil {
		ae := asAppError(err)
		if ae.Status == http.StatusUnprocessableEntity || ae.Status == http.StatusConflict {
			return s.requestScreen(ctx, v, id, ae.Message, reason)
		}
		return "", data{"Back": back}, err
	}
	return "message", data{"Title": g.Title, "Message": "Voided. The signing links no longer work.", "Back": back}, nil
}

// ---- template mapping (PRD 11.3) ----

func (s *Server) templatesPage(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	if !v.admin() {
		return "message", data{"Title": "DocuSeal templates", "Message": "Only an admin can map DocuSeal templates."}, nil
	}
	ts, err := s.Templates(ctx, v)
	if err != nil {
		return "", nil, err
	}
	type row struct {
		Name, Mapped, Link string
		Roles              string
	}
	var rows []row
	for _, t := range ts {
		mapped := "Not mapped"
		if t.Map != nil {
			mapped = "Mapped as " + t.Map.Name
			if !t.Map.Active {
				mapped += " (turned off)"
			}
		}
		rows = append(rows, row{Name: t.Name, Mapped: mapped, Roles: strings.Join(t.Roles, ", "),
			Link: "template" + q(v, "docuseal_template_id", strconv.FormatInt(t.ID, decimalBase))})
	}
	return "templates", data{"Title": "DocuSeal templates", "Rows": rows}, nil
}

// signerTypes are the signer types a DocuSeal role maps to.
var signerTypes = []choice{{Value: kindClient, Label: "The client"}, {Value: kindOther, Label: "Another contact on the matter"},
	{Value: kindFirm, Label: "A firm user"}}

// tokenLabels are the matter values a template field can be filled with.
var tokenLabels = map[string]string{"matter_number": "Matter number", "matter_name": "Matter name", "matter_case_number": "Court case number",
	"client_full_name": "Client full name", "client_first_name": "Client first name", "client_last_name": "Client last name",
	"client_address_line_1": "Client address line 1", "client_address_line_2": "Client address line 2", "client_city": "Client city",
	"client_state": "Client state", "client_zip": "Client ZIP code", "firm_name": "Firm name", "attorney_name": "Responsible attorney",
	"today_long": "Today's date"}

func (s *Server) templatePage(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	return s.templateScreen(ctx, v, r, nil)
}

func (s *Server) templateScreen(ctx context.Context, v viewer, r *http.Request, failed error) (string, data, error) {
	if !v.admin() {
		return "message", data{"Title": "DocuSeal templates", "Message": "Only an admin can map DocuSeal templates."}, nil
	}
	id := atoi64(r.FormValue("docuseal_template_id"))
	ts, err := s.Templates(ctx, v)
	if err != nil {
		return "", nil, err
	}
	var t *TemplateRow
	for i := range ts {
		if ts[i].ID == id {
			t = &ts[i]
		}
	}
	if t == nil {
		return "", nil, errNotFound
	}
	tm := TemplateMap{Name: t.Name, Active: true}
	if t.Map != nil {
		tm = *t.Map
	}
	if failed != nil {
		tm = TemplateMap{Name: r.FormValue("name"), Active: r.FormValue("active") == "true", PracticeAreaIDs: r.Form["practice_area_id"]}
		for i := range t.Roles {
			tm.RoleMap = append(tm.RoleMap, RoleMapEntry{Role: r.FormValue(fmt.Sprintf("role_%d", i)), SignerType: r.FormValue(fmt.Sprintf("role_%d_type", i))})
		}
		for i := range t.Fields {
			tm.FieldMap = append(tm.FieldMap, FieldMapEntry{Field: r.FormValue(fmt.Sprintf("field_%d", i)), Token: r.FormValue(fmt.Sprintf("field_%d_token", i))})
		}
	}
	roleType := map[string]string{}
	for _, rm := range tm.RoleMap {
		roleType[rm.Role] = rm.SignerType
	}
	fieldToken := map[string]string{}
	for _, fm := range tm.FieldMap {
		fieldToken[fm.Field] = fm.Token
	}
	type roleRow struct {
		Index int
		Role  string
		Types []choice
	}
	var roles []roleRow
	for i, role := range t.Roles {
		sel := roleType[role]
		if sel == "" {
			sel = kindOther
			if strings.EqualFold(role, "client") {
				sel = kindClient
			} else if strings.EqualFold(role, "firm") || strings.EqualFold(role, "attorney") {
				sel = kindFirm
			}
		}
		types := make([]choice, len(signerTypes))
		for j, c := range signerTypes {
			types[j] = choice{Value: c.Value, Label: c.Label, Selected: c.Value == sel}
		}
		roles = append(roles, roleRow{Index: i, Role: role, Types: types})
	}
	tokens := make([]string, zero, len(mapTokens))
	tokens = append(tokens, mapTokens...)
	sort.SliceStable(tokens, func(i, j int) bool { return tokenLabels[tokens[i]] < tokenLabels[tokens[j]] })
	type fieldRow struct {
		Index             int
		Field, Type, Role string
		Tokens            []choice
	}
	var fields []fieldRow
	for i, fld := range t.Fields {
		sel := fieldToken[fld.Name]
		cs := []choice{{Value: "", Label: "Leave for the signer", Selected: sel == ""}}
		for _, tok := range tokens {
			cs = append(cs, choice{Value: tok, Label: tokenLabels[tok], Selected: tok == sel})
		}
		fields = append(fields, fieldRow{Index: i, Field: fld.Name, Type: fld.Type, Role: fld.Role, Tokens: cs})
	}
	type areaRow struct {
		ID, Name string
		Checked  bool
	}
	var areas []areaRow
	areasNote := ""
	list, aerr := s.core.PracticeAreas(ctx, v.auth())
	if aerr != nil {
		areasNote = "The practice areas can't be listed until an admin allows the module to read firm settings (settings:read). The template shows on every matter until then."
	}
	for _, a := range list {
		if a.Active || has(tm.PracticeAreaIDs, a.ID) {
			areas = append(areas, areaRow{ID: a.ID, Name: a.Name, Checked: has(tm.PracticeAreaIDs, a.ID)})
		}
	}
	d := data{"Title": "Map " + t.Name, "Template": t, "Map": tm, "Roles": roles, "Fields": fields, "Areas": areas, "AreasNote": areasNote,
		"Back": "templates" + q(v), "RoleCount": len(t.Roles), "FieldCount": len(t.Fields)}
	if aerr != nil {
		// Keep the saved areas as they are when they can't be listed.
		d["KeepAreas"] = tm.PracticeAreaIDs
	}
	if failed != nil {
		d["Error"] = asAppError(failed).Message
	}
	return "template", d, nil
}

func (s *Server) templatePost(ctx context.Context, v viewer, r *http.Request) (string, data, error) {
	if !v.admin() {
		return "", nil, errForbidden
	}
	in := TemplateMapInput{DocuSealTemplateID: atoi64(r.FormValue("docuseal_template_id")), Name: strings.TrimSpace(r.FormValue("name")),
		PracticeAreaIDs: r.Form["practice_area_id"]}
	active := r.FormValue("active") == "true"
	in.Active = &active
	if in.PracticeAreaIDs == nil {
		in.PracticeAreaIDs = []string{}
	}
	for i := zero; i < atoi(r.FormValue("role_count")); i++ {
		in.RoleMap = append(in.RoleMap, RoleMapEntry{Role: r.FormValue(fmt.Sprintf("role_%d", i)), SignerType: r.FormValue(fmt.Sprintf("role_%d_type", i))})
	}
	for i := zero; i < atoi(r.FormValue("field_count")); i++ {
		if tok := r.FormValue(fmt.Sprintf("field_%d_token", i)); tok != "" {
			in.FieldMap = append(in.FieldMap, FieldMapEntry{Field: r.FormValue(fmt.Sprintf("field_%d", i)), Token: tok})
		}
	}
	tm, err := s.SaveTemplateMap(ctx, v, in)
	if err != nil {
		if ae := asAppError(err); ae.Status == http.StatusUnprocessableEntity {
			return s.templateScreen(ctx, v, r, err)
		}
		return "", data{"Back": "templates" + q(v)}, err
	}
	msg := "Saved. Staff can now send " + tm.Name + " from a matter."
	if !tm.Active {
		msg = "Saved. " + tm.Name + " is turned off, so staff can't send it."
	}
	return "message", data{"Title": "DocuSeal templates", "Message": msg, "Links": []pageLink{{Label: "Back to the templates", Href: "templates" + q(v)},
		{Label: "Change this map", Href: "template" + q(v, "docuseal_template_id", strconv.FormatInt(tm.DocuSealTemplateID, decimalBase))}}}, nil
}
