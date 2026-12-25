package lawpaydocuseal

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A refused send redraws the form from a fresh list of the matter's people. When that
// list comes back in another order, or with someone new on it, each person keeps the
// role, the tick and the delivery the staff user posted for them, and a refusal about
// one signer lands beside that signer.
func TestOverlaySendKeepsPostedValuesWithTheirPerson(t *testing.T) {
	posted := url.Values{"signer_count": {"2"}, "title": {"Corrected title"},
		"signer_0_person": {"contact:avery"}, "signer_0_role": {"Client"}, "signer_0_include_shown": {"true"},
		"signer_0_include": {"true"}, "signer_0_email": {"true"}, "signer_0_order": {"1"},
		"signer_1_person": {"contact:taylor"}, "signer_1_role": {"Opposing party"}, "signer_1_include_shown": {"true"},
		"signer_1_text": {"true"}, "signer_1_order": {"2"}}
	r := httptest.NewRequest(http.MethodPost, "/matter/sign", strings.NewReader(posted.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	fresh := func(i int, person, role string, client bool) signerRow {
		return signerRow{Index: i, Role: role, ShowInclude: true, Include: client, Person: person, PersonFixed: true, Email: true}
	}
	// Taylor now comes first, and Jordan joined the matter after the form was drawn.
	f := sendForm{FieldErrors: map[string]string{}, Signers: []signerRow{fresh(0, "contact:taylor", "Opposing party", false),
		fresh(1, "contact:jordan", "Witness", false), fresh(2, "contact:avery", "Client", true)}}
	f = overlaySend(f, r, invalidInput("validation_failed", "Tick at least one way the link goes.", "signers[0].deliver_by"))

	taylor, jordan, avery := f.Signers[0], f.Signers[1], f.Signers[2]
	if avery.Person != "contact:avery" || avery.Role != "Client" || !avery.Include || !avery.Email || avery.Text || avery.Order != "1" {
		t.Fatalf("the client's row lost what was posted for the client: %+v", avery)
	}
	if taylor.Person != "contact:taylor" || taylor.Role != "Opposing party" || taylor.Include || taylor.Email || !taylor.Text || taylor.Order != "2" {
		t.Fatalf("the other party's row took another person's posted values: %+v", taylor)
	}
	if jordan.Role != "Witness" || jordan.Include || !jordan.Email || jordan.Text || jordan.Order != "" {
		t.Fatalf("a person the posted form didn't have took posted values: %+v", jordan)
	}
	// signers[0] is the only signer sent, the client.
	if avery.Error == "" || taylor.Error != "" || jordan.Error != "" || f.Title != "Corrected title" {
		t.Fatalf("the refusal is beside the wrong signer: %+v", f.Signers)
	}
}
