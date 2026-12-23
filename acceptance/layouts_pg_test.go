package acceptance

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
)

// Screen layouts (PRD 8.6) against the real core: every staff screen is a layout page the
// core lists for agents, each person's arrangement is theirs, a Customize button in the
// frame changes the drawn order, and a hidden panel on a form screen still sends its
// fields.

var layoutPanelRe = regexp.MustCompile(`<section class="card panel" id="panel-([a-z-]+)"`)

func layoutDrawn(body string) string {
	var ids []string
	for _, m := range layoutPanelRe.FindAllStringSubmatch(body, -1) {
		ids = append(ids, m[1])
	}
	return strings.Join(ids, " ")
}

// layoutOp is the frame's Customize form for op on panel.
func (f *frame) layoutOp(panel, op string) *pageForm {
	f.t.Helper()
	for _, pf := range f.forms() {
		if pf.action != "/m/"+modID+"/layout/panel" {
			continue
		}
		got := map[string]string{}
		for _, c := range pf.fields {
			got[c.name] = c.value
		}
		if got["panel"] == panel && got["op"] == op {
			return pf
		}
	}
	f.t.Fatalf("no %s button for %s on %s: drew %q", op, panel, strings.SplitN(f.path, "?", 2)[0], layoutDrawn(f.body))
	return nil
}

func putLayout(u *coretest.User, page string, order []string, hidden ...string) {
	var ws []map[string]any
	for i, id := range order {
		w := map[string]any{"widget_id": id, "x": 0, "y": i, "w": 8, "h": 1}
		for _, h := range hidden {
			if h == id {
				w["hidden"] = true
			}
		}
		ws = append(ws, w)
	}
	u.Must(http.StatusOK, http.MethodPut, "/api/v1/me/layout?page="+modulekit.LayoutPageID(modID, page), map[string]any{"widgets": ws})
}

func TestCoreLayoutScreens(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "free"})

	// Agents see every screen as a layout page.
	listed := d.c.Staff.Must(http.StatusOK, http.MethodGet, "/api/v1/layout-pages?limit=200", nil).Body
	for _, p := range []string{"agreements", "setup", "requests", "matter-requests", "request", "templates", "template", "fee-agreement", "send", "place"} {
		if !strings.Contains(listed, `"id":"`+modulekit.LayoutPageID(modID, p)+`"`) {
			t.Fatalf("layout page %s not listed", p)
		}
	}

	// The standard screens look like they did: attorneys and staff see the exceptions
	// below the list, each with the setup bar.
	atty := d.openTab(coretest.Attorney, "agreements", nil).must(http.StatusOK, "Signing exceptions")
	if got := layoutDrawn(atty.body); got != "list exceptions" || !strings.Contains(atty.body, `class="page-setups"`) {
		t.Fatalf("attorney standard %q: setup bar %v", got, strings.Contains(atty.body, `class="page-setups"`))
	}
	if got := layoutDrawn(d.openTab(coretest.Staff, "agreements", nil).must(http.StatusOK, "Signing exceptions").body); got != "list exceptions" {
		t.Fatalf("staff standard %q", got)
	}

	// The attorney customizes in the frame: the form posts with the frame's csrf field.
	edit := (&frame{t: t, u: atty.u}).get(atty.path+"&edit=1").must(http.StatusOK, "Move up")
	if r := edit.layoutOp("exceptions", modulekit.PanelUp).submit(); r.code != http.StatusSeeOther {
		t.Fatalf("move: %d", r.code)
	}
	if got := layoutDrawn(d.openTab(coretest.Attorney, "agreements", nil).body); got != "exceptions list" {
		t.Fatalf("attorney after move %q", got)
	}
	if got := layoutDrawn(d.openTab(coretest.Admin, "agreements", nil).body); got != "list exceptions" {
		t.Fatalf("admin changed by the attorney's move %q", got)
	}

	// An agent hides the staff member's filter; the attorney keeps it.
	putLayout(d.c.Staff, "requests", []string{"list", "filters"}, "filters")
	if got := layoutDrawn(d.openTab(coretest.Staff, "requests", nil).must(http.StatusOK).body); got != "list" {
		t.Fatalf("staff requests %q", got)
	}
	if got := layoutDrawn(d.openTab(coretest.Attorney, "requests", nil).must(http.StatusOK).body); got != "filters list" {
		t.Fatalf("attorney requests %q", got)
	}

	// A hidden panel on a form screen still sends what it holds: the saved practice area
	// stays when the admin saves the map with the panel hidden.
	d.docuseal().AddTemplate("Engagement letter", []string{"Client", "Firm"}, []adapters.TemplateField{
		{Name: "Client name", Type: "text", Role: "Client"}, {Name: "Firm signature", Type: "signature", Role: "Firm"}})
	mapPage := d.openTab(coretest.Admin, "templates", nil).must(http.StatusOK, "Engagement letter").follow("Engagement letter")
	mapPage.form("template", "Save").set("name", "Engagement letter").check("practice_area_id", d.c.PracticeArea, true).submit().
		must(http.StatusOK, "Saved.")
	putLayout(d.c.Admin, "template", []string{"name", "areas", "roles", "fields"}, "areas")
	again := (&frame{t: t, u: mapPage.u}).get(mapPage.path).must(http.StatusOK)
	if got := layoutDrawn(again.body); got != "name roles fields" || !strings.Contains(again.body, "hidden-panel-fields") {
		t.Fatalf("map with areas hidden %q: hidden fields kept %v", got, strings.Contains(again.body, "hidden-panel-fields"))
	}
	again.form("template", "Save").set("name", "Engagement letter (flat)").submit().must(http.StatusOK, "Saved.")
	maps := list(d.api(http.MethodGet, "/api/template-maps", coretest.Admin, nil).json(t))
	if len(maps) != 1 || maps[0]["name"] != "Engagement letter (flat)" || fmt.Sprint(maps[0]["practice_area_ids"]) != "["+d.c.PracticeArea+"]" {
		t.Fatalf("map after save with areas hidden %+v", maps)
	}
}
