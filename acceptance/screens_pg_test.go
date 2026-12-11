package acceptance

import (
	"bytes"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	xhtml "golang.org/x/net/html"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
)

// The signing screens (PRD 11.3 to 11.5) as a browser uses them: each test opens the
// core's own page for a matter item or tab, follows the frame to the module through the
// core's /m/ proxy with the viewer's session, parses the forms the page draws and
// submits exactly the fields each form carries, with the core's CSRF header removed so
// the form's own csrf field has to pass the core's check.

// ---- a small browser ----

type frame struct {
	t    *testing.T
	u    *coretest.User
	path string
	code int
	body string
}

var frameSrcRe = regexp.MustCompile(`src="(/m/[^"]+)"`)

// openItem opens a matter item (panel or action) as who on matter.
func (d *docEnv) openItem(who, item, matter string) *frame {
	d.t.Helper()
	return d.openCore(who, "/modules/"+modID+"/matter-items/"+item+"?"+url.Values{"matter_id": {matter}}.Encode())
}

// openTab opens a home tab as who, with params.
func (d *docEnv) openTab(who, tab string, params url.Values) *frame {
	d.t.Helper()
	p := "/modules/" + modID + "/tabs/" + tab
	if len(params) > 0 {
		p += "?" + params.Encode()
	}
	return d.openCore(who, p)
}

func (d *docEnv) openCore(who, p string) *frame {
	d.t.Helper()
	u := d.c.As(who)
	page := u.Do(http.MethodGet, p, nil)
	if page.Code != http.StatusOK {
		return &frame{t: d.t, u: u, path: p, code: page.Code, body: page.Body}
	}
	m := frameSrcRe.FindStringSubmatch(page.Body)
	if m == nil {
		d.t.Fatalf("no module frame in %s: %s", p, page.Body)
	}
	f := &frame{t: d.t, u: u}
	f.get(html.UnescapeString(m[1]))
	return f
}

func (f *frame) get(p string) *frame {
	f.t.Helper()
	r := f.u.Do(http.MethodGet, p, nil)
	f.path, f.code, f.body = p, r.Code, r.Body
	return f
}

// resolve is href as the frame's page resolves it.
func (f *frame) resolve(href string) string {
	f.t.Helper()
	base, err := url.Parse("http://core.test" + f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	ref, err := url.Parse(href)
	if err != nil {
		f.t.Fatal(err)
	}
	u := base.ResolveReference(ref)
	return u.RequestURI()
}

// follow opens the link whose text contains text, in this frame.
func (f *frame) follow(text string) *frame {
	f.t.Helper()
	for _, a := range f.links() {
		if strings.Contains(a[1], text) {
			return (&frame{t: f.t, u: f.u}).get(f.resolve(a[0]))
		}
	}
	f.t.Fatalf("no link %q on %s: %s", text, f.path, f.body)
	return nil
}

// links are the page's [href, text] pairs.
func (f *frame) links() [][2]string {
	var out [][2]string
	walk(f.doc(), func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode && n.Data == "a" {
			out = append(out, [2]string{attr(n, "href"), strings.TrimSpace(textOf(n))})
		}
	})
	return out
}

func (f *frame) doc() *xhtml.Node {
	f.t.Helper()
	n, err := xhtml.Parse(strings.NewReader(f.body))
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// text is the page's visible text, spaces collapsed.
func (f *frame) text() string {
	var b strings.Builder
	walk(f.doc(), func(n *xhtml.Node) {
		if n.Type == xhtml.TextNode && n.Parent != nil && n.Parent.Data != "script" && n.Parent.Data != "style" {
			b.WriteString(n.Data)
			b.WriteString(" ")
		}
	})
	return strings.Join(strings.Fields(b.String()), " ")
}

func (f *frame) must(code int, wants ...string) *frame {
	f.t.Helper()
	if f.code != code {
		f.t.Fatalf("%s: want %d, got %d: %s", f.path, code, f.code, f.body)
	}
	txt := f.text()
	for _, w := range wants {
		if !strings.Contains(txt, w) {
			f.t.Fatalf("%s: no %q in %s", f.path, w, txt)
		}
	}
	return f
}

func walk(n *xhtml.Node, f func(*xhtml.Node)) {
	f(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, f)
	}
}

func attr(n *xhtml.Node, k string) string {
	for _, a := range n.Attr {
		if a.Key == k {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *xhtml.Node, k string) bool {
	for _, a := range n.Attr {
		if a.Key == k {
			return true
		}
	}
	return false
}

func textOf(n *xhtml.Node) string {
	var b strings.Builder
	walk(n, func(c *xhtml.Node) {
		if c.Type == xhtml.TextNode {
			b.WriteString(c.Data)
		}
	})
	return b.String()
}

type option struct {
	value, label string
	selected     bool
}

type control struct {
	tag, typ, name, value string
	checked               bool
	options               []option
}

type pageForm struct {
	f       *frame
	action  string
	method  string
	fields  []*control
	buttons []string
}

// forms are the page's forms with their controls as a browser sees them.
func (f *frame) forms() []*pageForm {
	f.t.Helper()
	var out []*pageForm
	walk(f.doc(), func(n *xhtml.Node) {
		if n.Type != xhtml.ElementNode || n.Data != "form" {
			return
		}
		pf := &pageForm{f: f, action: attr(n, "action"), method: strings.ToLower(attr(n, "method"))}
		walk(n, func(c *xhtml.Node) {
			if c.Type != xhtml.ElementNode {
				return
			}
			switch c.Data {
			case "input":
				typ := strings.ToLower(attr(c, "type"))
				if typ == "" {
					typ = "text"
				}
				if typ == "submit" || typ == "button" {
					return
				}
				v := attr(c, "value")
				if (typ == "checkbox" || typ == "radio") && !hasAttr(c, "value") {
					v = "on"
				}
				pf.fields = append(pf.fields, &control{tag: "input", typ: typ, name: attr(c, "name"), value: v, checked: hasAttr(c, "checked")})
			case "textarea":
				pf.fields = append(pf.fields, &control{tag: "textarea", name: attr(c, "name"), value: textOf(c)})
			case "select":
				ctl := &control{tag: "select", name: attr(c, "name")}
				walk(c, func(o *xhtml.Node) {
					if o.Type == xhtml.ElementNode && o.Data == "option" {
						v := attr(o, "value")
						if !hasAttr(o, "value") {
							v = textOf(o)
						}
						ctl.options = append(ctl.options, option{value: v, label: strings.TrimSpace(textOf(o)), selected: hasAttr(o, "selected")})
					}
				})
				pf.fields = append(pf.fields, ctl)
			case "button":
				pf.buttons = append(pf.buttons, strings.TrimSpace(textOf(c)))
			}
		})
		out = append(out, pf)
	})
	return out
}

// form is the page's form posting to action with a button saying button.
func (f *frame) form(action, button string) *pageForm {
	f.t.Helper()
	for _, pf := range f.forms() {
		if pf.action != action {
			continue
		}
		for _, b := range pf.buttons {
			if b == button {
				return pf
			}
		}
	}
	f.t.Fatalf("no %q form to %s on %s: %s", button, action, f.path, f.body)
	return nil
}

func (pf *pageForm) field(name string) *control {
	pf.f.t.Helper()
	for _, c := range pf.fields {
		if c.name == name {
			return c
		}
	}
	pf.f.t.Fatalf("no field %s in the %s form", name, pf.action)
	return nil
}

// formWith is the page's form that has a field called name.
func (f *frame) formWith(name string) *pageForm {
	f.t.Helper()
	for _, pf := range f.forms() {
		for _, c := range pf.fields {
			if c.name == name {
				return pf
			}
		}
	}
	f.t.Fatalf("no form with %s on %s: %s", name, f.path, f.body)
	return nil
}

// row is the send form's signer row for person (contact:ID or user:ID).
func (pf *pageForm) row(person string) int {
	pf.f.t.Helper()
	for i := 0; ; i++ {
		if pf.field(fmt.Sprintf("signer_%d_person", i)).value == person {
			return i
		}
	}
}

// set types value into a visible text box, text area or select (by option value).
func (pf *pageForm) set(name, value string) *pageForm {
	pf.f.t.Helper()
	c := pf.field(name)
	switch {
	case c.tag == "select":
		found := false
		for i := range c.options {
			c.options[i].selected = c.options[i].value == value
			found = found || c.options[i].selected
		}
		if !found {
			pf.f.t.Fatalf("%s offers no %q: %+v", name, value, c.options)
		}
	case c.typ == "hidden" || c.typ == "checkbox" || c.typ == "radio":
		pf.f.t.Fatalf("%s is a %s; a person can't type into it", name, c.typ)
	default:
		c.value = value
	}
	return pf
}

// check ticks or unticks a checkbox, or picks a radio button by value.
func (pf *pageForm) check(name, value string, on bool) *pageForm {
	pf.f.t.Helper()
	found := false
	for _, c := range pf.fields {
		if c.name != name || (c.typ != "checkbox" && c.typ != "radio") {
			continue
		}
		if c.value == value {
			c.checked, found = on, true
		} else if c.typ == "radio" && on {
			c.checked = false
		}
	}
	if !found {
		pf.f.t.Fatalf("no %s box %q in the %s form", name, value, pf.action)
	}
	return pf
}

// options are a select's option labels.
func (pf *pageForm) options(name string) []string {
	var out []string
	for _, o := range pf.field(name).options {
		out = append(out, o.label)
	}
	return out
}

// values are what the browser sends.
func (pf *pageForm) values() url.Values {
	v := url.Values{}
	for _, c := range pf.fields {
		if c.name == "" {
			continue
		}
		switch {
		case c.tag == "select":
			if len(c.options) == 0 {
				continue
			}
			pick := c.options[0].value
			for _, o := range c.options {
				if o.selected {
					pick = o.value
				}
			}
			v.Add(c.name, pick)
		case c.typ == "checkbox" || c.typ == "radio":
			if c.checked {
				v.Add(c.name, c.value)
			}
		default:
			v.Add(c.name, c.value)
		}
	}
	return v
}

// submit sends the form as a browser does and returns the page it answers with.
func (pf *pageForm) submit() *frame {
	pf.f.t.Helper()
	target := pf.f.resolve(pf.action)
	out := &frame{t: pf.f.t, u: pf.f.u}
	if pf.method == "post" {
		r := pf.f.u.Do(http.MethodPost, target, pf.values(), "X-CSRF-Token", "")
		out.path, out.code, out.body = target, r.Code, r.Body
		return out
	}
	u, _ := url.Parse(target)
	u.RawQuery = pf.values().Encode()
	return out.get(u.RequestURI())
}

// ---- a real PDF ----

// pagesPDF is a valid PDF with one page per size (in points), each with a line of text,
// so PDFium can open it and draw its pages.
func pagesPDF(sizes ...[2]int) []byte {
	var b bytes.Buffer
	var offs []int
	obj := func(body string) {
		offs = append(offs, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", len(offs), body)
	}
	b.WriteString("%PDF-1.4\n")
	n := len(sizes)
	kids := make([]string, n)
	for i := range sizes {
		kids[i] = fmt.Sprintf("%d 0 R", 4+2*i)
	}
	obj("<< /Type /Catalog /Pages 2 0 R >>")
	obj(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), n))
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	for i, s := range sizes {
		obj(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>",
			s[0], s[1], 5+2*i))
		stream := fmt.Sprintf("BT /F1 18 Tf 72 %d Td (Sample v. Placeholder page %d) Tj ET", s[1]-72, i+1)
		obj(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offs)+1, xref)
	return b.Bytes()
}

var letterPages = pagesPDF([2]int{612, 792}, [2]int{612, 792})

// ---- the screens ----

// MOD-SIG-02 (screens): on pro, staff open Send for signature, pick a matter PDF, place
// fields for two contacts and a firm user on the page pictures' form, and send it to
// them; a second press of Send sends nothing more.
func TestCoreModSig02Screens(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Settlement.pdf", "application/pdf", letterPages)

	pick := d.openItem(coretest.Staff, "send-for-signature", d.matter).must(http.StatusOK, "Send a file from this matter", "Settlement.pdf")
	noLayout := pick.formWith("file_id")
	noLayout.check("file_id", pdf, true)
	place := noLayout.submit().must(http.StatusOK, "This file has no fields placed yet").follow("Place the fields")
	place.must(http.StatusOK, "Place fields", "Settlement.pdf", "Page 1 of 2", "Page 2 of 2")

	// The page pictures come through the core's proxy as PNG images, and the script
	// that drags fields is served by the module.
	imgs := regexp.MustCompile(`<img src="([^"]+)" alt="Page (\d)"`).FindAllStringSubmatch(place.body, -1)
	if len(imgs) != 2 {
		t.Fatalf("page pictures %v", imgs)
	}
	for _, m := range imgs {
		img := (&frame{t: t, u: place.u}).get(place.resolve(html.UnescapeString(m[1])))
		if img.code != http.StatusOK || !strings.HasPrefix(img.body, "\x89PNG") {
			t.Fatalf("page %s picture: %d %.40q", m[2], img.code, img.body)
		}
	}
	js := regexp.MustCompile(`<script src="([^"]+)"`).FindStringSubmatch(place.body)
	if js == nil {
		t.Fatal("no placement script")
	}
	if s := (&frame{t: t, u: place.u}).get(place.resolve(html.UnescapeString(js[1]))); s.code != http.StatusOK ||
		!strings.Contains(s.body, "pointerdown") || !strings.Contains(s.body, "ArrowLeft") {
		t.Fatalf("script: %d", s.code)
	}

	// A field for a signer with no role is refused beside the form, and the typed values
	// stay.
	form := place.form("place", "Save the fields")
	form.set("signer_0_role", "Client").set("signer_0_color", "#1e8a4c").set("signer_2_role", "Firm")
	typed := func(form *pageForm, i int, signer, kind, page, x, y string) {
		p := fmt.Sprintf("field_%d_", i)
		form.set(p+"signer", signer).set(p+"type", kind).set(p+"page", page).set(p+"x", x).set(p+"y", y).set(p+"w", "20").set(p+"h", "5")
	}
	typed(form, 0, "s1", "signature", "1", "10", "80")
	typed(form, 1, "s2", "signature", "2", "50", "70")
	typed(form, 2, "s3", "date_signed", "2", "25", "40")
	again := form.submit().must(http.StatusOK, "Give every signer with fields a role label")
	form = again.form("place", "Save the fields")
	if v := form.field("field_1_x").value; v != "50" {
		t.Fatalf("typed left lost: %q", v)
	}
	form.set("signer_1_role", "Opposing party")
	done := form.submit().must(http.StatusOK, "The fields are saved on Settlement.pdf")

	l := d.api(http.MethodGet, "/api/layouts/"+pdf, coretest.Staff, nil).json(t)
	fields := l["fields"].([]any)
	if len(fields) != 3 || len(l["signers"].([]any)) != 3 {
		t.Fatalf("layout %+v", l)
	}
	if f := fields[0].(map[string]any); f["x"] != 0.1 || f["y"] != 0.8 || f["w"] != 0.2 || f["page"] != 1.0 || f["type"] != "signature" {
		t.Fatalf("first field %+v", f)
	}
	if s := l["signers"].([]any)[0].(map[string]any); s["color"] != "#1e8a4c" || s["role"] != "Client" {
		t.Fatalf("first signer %+v", s)
	}

	// The saved fields come back on the placement screen.
	if back := done.follow("Change the fields").must(http.StatusOK); back.form("place", "Save the fields").field("field_2_y").value != "40" {
		t.Fatalf("placed field not shown again: %s", back.body)
	}

	send := done.follow("Send this file").must(http.StatusOK, "Settlement.pdf", "Change the fields")
	sf := send.form("sign", "Send for signature")
	if got := sf.field("signer_0_person"); !selected(got, "contact:"+d.avery) {
		t.Fatalf("the client isn't picked for Client: %+v", got.options)
	}
	if opts := strings.Join(sf.options("signer_1_person"), "; "); !strings.Contains(opts, "Taylor Placeholder") || !strings.Contains(opts, "Riley Placeholder (firm") {
		t.Fatalf("people offered: %s", opts)
	}
	sf.set("signer_1_person", "contact:"+d.taylor).set("signer_2_person", "user:"+d.riley).set("title", "Settlement agreement")
	sent := sf.submit().must(http.StatusOK, "Sent for signature.", "Avery Sample", "Taylor Placeholder", "Riley Placeholder", "Link sent")
	if strings.Contains(sent.body, `"id"`) || strings.Contains(sent.text(), d.avery) {
		t.Fatal("the result page shows raw data or ids")
	}
	if n := len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions/pdf")); n != 1 {
		t.Fatalf("submissions %d", n)
	}
	sub := d.docuseal().Last()
	if !bytes.Equal(sub.File, letterPages) || len(sub.Fields) != 3 || len(sub.Submitters) != 3 || sub.Name != "Settlement agreement" {
		t.Fatalf("submission %+v", sub)
	}

	// The same form pressed again is the same send.
	twice := sf.submit().must(http.StatusOK, "The existing request was reused.")
	if n := len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions/pdf")); n != 1 {
		t.Fatalf("a second press sent again: %d submissions", n)
	}
	twice.follow("See the request status").must(http.StatusOK, "Settlement agreement", "Sample v. Placeholder", "Avery Sample", "Opposing party")

	// The page sizes are on the agent API too.
	pages := list(d.api(http.MethodGet, "/api/files/"+pdf+"/pages", coretest.Staff, nil).json(t))
	if len(pages) != 2 || pages[0]["width_pt"] != 612.0 || pages[1]["height_pt"] != 792.0 {
		t.Fatalf("pages %+v", pages)
	}
}

func selected(c *control, value string) bool {
	for _, o := range c.options {
		if o.selected && o.value == value {
			return true
		}
	}
	return false
}

func TestCoreDocSigScreenRetriesRefusedSendWithFreshKey(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	file := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(taggedPDF))
	p := d.openItem(coretest.Staff, "send-for-signature", d.matter)
	p.get(p.path + "&" + url.Values{"file_id": {file}, "as_is": {"true"}}.Encode())
	form := p.form("sign", "Send for signature").set("title", "Original title")
	key := form.field("idempotency_key").value
	d.setHold(func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == docuSealPDFCreate {
			r.Header.Del("X-Auth-Token")
		}
	})
	first := form.submit()
	id := d.text(`SELECT request_id FROM form_sends WHERE idempotency_key = $1`, key)
	reason := d.text(`SELECT last_error FROM document_requests WHERE id = $1 AND state = 'error'`, id)
	if !strings.Contains(reason, "DocuSeal refused the request") {
		t.Fatalf("saved failure = %q", reason)
	}
	retry := first.must(http.StatusOK, reason).form("sign", "Send for signature")
	retryKey := retry.field("idempotency_key").value
	if retryKey == "" || retryKey == key || retry.field("title").value != "Original title" {
		t.Fatal("the failure form did not keep the posted title and replace the key")
	}
	d.setHold(nil)
	old := form.submit().must(http.StatusOK, reason).form("sign", "Send for signature")
	if old.field("idempotency_key").value == key || len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 1 {
		t.Fatal("the original key retried the failed request")
	}
	retry.set("title", "Corrected title").submit().must(http.StatusOK, "Sent for signature.")
	if d.count(`SELECT count(*) FROM document_requests WHERE id <> $1 AND state = 'sent' AND file_id = $2 AND title = 'Corrected title'`, id, file) != 1 ||
		len(d.docuseal().Submissions()) != 1 || d.mailsWith(d.avery, "Sign here:") != 1 {
		t.Fatal("the corrected form did not send a new request with the selected file")
	}
}

// MOD-SIG-01 and 11.3 (screens): an admin maps a DocuSeal template on the mapping screen;
// on free, the send screen shows the Pro message with the template picker, and the
// mapped template goes to the client and a firm user.
func TestCoreModSig01Screens(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "free"})
	tplID := d.docuseal().AddTemplate("Engagement letter", []string{"Client", "Firm"}, []adapters.TemplateField{
		{Name: "Client name", Type: "text", Role: "Client"}, {Name: "Client signature", Type: "signature", Role: "Client"},
		{Name: "Firm signature", Type: "signature", Role: "Firm"}})

	d.openTab(coretest.Staff, "templates", nil).must(http.StatusOK, "Only an admin can map DocuSeal templates.")
	tab := d.openTab(coretest.Admin, "templates", nil).must(http.StatusOK, "Engagement letter", "Not mapped")
	edit := tab.follow("Engagement letter").must(http.StatusOK, "Map Engagement letter", "Client name")
	mf := edit.form("template", "Save")
	if !selected(mf.field("role_0_type"), "client") || !selected(mf.field("role_1_type"), "firm") {
		t.Fatalf("role guesses %+v %+v", mf.field("role_0_type").options, mf.field("role_1_type").options)
	}
	mf.set("name", "Engagement letter (hourly)").check("practice_area_id", d.c.PracticeArea, true)
	mf.set("field_0_token", "client_full_name")
	if strings.Contains(edit.body, "settings:read") {
		t.Fatalf("practice areas not listed: %s", edit.text())
	}
	mf.submit().must(http.StatusOK, "Saved. Staff can now send Engagement letter (hourly) from a matter.")
	maps := list(d.api(http.MethodGet, "/api/template-maps", coretest.Admin, nil).json(t))
	if len(maps) != 1 || maps[0]["docuseal_template_id"] != float64(tplID) || fmt.Sprint(maps[0]["practice_area_ids"]) != "["+d.c.PracticeArea+"]" ||
		fmt.Sprint(maps[0]["field_map"]) != "[map[field:Client name token:client_full_name]]" {
		t.Fatalf("map %+v", maps)
	}

	pick := d.openItem(coretest.Staff, "send-for-signature", d.matter).must(http.StatusOK,
		"Sending any file needs DocuSeal Pro. You can send a DocuSeal template instead.", "Engagement letter (hourly)")
	if strings.Contains(pick.text(), "Send a file from this matter") {
		t.Fatal("free edition offers any file")
	}
	send := pick.form("sign", "Next").submit().must(http.StatusOK, "DocuSeal template Engagement letter (hourly)")
	sf := send.form("sign", "Send for signature")
	if !selected(sf.field("signer_0_person"), "contact:"+d.avery) {
		t.Fatalf("client not picked: %+v", sf.field("signer_0_person").options)
	}
	if opts := strings.Join(sf.options("signer_1_person"), "; "); strings.Contains(opts, "Avery Sample") {
		t.Fatalf("firm role offers contacts: %s", opts)
	}
	// Sending with no one for the firm role says so beside the row.
	sf.set("signer_1_person", "")
	sf.submit().must(http.StatusOK, "Pick who signs as Firm.")
	sf.set("signer_1_person", "user:"+d.riley)
	sf.submit().must(http.StatusOK, "Sent for signature.", "Avery Sample", "Riley Placeholder")
	if sub := d.docuseal().Last(); sub.TemplateID != tplID || len(sub.Submitters) != 2 {
		t.Fatalf("submission %+v", sub)
	}

	// Asking for a file anyway on free shows the Pro message and the template picker.
	free := d.openItem(coretest.Staff, "send-for-signature", d.matter)
	free.get(free.path+"&file_id=any").must(http.StatusOK, "Sending any file needs DocuSeal Pro.", "Send a DocuSeal template")
}

// MOD-SIG-03 (screens): a DOCX is offered on pro when the module may convert it and
// goes as its PDF; a file with DocuSeal text tags is sent as it is with no placement;
// with editor:run declined no DOCX is offered.
func TestCoreModSig03Screens(t *testing.T) {
	t.Run("docx and text tags", func(t *testing.T) {
		d := newDocEnv(t, docOpts{edition: "pro"})
		// The DOCX carries a DocuSeal text tag, which its PDF keeps.
		converted := []byte("%PDF-1.4\n% synthetic converted letter {{Signature;role=Client}}\n%%EOF\n")
		d.c.Converter.SetResult("pdf", converted)
		docx := d.upload(d.c.Staff, d.matter, "Letter.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			[]byte("synthetic docx body"))
		pick := d.openItem(coretest.Staff, "send-for-signature", d.matter).must(http.StatusOK, "Letter.docx")
		files := pick.formWith("file_id")
		files.check("file_id", docx, true)
		choice := files.submit().must(http.StatusOK, "This file has no fields placed yet", "DocuSeal text tags")

		// With no PDF preview yet the placement screen still takes typed positions.
		choice.follow("Place the fields").must(http.StatusOK, "This DOCX has no PDF preview yet", "Left %")

		asIs := choice.follow("Send it as it is").must(http.StatusOK, "Letter.docx")
		sf := asIs.form("sign", "Send for signature")
		if !sf.field(fmt.Sprintf("signer_%d_include", sf.row("contact:"+d.avery))).checked {
			t.Fatal("the client isn't ticked to sign")
		}
		sf.submit().must(http.StatusOK, "Sent for signature.", "Avery Sample")
		if calls := d.c.Converter.Calls(); len(calls) != 1 || calls[0].To != "pdf" {
			t.Fatalf("converter %+v", calls)
		}
		if sub := d.docuseal().Last(); !bytes.Equal(sub.File, converted) || len(sub.Fields) != 0 {
			t.Fatalf("submission %+v", sub)
		}

		tagged := d.upload(d.c.Staff, d.matter, "Tagged.pdf", "application/pdf", []byte(taggedPDF))
		page := d.openItem(coretest.Staff, "send-for-signature", d.matter)
		page.get(page.path+"&"+url.Values{"file_id": {tagged}, "as_is": {"true"}}.Encode()).must(http.StatusOK, "Tagged.pdf")
		page.form("sign", "Send for signature").submit().must(http.StatusOK, "Sent for signature.")
		if sub := d.docuseal().Last(); string(sub.File) != taggedPDF || len(sub.Fields) != 0 {
			t.Fatalf("tagged submission %+v", sub)
		}
	})
	t.Run("editor declined", func(t *testing.T) {
		d := newDocEnv(t, docOpts{edition: "pro", declineEditor: true})
		d.upload(d.c.Staff, d.matter, "Letter.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			[]byte("synthetic docx body"))
		d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
		pick := d.openItem(coretest.Staff, "send-for-signature", d.matter).must(http.StatusOK, "Letter.pdf",
			"A DOCX can be sent only when the module may convert it to PDF (editor:run).")
		if strings.Contains(pick.text(), "Letter.docx") {
			t.Fatal("DOCX offered with editor:run declined")
		}
	})
}

// MOD-SIG-04 (screens): the order picked on the send screen holds: in order, the second
// signer waits until the first signs; all at once, everyone gets the link at the send.
func TestCoreModSig04Screens(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(taggedPDF))
	open := func() *pageForm {
		p := d.openItem(coretest.Staff, "send-for-signature", d.matter)
		p.get(p.path + "&" + url.Values{"file_id": {pdf}, "as_is": {"true"}}.Encode())
		sf := p.form("sign", "Send for signature")
		i := sf.row("contact:" + d.taylor)
		sf.check(fmt.Sprintf("signer_%d_include", i), "true", true).set(fmt.Sprintf("signer_%d_order", i), "2")
		sf.set(fmt.Sprintf("signer_%d_order", sf.row("contact:"+d.avery)), "1")
		return sf
	}
	sf := open()
	sf.set("order", "in_order")
	page := sf.submit().must(http.StatusOK, "Sent for signature.", "Waiting for an earlier signer")
	status := page.follow("See the request status").must(http.StatusOK, "In order", "Waiting for an earlier signer")
	if strings.Count(status.body, "Resend link") != 1 {
		t.Fatalf("resend offered to a waiting signer: %s", status.text())
	}
	d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))
	status.get(status.path).must(http.StatusOK, "Signed by 1 of 2", "Signed", "Link sent")

	sf = open()
	sf.set("order", "all_at_once")
	if all := sf.submit().must(http.StatusOK, "Sent for signature."); strings.Contains(all.text(), "Waiting for an earlier signer") {
		t.Fatal("all at once left a signer waiting")
	}
	if d.docuseal().Last().Order != "random" {
		t.Fatalf("all at once order %q", d.docuseal().Last().Order)
	}
}

// MOD-SIG-05 (screens): a signer ticked for text gets the link by text; an opted-out
// signer's refusal shows on the result and status pages while the email still goes.
// The status page resends one signer's link and voids with a reason.
func TestCoreModSig05Screens(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(taggedPDF))
	d.smsMu.Lock()
	d.optedOut[d.taylor] = true
	d.smsMu.Unlock()
	d.portalAccess(d.taylor)
	p := d.openItem(coretest.Staff, "send-for-signature", d.matter)
	p.get(p.path + "&" + url.Values{"file_id": {pdf}, "as_is": {"true"}}.Encode())
	sf := p.form("sign", "Send for signature")
	a, b := sf.row("contact:"+d.avery), sf.row("contact:"+d.taylor)
	sf.check(fmt.Sprintf("signer_%d_text", a), "true", true)
	sf.check(fmt.Sprintf("signer_%d_include", b), "true", true).check(fmt.Sprintf("signer_%d_text", b), "true", true)
	sf.set("order", "all_at_once")
	sent := sf.submit().must(http.StatusOK, "Sent for signature.", "The text wasn't sent: the signer opted out of texts. The email still went.")
	if len(d.textsTo(d.avery)) != 1 || len(d.textsTo(d.taylor)) != 1 {
		t.Fatal("texts not tried")
	}
	status := sent.follow("See the request status").must(http.StatusOK, "email, text", "The text wasn't sent")

	resend := status.form("request-resend", "Resend link")
	resend.submit().must(http.StatusOK, "The signing link went to")

	void := status.form("request-void", "Void")
	void.submit().must(http.StatusOK, "Give a reason.")
	void.set("reason", "Terms changed").submit().must(http.StatusOK, "Voided. The signing links no longer work.")
	status.get(status.path).must(http.StatusOK, "Void reason: Terms changed")
	if strings.Contains(status.body, "Resend link") || strings.Contains(status.body, `action="request-void"`) {
		t.Fatal("a voided request still offers resend or void")
	}
	// The home tab lists it, and a notification's link opens it.
	d.openTab(coretest.Staff, "requests", nil).must(http.StatusOK, "Letter", "Sample v. Placeholder")
	d.openTab(coretest.Staff, "requests", url.Values{"status": {"voided"}}).must(http.StatusOK, "Letter")
	id := d.text(`SELECT id FROM document_requests ORDER BY sent_at DESC LIMIT 1`)
	d.openTab(coretest.Staff, "requests", url.Values{"request_id": {id}}).must(http.StatusOK, "Void reason: Terms changed")
	d.openItem(coretest.Staff, "signature-requests", d.matter).must(http.StatusOK, "Letter", "Send for signature")
}

// Walls and secrets on the screens: a user outside a matter's wall can't open its send or
// placement screen, its page pictures, its page sizes or its request; no page carries a
// module secret.
func TestCoreDocSigScreensWalled(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	walled := d.c.Walled
	pdf := d.upload(d.c.Attorney, walled, "Walled.pdf", "application/pdf", letterPages)

	place := d.openItem(coretest.Attorney, "send-for-signature", walled).must(http.StatusOK, "Walled.pdf")
	place = place.get(place.path+"&"+url.Values{"file_id": {pdf}}.Encode()).follow("Place the fields").must(http.StatusOK, "Page 2 of 2")
	img := regexp.MustCompile(`<img src="([^"]+)"`).FindStringSubmatch(place.body)
	if img == nil {
		t.Fatal("no page picture")
	}
	src := html.UnescapeString(img[1])
	q, _ := url.ParseQuery(src[strings.Index(src, "?")+1:])

	// Staff are outside the wall.
	if r := d.openItem(coretest.Staff, "send-for-signature", walled); r.code == http.StatusOK && strings.Contains(r.body, "Walled.pdf") {
		t.Fatal("staff opened the walled matter's send screen")
	}
	for _, path := range []string{"/matter/place", "/matter/sign"} {
		r := d.page(path, coretest.Staff, url.Values{"file_id": {pdf}, "matter_id": {walled}})
		if r.status != http.StatusNotFound || strings.Contains(string(r.body), "Walled.pdf") {
			t.Fatalf("%s outside the wall: %d %s", path, r.status, r.body)
		}
	}
	r := d.page("/matter/page-image", coretest.Staff, url.Values{"render": {q.Get("render")}, "page": {"1"}})
	if r.status != http.StatusNotFound || bytes.HasPrefix(r.body, []byte("\x89PNG")) {
		t.Fatalf("page picture outside the wall: %d", r.status)
	}
	if r := d.api(http.MethodGet, "/api/files/"+pdf+"/pages", coretest.Staff, nil); r.status != http.StatusNotFound {
		t.Fatalf("pages outside the wall: %d %s", r.status, r.body)
	}
	if r := d.api(http.MethodGet, "/api/files/"+pdf+"/pages", coretest.Attorney, nil); r.status != http.StatusOK || len(list(r.json(t))) != 2 {
		t.Fatalf("pages inside the wall: %d %s", r.status, r.body)
	}

	tagged := d.upload(d.c.Attorney, walled, "Walled tagged.pdf", "application/pdf", []byte(taggedPDF))
	contact := d.contact(d.c.Attorney, walled, "Jordan", "Testwell", "jordan@example.test", "", "client")
	g := d.api(http.MethodPost, "/api/requests", coretest.Attorney, map[string]any{"matter_id": walled, "file_id": tagged, "as_is": true,
		"title": "Walled letter", "signers": []map[string]any{{"role": "Client", "contact_id": contact}}})
	if g.status != http.StatusCreated {
		t.Fatalf("walled send: %d %s", g.status, g.body)
	}
	id := g.str(t, "id")
	if r := d.page("/tab/request", coretest.Staff, url.Values{"request_id": {id}}); r.status != http.StatusNotFound || strings.Contains(string(r.body), "Walled letter") {
		t.Fatalf("request outside the wall: %d %s", r.status, r.body)
	}
	if tab := d.openTab(coretest.Staff, "requests", nil); strings.Contains(tab.body, "Walled letter") {
		t.Fatal("the requests tab lists a walled request to staff")
	}
	inside := d.openTab(coretest.Attorney, "requests", url.Values{"request_id": {id}}).must(http.StatusOK, "Walled letter", "Jordan Testwell")

	// No page carries a module secret.
	for name, body := range map[string]string{"placement": place.body, "status": inside.body,
		"templates": d.openTab(coretest.Admin, "templates", nil).body} {
		d.noSecrets(name+" page", body)
	}
}
