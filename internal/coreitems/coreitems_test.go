package coreitems

import (
	"strings"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"

	lawpaydocuseal "github.com/CharitonMedia/togavsu-lawpay-docuseal"
)

// Install prerequisites must be pending or accepted by the core. Every held part
// must still name an unbuilt item so a criterion cannot run on a partial install.
func TestInstallIsThePendingList(t *testing.T) {
	files, err := lawpaydocuseal.Files()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := modulekit.ParsePending(files[modulekit.PendingFile])
	if err != nil {
		t.Fatal(err)
	}
	ip, err := lawpaydocuseal.Installable()
	if err != nil {
		t.Fatal(err)
	}
	install, pending := map[string]bool{}, map[string]bool{}
	for _, item := range Install {
		install[item] = true
	}
	for _, e := range entries {
		for _, item := range e.Core {
			pending[item] = true
			if !install[item] {
				t.Errorf("pending.yaml %s waits on %s, which is not in Install", e.Part(), item)
			}
		}
	}
	built := map[string]bool{}
	for _, item := range modulekit.Accepts().CoreItems {
		built[item] = true
	}
	for _, item := range Install {
		if !pending[item] && !built[item] {
			t.Errorf("Install needs %s, but it is neither pending nor accepted by the core", item)
		}
	}
	for _, h := range ip.Held {
		for _, item := range h.Pending.Core {
			if _, ok := Unbuilt[item]; !ok {
				t.Errorf("%s is held back for %s, which Unbuilt counts as built", h.Part, item)
			}
		}
	}
}

// A test that names no item still skips while CORE-24 is unbuilt, even once every
// other install item has landed, because the migrations link to core.payment_refunds.
func TestSkipNeedsCore24ForTheInstall(t *testing.T) {
	saved := Unbuilt
	t.Cleanup(func() { Unbuilt = saved })
	Unbuilt = map[string]string{"CORE-24": saved["CORE-24"]}
	if why := Skip(); why != "needs CORE-24 for the install" {
		t.Fatalf("Skip() = %q", why)
	}
	if why := Skip("CORE-25"); why != "needs CORE-24 for the install" {
		t.Fatalf("Skip(CORE-25) = %q", why)
	}
	Unbuilt = map[string]string{}
	if why := Skip("CORE-25"); why != "" {
		t.Fatalf("with every item built: %q", why)
	}
	Unbuilt = map[string]string{"CORE-01": "x", "CORE-24": "y"}
	if why := Skip("CORE-01"); !strings.HasPrefix(why, "needs CORE-01; the install needs CORE-24") {
		t.Fatalf("Skip(CORE-01) = %q", why)
	}
}

// Unbuilt follows the pinned core: an item the core lists as built is never counted as
// unbuilt, so moving the pin can't leave criteria skipping for items that have landed.
func TestUnbuiltFollowsTheCore(t *testing.T) {
	for _, item := range modulekit.Accepts().CoreItems {
		if _, ok := Unbuilt[item]; ok {
			t.Errorf("the core builds %s, but Unbuilt still counts it", item)
		}
	}
	got := unbuilt([]string{"CORE-01"})
	if _, ok := got["CORE-01"]; ok {
		t.Errorf("an accepted item is unbuilt: %v", got)
	}
	if _, ok := got["CORE-24"]; !ok {
		t.Errorf("an item the core doesn't list is built: %v", got)
	}
}
