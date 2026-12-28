package lawpaydocuseal

import (
	"bytes"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
	"strings"
	"testing"
)

func TestDraftPageRestoresSavedFields(t *testing.T) {
	for _, fee := range []string{"flat", "hourly", "mixed", "contingency", "pro_bono"} {
		t.Run(fee, func(t *testing.T) {
			amount := int64(25473)
			nc := fee == "hourly"
			d := Agreement{FeeAgreement: coreapi.FeeAgreement{ID: "a-1", FeeType: fee, AmountCents: &amount, ServicesDescription: "Synthetic services"}, CaseNumber: "CV-123", NewCase: &nc}
			if fee == "contingency" || fee == "pro_bono" {
				d.AmountCents = nil
			}
			var b bytes.Buffer
			if err := pages.ExecuteTemplate(&b, "panel.draft", data{"MatterID": "m-1", "DraftID": "a-1", "Draft": d}); err != nil {
				t.Fatal(err)
			}
			out := b.String()
			for _, want := range []string{`value="` + fee + `" selected`, "Synthetic services", `value="CV-123"`} {
				if !strings.Contains(out, want) {
					t.Fatalf("missing %q", want)
				}
			}
			if strings.Contains(out, `name="new_case" value="true" checked`) != nc {
				t.Fatal("new case changed")
			}
			if (d.AmountCents != nil) != strings.Contains(out, `value="254.73"`) {
				t.Fatal("amount changed")
			}
		})
	}
	if got := feeAgreementBack("m-1", "synthetic-context"); got != "fee-agreement?context=synthetic-context&matter_id=m-1" {
		t.Fatalf("Back %q", got)
	}
}
