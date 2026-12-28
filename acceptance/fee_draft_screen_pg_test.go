package acceptance

import (
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
	"net/http"
	"testing"
)

func TestFeeAgreementDraftBackAndEdit(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "free"})
	panel := d.openItem(coretest.Staff, "fee-agreement", d.matter).must(http.StatusOK)
	form := panel.form("fee-agreement", "Save draft")
	saved := form.set("fee_type", "hourly").set("amount", "254.73").
		set("services_description", "Synthetic services").set("case_number", "CV-123").
		check("new_case", "true", true).submit().must(http.StatusOK, "Draft saved.")
	back := ""
	for _, link := range saved.links() {
		if link[1] == "Back" {
			back = link[0]
			break
		}
	}
	if back == "" {
		t.Fatal("missing Back link")
	}
	// Follow the authenticated link within the same staff sandbox.
	reopened := saved.follow("Back").must(http.StatusOK)
	editor := reopened.form("fee-agreement", "Save draft")
	if editor.field("id").value == "" || !selected(editor.field("fee_type"), "hourly") ||
		editor.field("amount").value != "254.73" || editor.field("services_description").value != "Synthetic services" ||
		editor.field("case_number").value != "CV-123" || !editor.field("new_case").checked {
		t.Fatal("saved editor fields were not restored")
	}
	editor.set("amount", "300.00").submit().must(http.StatusOK, "Draft saved.")
	again := d.openItem(coretest.Staff, "fee-agreement", d.matter).must(http.StatusOK).form("fee-agreement", "Save draft")
	if again.field("amount").value != "300.00" || again.field("id").value != editor.field("id").value {
		t.Fatal("editing did not preserve draft identity and update amount")
	}
}
