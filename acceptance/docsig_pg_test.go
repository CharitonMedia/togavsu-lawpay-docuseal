package acceptance

import (
	"crypto/ed25519"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	matterclock "github.com/CharitonMedia/togavsu/examples/matter-clock"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"

	lawpaydocuseal "github.com/CharitonMedia/togavsu-lawpay-docuseal"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/fake"
)

// Signing any document (PRD 11) on the real core, with the HTTP DocuSeal fake reached
// through the module's live adapter, a texting fixture that provides sms.send.v1 (PRD
// 8.3) and a consumer fixture that calls signature.request.v1. One test per criterion,
// TestCoreModSigNN.

const (
	textingID  = "synthetic-texting"
	consumerID = "synthetic-intake"
	sigPDF     = "%PDF-1.4\n% synthetic engagement letter for Sample v. Placeholder\n%%EOF\n"
	taggedPDF  = "%PDF-1.4\n% synthetic letter {{Signature;role=Client}}\n%%EOF\n"
)

type docOpts struct {
	edition           string
	declineEditor     bool
	texting           bool
	consumer          bool
	maxOpenConns      int
	afterCoreCall     func(*http.Request, *http.Response) error
	afterDocuSealCall func(*http.Request, *http.Response) error
	lockConnector     func(*sql.DB) driver.Connector
	wrapDB            func(*sql.DB) *sql.DB
	failArchive       bool
}

// textCall is one sms.send.v1 call the texting fixture took.
type textCall struct {
	Consumer string
	Input    map[string]any
}

type docEnv struct {
	*coreEnv
	opts         docOpts
	moduleDB     *sql.DB
	moduleConfig lawpaydocuseal.Config

	dsMu sync.Mutex
	dss  *fake.DocuSealServer
	// hold, when set, runs before a call to the core or DocuSeal.
	hold func(*http.Request)

	smsMu    sync.Mutex
	texts    []textCall
	optedOut map[string]bool
	events   []map[string]any

	// avery is the client contact (the portal login's contact) and taylor a second
	// contact on the matter; riley is a staff user.
	avery, taylor, riley string
}

func (d *docEnv) docuseal() *fake.DocuSealServer {
	d.dsMu.Lock()
	defer d.dsMu.Unlock()
	return d.dss
}

func (d *docEnv) setHold(f func(*http.Request)) {
	d.dsMu.Lock()
	defer d.dsMu.Unlock()
	d.hold = f
}

func (d *docEnv) holdFor() func(*http.Request) {
	d.dsMu.Lock()
	defer d.dsMu.Unlock()
	return d.hold
}

// routeTransport sends the module's calls to the core or the DocuSeal fake and refuses
// every other host, so no test reaches the network.
type routeTransport struct{ d *docEnv }

func (r routeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if hold := r.d.holdFor(); hold != nil {
		hold(req)
	}
	if strings.HasPrefix(req.URL.String(), r.d.tr.base) {
		response, err := r.d.tr.RoundTrip(req)
		if err == nil && r.d.opts.afterCoreCall != nil {
			if err := r.d.opts.afterCoreCall(req, response); err != nil {
				_ = response.Body.Close()
				return nil, err
			}
		}
		return response, err
	}
	if req.URL.Hostname() == fake.Host {
		if r.d.opts.failArchive && req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, "/api/submissions/") {
			return &http.Response{StatusCode: http.StatusUnprocessableEntity, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"message":"synthetic DocuSeal archive refusal"}`)), Request: req}, nil
		}
		if ds := r.d.docuseal(); ds != nil {
			response, err := ds.Transport().RoundTrip(req)
			if err == nil && r.d.opts.afterDocuSealCall != nil {
				if err := r.d.opts.afterDocuSealCall(req, response); err != nil {
					_ = response.Body.Close()
					return nil, err
				}
			}
			return response, err
		}
	}
	if req.Body != nil {
		req.Body.Close()
	}
	return nil, errors.New("test transport: refused a request to " + req.URL.Host)
}

// installFixture installs a small module built on the matter-clock sample with scopes and
// a manifest tail (provides or consumes).
func installFixture(t *testing.T, c *coretest.Core, id string, scopes []string, tail string) {
	t.Helper()
	files, err := matterclock.Files()
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(files[modulekit.ManifestFile]), "id: matter-clock", "id: "+id, 1)
	text = strings.Replace(text, "name: Matter Clock", "name: "+id, 1)
	perms := "permissions:\n"
	for _, s := range scopes {
		perms += "  - scope: " + s + "\n    reason: Synthetic acceptance permission.\n"
	}
	text = strings.Replace(text, "permissions:\n", perms, 1)
	files[modulekit.ManifestFile] = []byte(text + "\n" + tail)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := modulekit.Build(priv, files)
	if err != nil {
		t.Fatal(err)
	}
	c.TrustKey(id, pub)
	c.Install(signed)
	c.ApproveAll(id)
}

func newDocEnv(t *testing.T, o docOpts) *docEnv {
	t.Helper()
	if o.edition == "" {
		o.edition = "free"
	}
	c := coretest.New(t)
	e := &coreEnv{t: t, ctx: t.Context(), c: c, clock: &testClock{t: time.Now().UTC().Truncate(time.Second)}, logs: &logBuf{},
		tr: &coreTransport{base: c.URL}, tokens: map[string]string{}, matter: c.Open, client: c.ClientContact}
	d := &docEnv{coreEnv: e, opts: o, optedOut: map[string]bool{}}
	c.Serve(modID, func(m coretest.Module) http.Handler {
		db := m.DB
		if o.wrapDB != nil {
			db = o.wrapDB(db)
		}
		if o.maxOpenConns > 0 {
			db.SetMaxOpenConns(o.maxOpenConns)
		}
		cfg := lawpaydocuseal.Config{Core: m.CoreURL, Token: m.Token, WebhookSecret: m.WebhookSecret, DB: db,
			HTTP: &http.Client{Transport: routeTransport{d}}, Clock: e.clock, SkewSeconds: 300, Logf: e.logs.Logf}
		if o.lockConnector != nil {
			cfg.RequestLockConnector = o.lockConnector(m.DB)
		} else if o.wrapDB != nil {
			cfg.RequestLockConnector = requestFaults(t, t.Context(), m.DB, requestDBFault{})
		}
		srv := lawpaydocuseal.New(cfg)
		if err := srv.StartRequestClaims(requestTestContext(t)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.CloseRequestClaims)
		e.mu.Lock()
		e.srv = srv
		d.moduleDB = db
		d.moduleConfig = cfg
		e.mu.Unlock()
		return srv.Handler()
	})
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signed, _, err := lawpaydocuseal.Build(priv)
	if err != nil {
		t.Fatal(err)
	}
	c.TrustKey("DocuSeal signing test key", pub)
	c.Install(signed)
	if o.declineEditor {
		// Every requested permission is decided at once: editor:run declined, the rest
		// approved.
		var decisions []map[string]string
		for _, it := range c.Admin.Must(http.StatusOK, http.MethodGet, "/api/v1/modules/"+modID, nil).JSON["permissions"].([]any) {
			scope := fmt.Sprint(it.(map[string]any)["scope"])
			decision := "approve"
			if scope == "editor:run" {
				decision = "decline"
			}
			decisions = append(decisions, map[string]string{"scope": scope, "decision": decision})
		}
		c.Admin.Must(http.StatusOK, http.MethodPost, "/api/v1/modules/"+modID+"/permissions", map[string]any{"decisions": decisions})
	} else {
		c.ApproveAll(modID)
	}
	e.mdb = c.ModuleDB(modID)
	if o.texting {
		c.Handle(textingID, http.HandlerFunc(d.texting))
		installFixture(t, c, textingID, []string{"contracts:provide"},
			"provides:\n  - contract: sms.send.v1\n    operations:\n      - name: send\n        path: /send\n")
		c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/modules/contract-links", map[string]any{"contract": "sms.send.v1",
			"provider_id": textingID, "consumer_id": modID})
	}
	if o.consumer {
		c.Serve(consumerID, func(m coretest.Module) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, body, err := coretest.ReadDelivery(m, r)
				if err != nil {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				var v map[string]any
				if json.Unmarshal(body, &v) == nil && v["contract"] == "signature.request.v1" {
					d.smsMu.Lock()
					d.events = append(d.events, v)
					d.smsMu.Unlock()
				}
				w.WriteHeader(http.StatusNoContent)
			})
		})
		installFixture(t, c, consumerID, []string{"contracts:call"}, "consumes:\n  - contract: signature.request.v1\n")
		c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/modules/contract-links", map[string]any{"contract": "signature.request.v1",
			"provider_id": modID, "consumer_id": consumerID})
	}
	e.configure()
	ds := fake.NewDocuSealServer(e.secrets["docuseal_api_key"])
	ds.Pro = o.edition == "pro"
	t.Cleanup(ds.Close)
	d.dsMu.Lock()
	d.dss = ds
	d.dsMu.Unlock()
	e.setting("docuseal_base_url", ds.BaseURL())
	e.setting("docuseal_edition", o.edition)
	d.people()
	return d
}

// people names the synthetic parties: the portal client becomes Avery Sample on matter
// Sample v. Placeholder, Taylor Placeholder is a second contact on it with an email and a
// mobile number, and Riley Placeholder is a staff user.
func (d *docEnv) people() {
	t := d.t
	a := d.c.Admin
	a.Must(http.StatusOK, http.MethodPatch, "/api/v1/contacts/"+d.client, map[string]any{"given_name": "Avery", "family_name": "Sample"})
	a.Must(http.StatusOK, http.MethodPatch, "/api/v1/matters/"+d.matter, map[string]any{"name": "Sample v. Placeholder"})
	d.avery = d.client
	d.taylor = d.contact(a, d.matter, "Taylor", "Placeholder", "taylor@example.test", "+12175550143", "opposing party")
	r := a.Must(http.StatusCreated, http.MethodPost, "/api/v1/users", map[string]any{"name": "Riley Placeholder", "email": "riley@firm.example",
		"roles": []string{"staff"}, "password": "synthetic-staff-password-" + randHex()})
	d.riley = jsonStr(t, r.JSON, "id")
}

// contact adds a person to matter with an email and a mobile number.
func (d *docEnv) contact(who *coretest.User, matter, given, family, email, phone, role string) string {
	d.t.Helper()
	id := jsonStr(d.t, who.Must(http.StatusCreated, http.MethodPost, "/api/v1/contacts", map[string]any{"kind": "person", "given_name": given,
		"family_name": family}).JSON, "id")
	if email != "" {
		who.Must(http.StatusCreated, http.MethodPost, "/api/v1/contact-emails", map[string]any{"contact_id": id, "label": "home", "email": email, "primary": true})
	}
	if phone != "" {
		who.Must(http.StatusCreated, http.MethodPost, "/api/v1/contact-phones", map[string]any{"contact_id": id, "label": "mobile", "phone": phone, "primary": true})
	}
	who.Must(http.StatusCreated, http.MethodPost, "/api/v1/matter-parties", map[string]any{"matter_id": matter, "contact_id": id, "role": role})
	return id
}

// texting is the sms.send.v1 fixture: it takes {request_id, input} and answers the
// contract's envelope, refusing a contact who opted out and a to_e164 that isn't one of
// the contact's saved phone numbers (not_contact_number).
func (d *docEnv) texting(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var env struct {
		Input map[string]any `json:"input"`
	}
	_ = json.Unmarshal(body, &env)
	d.smsMu.Lock()
	d.texts = append(d.texts, textCall{Consumer: r.Header.Get("X-Togavsu-Contract-Consumer"), Input: env.Input})
	out := d.optedOut[fmt.Sprint(env.Input["contact_id"])]
	d.smsMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if out {
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"opted_out","message":"The contact replied STOP."}}`))
		return
	}
	if to, ok := env.Input["to_e164"].(string); ok && !d.savedNumber(fmt.Sprint(env.Input["contact_id"]), to) {
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"not_contact_number","message":"That number isn't one of the contact's saved phone numbers."}}`))
		return
	}
	_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":"synthetic-text","status":"queued"}}`))
}

// savedNumber reports whether phone is one of contact's current phone numbers in the core.
func (d *docEnv) savedNumber(contact, phone string) bool {
	r := d.c.Admin.Do(http.MethodGet, "/api/v1/contact-phones?contact_id="+url.QueryEscape(contact), nil)
	rows, _ := r.JSON["data"].([]any)
	for _, it := range rows {
		row, _ := it.(map[string]any)
		if to, _ := row["effective_to"].(string); to == "" && row["e164"] == phone {
			return true
		}
	}
	return false
}

func (d *docEnv) textsTo(contact string) []textCall {
	d.smsMu.Lock()
	defer d.smsMu.Unlock()
	var out []textCall
	for _, c := range d.texts {
		if c.Input["contact_id"] == contact {
			out = append(out, c)
		}
	}
	return out
}

func (d *docEnv) consumerEvents(action string) []map[string]any {
	d.smsMu.Lock()
	defer d.smsMu.Unlock()
	var out []map[string]any
	for _, v := range d.events {
		if v["action"] == action {
			out = append(out, v)
		}
	}
	return out
}

// upload files data on matter as who and returns the core file id.
func (d *docEnv) upload(who *coretest.User, matter, name, media string, data []byte) string {
	d.t.Helper()
	id := d.stageFile(who, matter, name, media, data)
	return jsonStr(d.t, who.Must(http.StatusCreated, http.MethodPost, "/api/v1/files", map[string]any{"upload_id": id}).JSON, "id")
}

func (d *docEnv) stageFile(who *coretest.User, matter, name, media string, data []byte) string {
	d.t.Helper()
	up := who.Must(http.StatusCreated, http.MethodPost, "/api/v1/file-uploads", map[string]any{"file_name": name, "matter_id": matter,
		"size_bytes": len(data), "media_type": media})
	id := jsonStr(d.t, up.JSON, "id")
	chunk := who.Raw(http.MethodPut, "/api/v1/file-uploads/"+id, data, "Content-Type", "application/octet-stream", "Content-Range",
		fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
	if chunk.Code != http.StatusOK {
		d.t.Fatalf("upload chunk: %d %s", chunk.Code, chunk.Body)
	}
	who.Must(http.StatusOK, http.MethodPost, "/api/v1/file-uploads/"+id+"/complete", map[string]any{})
	return id
}

// template adds an engagement letter template to the fake and maps it as the admin.
func (d *docEnv) template() (int64, string) {
	d.t.Helper()
	id := d.docuseal().AddTemplate("Engagement letter", []string{"Client", "Firm"}, []adapters.TemplateField{
		{Name: "Client name", Type: "text", Role: "Client"}, {Name: "Client signature", Type: "signature", Role: "Client"},
		{Name: "Firm signature", Type: "signature", Role: "Firm"}})
	r := d.api(http.MethodPost, "/api/template-maps", coretest.Admin, map[string]any{"docuseal_template_id": id, "name": "Engagement letter",
		"practice_area_ids": []string{d.c.PracticeArea}, "role_map": []map[string]string{{"role": "Client", "signer_type": "client"},
			{"role": "Firm", "signer_type": "firm"}}, "field_map": []map[string]string{{"field": "Client name", "token": "client_full_name"}}})
	if r.status != http.StatusOK {
		d.t.Fatalf("template map: %d %s", r.status, r.body)
	}
	return id, r.str(d.t, "id")
}

// sendDoc sends body as staff and fails unless it is created.
func (d *docEnv) sendDoc(body map[string]any) map[string]any {
	d.t.Helper()
	if _, ok := body["matter_id"]; !ok {
		body["matter_id"] = d.matter
	}
	r := d.api(http.MethodPost, "/api/requests", coretest.Staff, body)
	if r.status != http.StatusCreated {
		d.t.Fatalf("send: %d %s", r.status, r.body)
	}
	return r.json(d.t)
}

func (d *docEnv) request(id string) map[string]any {
	d.t.Helper()
	r := d.api(http.MethodGet, "/api/requests/"+id, coretest.Staff, nil)
	if r.status != http.StatusOK {
		d.t.Fatalf("request %s: %d %s", id, r.status, r.body)
	}
	return r.json(d.t)
}

// signer is the request's signer with role.
func signer(t *testing.T, g map[string]any, role string) map[string]any {
	t.Helper()
	for _, it := range g["signers"].([]any) {
		s := it.(map[string]any)
		if s["role"] == role {
			return s
		}
	}
	t.Fatalf("no %s signer in %+v", role, g)
	return nil
}

func (d *docEnv) hook(body []byte) {
	d.t.Helper()
	if body == nil {
		d.t.Fatal("no webhook body")
	}
	if r := d.dsHook(body); r.status/100 != 2 {
		d.t.Fatalf("webhook: %d %s", r.status, r.body)
	}
}

// sent counts the deliveries of purpose that went to signer by channel.
func (d *docEnv) sent(signerID, channel, purpose string) int {
	d.t.Helper()
	return d.count(`SELECT count(*) FROM signer_deliveries WHERE signer_id = $1 AND channel = $2 AND purpose = $3 AND status = 'sent'`,
		signerID, channel, purpose)
}

func (d *docEnv) sweep() {
	d.t.Helper()
	if _, err := d.server().Sweep(d.ctx); err != nil {
		d.t.Fatalf("sweep: %v", err)
	}
}

func (d *docEnv) timelineCount(matter, action string) int {
	n := 0
	for _, ev := range d.timeline(matter) {
		if a, _ := ev["action"].(string); strings.HasSuffix(a, action) {
			n++
		}
	}
	return n
}

// placed is a field placement for the send body.
func placed(signer, kind string, page int, x, y float64) map[string]any {
	return map[string]any{"signer": signer, "type": kind, "page": page, "x": x, "y": y, "w": 0.2, "h": 0.05}
}

// MOD-SIG-01: on the free edition a mapped template goes to Avery Sample and Riley
// Placeholder with client_full_name prefilled, and sending any file answers the Pro
// message.
func TestCoreModSig01(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "free"})
	tplID, mapID := d.template()
	opts := d.api(http.MethodGet, "/api/send-options?matter_id="+d.matter, coretest.Staff, nil).json(t)
	if opts["can_send_any_file"] != false || opts["pro_message"] != "Sending any file needs DocuSeal Pro. You can send a DocuSeal template instead." {
		t.Fatalf("options %+v", opts)
	}
	if tpls, _ := opts["templates"].([]any); len(tpls) != 1 {
		t.Fatalf("templates %+v", opts["templates"])
	}
	g := d.sendDoc(map[string]any{"template_map_id": mapID, "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery}, {"role": "Firm", "user_id": d.riley}}})
	sub := d.docuseal().Last()
	if sub.TemplateID != tplID || len(sub.Submitters) != 2 || g["source"] != "template" || g["state"] != "sent" {
		t.Fatalf("submission %+v request %+v", sub, g)
	}
	for _, s := range sub.Submitters {
		switch s.Role {
		case "Client":
			if s.Name != "Avery Sample" || s.Values["Client name"] != "Avery Sample" {
				t.Fatalf("client submitter %+v", s)
			}
		case "Firm":
			if s.Name != "Riley Placeholder" || s.Email != "riley@firm.example" || len(s.Values) != 0 {
				t.Fatalf("firm submitter %+v", s)
			}
		}
	}
	// send_email false: the firm sends every link itself.
	for _, role := range []string{"Client", "Firm"} {
		if d.sent(jsonStr(t, signer(t, g, role), "id"), "email", "link") != 1 {
			t.Fatalf("%s link email not sent", role)
		}
	}
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	r := d.api(http.MethodPost, "/api/requests", coretest.Staff, map[string]any{"matter_id": d.matter, "file_id": pdf, "signers": []map[string]any{
		{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
	if r.status != http.StatusUnprocessableEntity || r.str(t, "code") != "needs_pro" ||
		!strings.Contains(string(r.body), "Sending any file needs DocuSeal Pro. You can send a DocuSeal template instead.") {
		t.Fatalf("any file on free: %d %s", r.status, r.body)
	}
	if len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions/pdf")) != 0 {
		t.Fatal("free edition called /submissions/pdf")
	}
}

// MOD-SIG-02 (backend): on pro a PDF with fields placed for two contacts and a firm user
// goes through /submissions/pdf with each field on its page and position.
func TestCoreModSig02(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Settlement.pdf", "application/pdf", []byte(sigPDF))
	files := d.api(http.MethodGet, "/api/signable-files?matter_id="+d.matter, coretest.Staff, nil).json(t)
	if rows := list(files); len(rows) != 1 || rows[0]["id"] != pdf || rows[0]["kind"] != "pdf" {
		t.Fatalf("signable files %+v", files)
	}
	layout := map[string]any{"signers": []map[string]any{{"key": "s1", "role": "Client"}, {"key": "s2", "role": "Opposing party"},
		{"key": "s3", "role": "Firm"}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 2, 0.5, 0.7),
		placed("s3", "date_signed", 3, 0.25, 0.4)}}
	if r := d.api(http.MethodPut, "/api/layouts/"+pdf, coretest.Staff, layout); r.status != http.StatusOK {
		t.Fatalf("layout: %d %s", r.status, r.body)
	}
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Settlement agreement", "use_layout": true, "signers": []map[string]any{
		{"key": "s1", "role": "Client", "contact_id": d.avery}, {"key": "s2", "role": "Opposing party", "contact_id": d.taylor},
		{"key": "s3", "role": "Firm", "user_id": d.riley}}})
	if g["source"] != "pdf" || len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions/pdf")) != 1 {
		t.Fatalf("request %+v", g)
	}
	sub := d.docuseal().Last()
	if string(sub.File) != sigPDF || len(sub.Fields) != 3 || len(sub.Submitters) != 3 {
		t.Fatalf("submission %+v", sub)
	}
	want := map[string][3]float64{"Client": {1, 0.1, 0.8}, "Opposing party": {2, 0.5, 0.7}, "Firm": {3, 0.25, 0.4}}
	for _, f := range sub.Fields {
		role := fmt.Sprint(f["role"])
		area := f["areas"].([]any)[0].(map[string]any)
		w, ok := want[role]
		if !ok || fmt.Sprint(area["page"]) != fmt.Sprint(int(w[0])) || fmt.Sprint(area["x"]) != fmt.Sprint(w[1]) || fmt.Sprint(area["y"]) != fmt.Sprint(w[2]) {
			t.Fatalf("field %+v", f)
		}
		delete(want, role)
	}
	if role := fmt.Sprint(sub.Fields[2]["type"]); role != "date" {
		t.Fatalf("date_signed went as %s", role)
	}
}

// MOD-SIG-03: a DOCX is sent as its converted PDF; with editor:run declined DOCX files
// can't be picked and PDFs still send.
func TestCoreModSig03(t *testing.T) {
	t.Run("converted", func(t *testing.T) {
		d := newDocEnv(t, docOpts{edition: "pro"})
		converted := []byte("%PDF-1.4\n% synthetic converted engagement letter\n%%EOF\n")
		d.c.Converter.SetResult("pdf", converted)
		docx := d.upload(d.c.Staff, d.matter, "Letter.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			[]byte("synthetic docx body"))
		rows := list(d.api(http.MethodGet, "/api/signable-files?matter_id="+d.matter, coretest.Staff, nil).json(t))
		if len(rows) != 1 || rows[0]["kind"] != "docx" {
			t.Fatalf("signable %+v", rows)
		}
		g := d.sendDoc(map[string]any{"file_id": docx, "signers": []map[string]any{{"contact_id": d.avery}},
			"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
		if calls := d.c.Converter.Calls(); len(calls) != 1 || calls[0].To != "pdf" {
			t.Fatalf("converter %+v", calls)
		}
		if sub := d.docuseal().Last(); string(sub.File) != string(converted) || g["title"] != "Letter" || g["file_id"] != docx {
			t.Fatalf("sent %q request %+v", sub.File, g)
		}
	})
	t.Run("editor declined", func(t *testing.T) {
		d := newDocEnv(t, docOpts{edition: "pro", declineEditor: true})
		docx := d.upload(d.c.Staff, d.matter, "Letter.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			[]byte("synthetic docx body"))
		pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
		rows := list(d.api(http.MethodGet, "/api/signable-files?matter_id="+d.matter, coretest.Staff, nil).json(t))
		if len(rows) != 1 || rows[0]["id"] != pdf {
			t.Fatalf("signable with editor:run declined %+v", rows)
		}
		if o := d.api(http.MethodGet, "/api/send-options?matter_id="+d.matter, coretest.Staff, nil).json(t); o["editor_run"] != false {
			t.Fatalf("options %+v", o)
		}
		r := d.api(http.MethodPost, "/api/requests", coretest.Staff, map[string]any{"matter_id": d.matter, "file_id": docx,
			"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
		if r.status != http.StatusUnprocessableEntity || r.str(t, "code") != "file_not_signable" || len(d.c.Converter.Calls()) != 0 {
			t.Fatalf("docx without editor:run: %d %s", r.status, r.body)
		}
		d.sendDoc(map[string]any{"file_id": pdf, "signers": []map[string]any{{"contact_id": d.avery}},
			"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
	})
}

// MOD-SIG-04: in order the second signer gets the link only after the first signs; all at
// once everyone gets it at the send.
func TestCoreModSig04(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	signers := []map[string]any{{"role": "Client", "contact_id": d.avery, "order": 1}, {"role": "Opposing party", "contact_id": d.taylor, "order": 2}}
	fields := []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)}
	g := d.sendDoc(map[string]any{"file_id": pdf, "order": "in_order", "signers": signers, "fields": fields})
	first, second := jsonStr(t, signer(t, g, "Client"), "id"), jsonStr(t, signer(t, g, "Opposing party"), "id")
	if d.sent(first, "email", "link") != 1 || d.sent(second, "email", "link") != 0 || signer(t, g, "Opposing party")["status"] != "waiting" {
		t.Fatalf("in order at send: %+v", g)
	}
	sub := d.docuseal().Last()
	if sub.Order != "preserved" {
		t.Fatalf("order %q", sub.Order)
	}
	d.hook(d.docuseal().Sign(sub.ID, "Client", d.clock.Now()))
	if d.sent(second, "email", "link") != 1 {
		t.Fatal("second signer had no link after the first signed")
	}
	if g := d.request(jsonStr(t, g, "id")); g["status"] != "partially_signed" || signer(t, g, "Client")["status"] != "signed" {
		t.Fatalf("after first signed %+v", g)
	}

	all := d.sendDoc(map[string]any{"file_id": pdf, "order": "all_at_once", "signers": signers, "fields": fields})
	for _, role := range []string{"Client", "Opposing party"} {
		if d.sent(jsonStr(t, signer(t, all, role), "id"), "email", "link") != 1 {
			t.Fatalf("all at once: %s had no link at the send", role)
		}
	}
	if d.docuseal().Last().Order != "random" {
		t.Fatalf("all at once order %q", d.docuseal().Last().Order)
	}
}

// MOD-SIG-05: a signer set to text gets the link through sms.send.v1; an opted-out
// signer's text is refused, the sender sees why, and the email still goes.
func TestCoreModSig05(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	d.smsMu.Lock()
	d.optedOut[d.taylor] = true
	d.smsMu.Unlock()
	// A texted link opens in the client portal, so a signer set to text has portal access.
	d.portalAccess(d.taylor)
	g := d.sendDoc(map[string]any{"file_id": pdf, "order": "all_at_once", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"email", "text"}},
		{"role": "Opposing party", "contact_id": d.taylor, "deliver_by": []string{"email", "text"}}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)}})
	client, other := signer(t, g, "Client"), signer(t, g, "Opposing party")
	// The text carries the core's portal signing page for this request (CORE-42 kind
	// signature), never the DocuSeal link.
	texts := d.textsTo(d.avery)
	if len(texts) != 1 || texts[0].Consumer != modID || texts[0].Input["kind"] != "link_notice" || texts[0].Input["matter_id"] != d.matter ||
		!signingText(texts[0], jsonStr(t, g, "id")) {
		t.Fatalf("texts %+v", texts)
	}
	if d.sent(jsonStr(t, client, "id"), "text", "link") != 1 || client["delivery_note"] != nil {
		t.Fatalf("client %+v", client)
	}
	note, _ := other["delivery_note"].(string)
	if len(d.textsTo(d.taylor)) != 1 || d.sent(jsonStr(t, other, "id"), "email", "link") != 1 ||
		note != "The text wasn't sent: the signer opted out of texts. The email still went." {
		t.Fatalf("opted out signer %+v", other)
	}
	if d.count(`SELECT count(*) FROM signer_deliveries WHERE channel = 'text' AND status = 'refused' AND code = 'opted_out'`) != 1 {
		t.Fatal("refusal not recorded")
	}
}

// MOD-SIG-06: reminders go every 3 days, at most 3, and stop once the signer has signed.
func TestCoreModSig06(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "order": "all_at_once", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery}, {"role": "Opposing party", "contact_id": d.taylor}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)}})
	if rem := g["reminders"].(map[string]any); rem["every_days"] != 3.0 || rem["max"] != 3.0 {
		t.Fatalf("reminder defaults %+v", rem)
	}
	client, other := jsonStr(t, signer(t, g, "Client"), "id"), jsonStr(t, signer(t, g, "Opposing party"), "id")
	// Resend sends one signer the same link again and counts as no reminder.
	if r := d.api(http.MethodPost, "/api/requests/"+jsonStr(t, g, "id")+"/signers/"+other+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	if d.sent(other, "email", "resend") != 1 || d.sent(client, "email", "resend") != 0 {
		t.Fatal("resend didn't go to the one signer")
	}
	day := 24 * time.Hour
	d.clock.Advance(2 * day)
	d.sweep()
	if d.sent(client, "email", "reminder") != 0 {
		t.Fatal("reminder before 3 days")
	}
	d.clock.Advance(day)
	d.sweep()
	if d.sent(client, "email", "reminder") != 1 || d.sent(other, "email", "reminder") != 1 {
		t.Fatal("no reminder at 3 days")
	}
	d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))
	for i := 0; i < 4; i++ {
		d.clock.Advance(3 * day)
		d.sweep()
	}
	if n := d.sent(client, "email", "reminder"); n != 1 {
		t.Fatalf("signed signer got %d reminders", n)
	}
	if n := d.sent(other, "email", "reminder"); n != 3 {
		t.Fatalf("unsigned signer got %d reminders, want 3", n)
	}
	if s := signer(t, d.request(jsonStr(t, g, "id")), "Opposing party"); s["reminders_sent"] != 3.0 || s["next_reminder_at"] != nil {
		t.Fatalf("signer %+v", s)
	}
}

// docCompleted sends a one-signer PDF to Avery Sample and signs it in the fake.
func (d *docEnv) docCompleted() (map[string]any, string, []byte) {
	d.t.Helper()
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Engagement letter", "signers": []map[string]any{{"role": "Client", "contact_id": d.avery}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
	sub := d.docuseal().Last().ID
	return g, pdf, d.docuseal().Sign(sub, "Client", d.clock.Now())
}

// MOD-SIG-07: completion files the executed PDF and audit trail linked to the original
// and writes one signature.completed event; the same webhook twice files nothing more.
func TestCoreModSig07(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	g, pdf, signed := d.docCompleted()
	id := jsonStr(t, g, "id")
	before := len(d.files(d.matter))
	d.hook(signed)
	d.hook(d.docuseal().Completed(d.docuseal().Last().ID, d.clock.Now()))
	got := d.request(id)
	if got["status"] != "completed" || got["state"] != "executed" {
		t.Fatalf("request %+v", got)
	}
	executed, audit := jsonStr(t, got, "executed_file_id"), jsonStr(t, got, "audit_file_id")
	files := d.files(d.matter)
	if len(files) != before+2 {
		t.Fatalf("files %+v", files)
	}
	names := map[string]string{}
	for _, f := range files {
		names[fmt.Sprint(f["id"])] = fmt.Sprint(f["name"])
	}
	if names[executed] != "Engagement letter (executed).pdf" || names[audit] != "Engagement letter (audit trail).pdf" {
		t.Fatalf("names %+v", names)
	}
	links := d.c.Admin.Must(http.StatusOK, http.MethodGet, "/api/v1/files/"+executed+"/links", nil)
	if !strings.Contains(string(links.Body), pdf) || !strings.Contains(string(links.Body), audit) {
		t.Fatalf("links of the executed file %s", links.Body)
	}
	if d.text(`SELECT link_error FROM document_requests WHERE id = $1`, id) != "" {
		t.Fatalf("link error %q", d.text(`SELECT link_error FROM document_requests WHERE id = $1`, id))
	}
	if n := d.timelineCount(d.matter, "signature.completed"); n != 1 {
		t.Fatalf("%d signature.completed events", n)
	}
	d.hook(signed)
	d.hook(d.docuseal().Completed(d.docuseal().Last().ID, d.clock.Now()))
	if len(d.files(d.matter)) != before+2 || d.timelineCount(d.matter, "signature.completed") != 1 {
		t.Fatal("a repeated webhook filed again")
	}
}

// MOD-SIG-08: void archives the submission in the fake; decline and expiry file nothing
// and notify the sender.
func TestCoreModSig08(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	send := func() (map[string]any, string) {
		g := d.sendDoc(map[string]any{"file_id": pdf, "signers": []map[string]any{{"role": "Client", "contact_id": d.avery}},
			"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
		return g, d.docuseal().Last().ID
	}
	files := len(d.files(d.matter))
	g, sub := send()
	r := d.api(http.MethodPost, "/api/requests/"+jsonStr(t, g, "id")+"/void", coretest.Staff, map[string]any{"reason": "Terms changed"})
	if r.status != http.StatusOK || r.str(t, "status") != "voided" || r.str(t, "void_reason") != "Terms changed" {
		t.Fatalf("void: %d %s", r.status, r.body)
	}
	if subs := d.docuseal().Submissions(); !subs[len(subs)-1].Archived || subs[len(subs)-1].ID != sub {
		t.Fatal("void didn't archive the submission")
	}
	if r := d.api(http.MethodPost, "/api/requests/"+jsonStr(t, g, "id")+"/void", coretest.Staff, map[string]any{"reason": "Again"}); r.status/100 == 2 {
		t.Fatalf("second void: %d %s", r.status, r.body)
	}

	notes := d.notes(modID + ".signing")
	g, sub = send()
	d.hook(d.docuseal().Decline(sub, "Client", d.clock.Now()))
	if got := d.request(jsonStr(t, g, "id")); got["status"] != "declined" || signer(t, got, "Client")["status"] != "declined" {
		t.Fatalf("declined %+v", got)
	}
	if d.notes(modID+".signing") != notes+1 {
		t.Fatal("decline didn't notify the sender")
	}
	g, sub = send()
	d.hook(d.docuseal().Expire(sub, d.clock.Now()))
	if got := d.request(jsonStr(t, g, "id")); got["status"] != "expired" {
		t.Fatalf("expired %+v", got)
	}
	if d.notes(modID+".signing") != notes+2 {
		t.Fatal("expiry didn't notify the sender")
	}
	// Nothing was filed: no signer had the portal, so not even a shared unsigned copy.
	if n := len(d.files(d.matter)); n != files {
		t.Fatalf("files after void, decline and expiry: %d, want %d", n, files)
	}
	if staffID := d.c.Staff.ID; d.c.Count(`SELECT count(*) FROM core.notifications WHERE kind = $1 AND user_id = $2`, modID+".signing", staffID) != 2 {
		t.Fatal("notifications didn't go to the sender")
	}
}

// MOD-SIG-09: a client with portal access sees one Sign row for their own signer slot on a
// three-signer request.
func TestCoreModSig09(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Settlement agreement", "order": "all_at_once", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"email", "portal"}},
		{"role": "Opposing party", "contact_id": d.taylor}, {"role": "Firm", "user_id": d.riley}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8), placed("s3", "signature", 2, 0.1, 0.8)}})
	rows := d.viewRows("signature_requests", jsonStr(t, g, "sent_file_id"), coretest.ClientRole)
	var mine []map[string]any
	for _, row := range rows {
		if row["signing_request_id"] == g["id"] {
			mine = append(mine, row)
		}
	}
	if len(mine) != 1 || mine[0]["signer_contact_id"] != d.avery || mine[0]["status"] != "awaiting_client" {
		t.Fatalf("client rows %+v", rows)
	}
	page := d.page("/client/sign", coretest.ClientRole, url.Values{"signing_request_id": {jsonStr(t, g, "id")}})
	if page.status != http.StatusOK || !strings.Contains(string(page.body), "Settlement agreement") {
		t.Fatalf("sign page: %d %s", page.status, page.body)
	}
}

// contractCall calls signature.request.v1 as the consumer fixture with who's context.
func (d *docEnv) contractCall(op, who, matter string, input map[string]any) map[string]any {
	d.t.Helper()
	ctx := d.c.ContextFor(who, consumerID, matter)
	r := d.c.ModuleClient(consumerID).Do(http.MethodPost, "/api/v1/modules/contracts/signature.request.v1/"+op,
		map[string]any{"request_id": "synthetic-" + randHex(), "input": input}, modulekit.ContextHeader, ctx)
	if r.Code != http.StatusOK {
		d.t.Fatalf("contract %s: %d %s", op, r.Code, r.Body)
	}
	return r.JSON
}

// MOD-SIG-10: a consumer sending only the original fields gets the original behavior;
// with the new optional fields it gets text delivery and reminders.
func TestCoreModSig10(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true, consumer: true})
	tagged := d.upload(d.c.Staff, d.matter, "Will.pdf", "application/pdf", []byte(taggedPDF))
	old := d.contractCall("create", coretest.Staff, d.matter, map[string]any{"matter_id": d.matter, "file_id": tagged, "title": "Will",
		"signers": []map[string]any{{"role": "client", "contact_id": d.avery, "user_id": nil, "order": 1}}, "message": nil,
		"notify_client_by_portal": false})
	if old["ok"] != true {
		t.Fatalf("original create %+v", old)
	}
	res := old["result"].(map[string]any)
	id := jsonStr(t, res, "signature_request_id")
	if res["status"] != "sent" || d.docuseal().Last().Source != "tags" {
		t.Fatalf("original create %+v source %s", res, d.docuseal().Last().Source)
	}
	if d.count(`SELECT count(*) FROM reminder_schedule WHERE request_id = $1`, id) != 0 || len(d.textsTo(d.avery)) != 0 {
		t.Fatal("an original request got reminders or a text")
	}
	st := d.contractCall("status", coretest.Staff, d.matter, map[string]any{"signature_request_id": id})
	if sr := st["result"].(map[string]any); sr["status"] != "sent" || sr["signed_file_id"] != nil {
		t.Fatalf("status %+v", st)
	}

	newer := d.contractCall("create", coretest.Staff, d.matter, map[string]any{"matter_id": d.matter, "file_id": tagged, "title": "Will",
		"signers":   []map[string]any{{"role": "client", "contact_id": d.avery, "order": 1, "deliver_by": []string{"email", "text"}}},
		"fields":    []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)},
		"reminders": map[string]any{"every_days": 3, "max": 3}, "expire_days": 10})
	if newer["ok"] != true {
		t.Fatalf("new create %+v", newer)
	}
	nid := jsonStr(t, newer["result"].(map[string]any), "signature_request_id")
	if texts := d.textsTo(d.avery); len(texts) != 1 || texts[0].Input["kind"] != "link_notice" {
		t.Fatalf("texts %+v deliveries %s", texts, d.text(`SELECT string_agg(channel || ' ' || status || ' ' || code || ' ' || detail, '; ') FROM signer_deliveries WHERE request_id = $1`, nid))
	}
	if d.count(`SELECT count(*) FROM reminder_schedule WHERE request_id = $1 AND every_days = 3 AND max_count = 3`, nid) != 1 {
		t.Fatal("no reminders for the new request")
	}
	// Events go to the creating consumer in the contract's named form.
	d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))
	d.deliver()
	done := d.consumerEvents("signature.request.v1.completed")
	if len(done) != 1 {
		t.Fatalf("consumer events %+v", d.events)
	}
	payload := done[0]["payload"].(map[string]any)
	if payload["event"] != "signature.completed" || payload["signature_request_id"] != nid || payload["signed_file_id"] == nil {
		t.Fatalf("completed event %+v", done[0])
	}
	if len(d.consumerEvents("signature.request.v1.signer_signed")) != 1 {
		t.Fatalf("signer_signed events %+v", d.events)
	}
	v := d.contractCall("void", coretest.Staff, d.matter, map[string]any{"signature_request_id": nid, "reason": "x"})
	if v["ok"] != false || v["error"].(map[string]any)["code"] != "already_completed" {
		t.Fatalf("void completed %+v", v)
	}
}

// MOD-SIG-11 is the fee agreement suite: every TestCoreModPayNN and the root package's
// fake-core tests run unchanged against this version (signing_pg_test.go and the rest).
// This test checks the fee agreement shows through the new request views as a
// two-signer request.
func TestCoreModSig11(t *testing.T) {
	e := newCoreEnv(t, "CORE-22")
	_, s := e.sent()
	r := e.api(http.MethodGet, "/api/requests?matter_id="+e.matter, coretest.Staff, nil)
	rows := list(r.json(t))
	if len(rows) != 1 || rows[0]["kind"] != "fee_agreement" || rows[0]["title"] != "Fee agreement" || len(rows[0]["signers"].([]any)) != 2 {
		t.Fatalf("requests %s (signing %+v)", r.body, s)
	}
}

// MOD-SIG-12: a walled matter's requests, files and events are invisible to staff outside
// the wall, and create with that user's context answers not_allowed.
func TestCoreModSig12(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", consumer: true})
	walled := d.c.Walled
	jordan := d.contact(d.c.Attorney, walled, "Jordan", "Testwell", "jordan@example.test", "", "client")
	pdf := d.upload(d.c.Attorney, walled, "Walled.pdf", "application/pdf", []byte(sigPDF))
	r := d.api(http.MethodPost, "/api/requests", coretest.Attorney, map[string]any{"matter_id": walled, "file_id": pdf, "title": "Walled letter",
		"signers": []map[string]any{{"contact_id": jordan}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
	if r.status != http.StatusCreated {
		t.Fatalf("attorney send: %d %s", r.status, r.body)
	}
	id := r.str(t, "id")
	d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))
	if got := d.api(http.MethodGet, "/api/requests/"+id, coretest.Attorney, nil); got.status != http.StatusOK || got.str(t, "status") != "completed" {
		t.Fatalf("attorney read: %d %s", got.status, got.body)
	}
	if got := d.api(http.MethodGet, "/api/requests/"+id, coretest.Staff, nil); got.status != http.StatusNotFound {
		t.Fatalf("staff read of a walled request: %d %s", got.status, got.body)
	}
	for _, q := range []string{"", "?matter_id=" + url.QueryEscape(walled)} {
		got := d.api(http.MethodGet, "/api/requests"+q, coretest.Staff, nil)
		if strings.Contains(string(got.body), id) || strings.Contains(string(got.body), "Walled letter") {
			t.Fatalf("staff list %q shows the walled request: %d %s", q, got.status, got.body)
		}
	}
	if f := d.c.Staff.Do(http.MethodGet, "/api/v1/files?matter_id="+url.QueryEscape(walled), nil); strings.Contains(string(f.Body), "executed") {
		t.Fatalf("staff sees walled files: %s", f.Body)
	}
	if tl := d.c.Staff.Do(http.MethodGet, "/api/v1/matters/"+walled+"/timeline", nil); strings.Contains(string(tl.Body), "signature.") {
		t.Fatalf("staff sees walled events: %s", tl.Body)
	}
	before := len(d.docuseal().Submissions())
	ans := d.contractCall("create", coretest.Staff, "", map[string]any{"matter_id": walled, "file_id": pdf, "title": "Walled letter",
		"signers": []map[string]any{{"role": "client", "contact_id": jordan, "order": 1}}})
	if ans["ok"] != false || ans["error"].(map[string]any)["code"] != "not_allowed" || len(d.docuseal().Submissions()) != before {
		t.Fatalf("staff create on a walled matter %+v", ans)
	}
	if r := d.api(http.MethodPost, "/api/requests", coretest.Staff, map[string]any{"matter_id": walled, "file_id": pdf,
		"signers": []map[string]any{{"contact_id": jordan}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}); r.status/100 == 2 {
		t.Fatalf("staff send on a walled matter: %d %s", r.status, r.body)
	}
}

// No DocuSeal key, webhook token, signing link or text body reaches a module table other
// than the secret store, a log, a page or an API answer.
func TestCoreDocSigNoSecrets(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "signers": []map[string]any{{"role": "Client", "contact_id": d.avery,
		"deliver_by": []string{"email", "text", "portal"}}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
	id := jsonStr(t, g, "id")
	d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))
	var answers []string
	for _, p := range []string{"/api/requests/" + id, "/api/requests?matter_id=" + d.matter, "/api/send-options?matter_id=" + d.matter,
		"/api/templates", "/api/template-maps", "/api/signable-files?matter_id=" + d.matter} {
		r := d.api(http.MethodGet, p, coretest.Admin, nil)
		answers = append(answers, string(r.body))
		if strings.Contains(string(r.body), "/s/slug") {
			t.Fatalf("%s carries a signing link: %s", p, r.body)
		}
	}
	answers = append(answers, d.logs.String())
	for _, row := range d.viewRows("signature_requests", jsonStr(t, g, "sent_file_id"), coretest.ClientRole) {
		raw, _ := json.Marshal(row)
		answers = append(answers, string(raw))
	}
	tl, _ := json.Marshal(d.timeline(d.matter))
	answers = append(answers, string(tl))
	d.smsMu.Lock()
	sms, _ := json.Marshal(d.texts)
	d.smsMu.Unlock()
	answers = append(answers, string(sms))
	for i, s := range answers {
		d.noSecrets(fmt.Sprintf("answer %d", i), s)
	}
	// Every module table, as text, holds no secret value.
	rows, err := d.mdb.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	rows.Close()
	for _, tb := range tables {
		d.noSecrets("table "+tb, d.text(`SELECT COALESCE(string_agg(t::text, ' '), '') FROM `+tb+` t`))
	}
}

// Review fix: a signer's DocuSeal signing link is kept only sealed, so no module table
// holds it in the clear, and every message and the Sign tab still carry it. A link that
// can't be opened (the module secret changed) is read again from DocuSeal.
func TestCoreDocSigLinksSealed(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Settlement agreement", "order": "all_at_once", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"email", "text", "portal"}},
		{"role": "Opposing party", "contact_id": d.taylor, "deliver_by": []string{"email"}}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)}})
	id := jsonStr(t, g, "id")
	client, other := jsonStr(t, signer(t, g, "Client"), "id"), jsonStr(t, signer(t, g, "Opposing party"), "id")
	link := "https://" + fake.Host + "/s/slug"
	if texts := d.textsTo(d.avery); len(texts) != 1 || !signingText(texts[0], id) {
		t.Fatalf("texts %+v", texts)
	}
	if d.sent(other, "email", "link") != 1 {
		t.Fatal("the email with the link didn't go")
	}
	page := d.page("/client/sign", coretest.ClientRole, url.Values{"signing_request_id": {id}})
	if page.status != http.StatusOK || !strings.Contains(string(page.body), link) {
		t.Fatalf("sign page: %d %s", page.status, page.body)
	}
	noLinks := func(when string) {
		t.Helper()
		rows, err := d.mdb.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`)
		if err != nil {
			t.Fatal(err)
		}
		var tables []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			tables = append(tables, n)
		}
		rows.Close()
		for _, tb := range tables {
			if s := d.text(`SELECT COALESCE(string_agg(t::text, ' '), '') FROM ` + tb + ` t`); strings.Contains(s, "/s/slug") {
				t.Fatalf("%s: table %s holds a signing link", when, tb)
			}
		}
	}
	noLinks("after the send")
	if d.count(`SELECT count(*) FROM signers WHERE request_id = $1 AND signing_link_sealed LIKE 'v1.%'`, id) != 2 {
		t.Fatal("the links aren't sealed")
	}

	// A sealed link that no longer opens is read again from DocuSeal and sealed again,
	// for the Sign tab and for an email that carries the link. A resend text carries the
	// same portal page again.
	broken := "v1.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if _, err := d.mdb.Exec(`UPDATE signers SET signing_link_sealed = $3 WHERE id IN ($1, $2)`, client, other, broken); err != nil {
		t.Fatal(err)
	}
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+client+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	if texts := d.textsTo(d.avery); len(texts) != 2 || !signingText(texts[1], id) {
		t.Fatalf("texts after resend %+v", texts)
	}
	if page := d.page("/client/sign", coretest.ClientRole, url.Values{"signing_request_id": {id}}); page.status != http.StatusOK ||
		!strings.Contains(string(page.body), link) {
		t.Fatalf("sign page after the reseal: %d %s", page.status, page.body)
	}
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+other+"/resend", coretest.Staff, nil); r.status != http.StatusOK ||
		d.sent(other, "email", "resend") != 1 {
		t.Fatalf("resend the email: %d %s", r.status, r.body)
	}
	for _, sid := range []string{client, other} {
		if d.text(`SELECT signing_link_sealed FROM signers WHERE id = $1`, sid) == broken {
			t.Fatal("the link wasn't sealed again")
		}
	}
	d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))
	noLinks("after a signature")
}

// contractCallID calls signature.request.v1 as the consumer fixture with a chosen request id.
func (d *docEnv) contractCallID(op, requestID, who, matter string, input map[string]any) map[string]any {
	d.t.Helper()
	ctx := d.c.ContextFor(who, consumerID, matter)
	r := d.c.ModuleClient(consumerID).Do(http.MethodPost, "/api/v1/modules/contracts/signature.request.v1/"+op,
		map[string]any{"request_id": requestID, "input": input}, modulekit.ContextHeader, ctx)
	if r.Code != http.StatusOK {
		d.t.Fatalf("contract %s: %d %s", op, r.Code, r.Body)
	}
	return r.JSON
}

// Review fix: a retry of signature.request.v1 create that arrives while the first call
// is still running is told to try again and sends nothing; once that call finished, every
// retry gets the stored answer, and a claim a crashed call left behind is taken over
// after it goes stale.
func TestCoreDocSigContractRetryWhileRunning(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", consumer: true})
	tagged := d.upload(d.c.Staff, d.matter, "Will.pdf", "application/pdf", []byte(taggedPDF))
	in := map[string]any{"matter_id": d.matter, "file_id": tagged, "title": "Will",
		"signers": []map[string]any{{"role": "client", "contact_id": d.avery, "order": 1}}}
	const rid = "synthetic-retried-create"
	// The first call is still running: its claim holds the request id.
	if _, err := d.mdb.Exec(`INSERT INTO contract_requests (consumer, operation, request_id, response, created_at)
		VALUES ($1, 'create', $2, 'null'::jsonb, $3)`, consumerID, rid, d.clock.Now()); err != nil {
		t.Fatal(err)
	}
	busy := d.contractCallID("create", rid, coretest.Staff, d.matter, in)
	if busy["ok"] != false || busy["error"].(map[string]any)["code"] != "unavailable" {
		t.Fatalf("retry while running %+v", busy)
	}
	if n := d.count(`SELECT count(*) FROM document_requests`); n != 0 {
		t.Fatalf("a retry while the first call ran sent %d requests", n)
	}
	// A claim left by a call that never finished is taken over once stale.
	if _, err := d.mdb.Exec(`UPDATE contract_requests SET created_at = $2 WHERE request_id = $1`, rid, d.clock.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	first := d.contractCallID("create", rid, coretest.Staff, d.matter, in)
	if first["ok"] != true {
		t.Fatalf("create after a stale claim %+v", first)
	}
	again := d.contractCallID("create", rid, coretest.Staff, d.matter, in)
	if fmt.Sprint(again) != fmt.Sprint(first) || d.count(`SELECT count(*) FROM document_requests`) != 1 {
		t.Fatalf("retry after the send %+v (first %+v)", again, first)
	}
	// A refusal that may pass later leaves no claim behind.
	const bad = "synthetic-bad-input"
	r := d.contractCallID("create", bad, coretest.Staff, d.matter, map[string]any{"matter_id": d.matter, "file_id": tagged,
		"signers": []map[string]any{{"role": "nobody"}}})
	if r["ok"] != false || d.count(`SELECT count(*) FROM contract_requests WHERE request_id = $1 AND response = 'null'::jsonb`, bad) != 0 {
		t.Fatalf("refusal %+v left a claim", r)
	}
}
