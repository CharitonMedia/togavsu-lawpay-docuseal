package lawpaydocuseal

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The batch 3 contract files copied into docs/contracts/ from the core's batch 3
// contracts folder. A copy is never edited here: a change lands in the core first
// and the copy follows (CU3-01). signature.request.v1.md is this module's own
// batch 2 contract and isn't one of these copies.
var contractCopies = map[string]string{
	"sms.provider.v1.md":  "e3f535b28203c2026130d5260c0674adfc984b848be9c99b66773185c4b811f3",
	"sms.send.v1.md":      "6fc5dc45a065fc156067cbf298109c2770101a2ae9b0ca963883d9b762807f73",
	"payment.plans.v1.md": "8f38d3cab8e387850f3a44dfc357b20e919836ab33f07a1e81151213dc7cd024",
	"README.md":           "a027676b7a5a95497579ef0a288c6473392ccb46a49328f7272e7953e3a3392d",
}

// TestContractCopiesUnchanged fails when a copy in docs/contracts/ differs from the
// core's file at the pinned core revision. Until the pinned core ships the batch 3
// contracts folder, it holds each copy to the text it was built from.
func TestContractCopiesUnchanged(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/CharitonMedia/togavsu").Output()
	if err != nil {
		t.Fatalf("find the pinned core: %v", err)
	}
	coreDir := strings.TrimSpace(string(out))
	for name, want := range contractCopies {
		local, err := os.ReadFile(filepath.Join("docs", "contracts", name))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(local)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("docs/contracts/%s was edited; change the core's copy first", name)
		}
		core, err := os.ReadFile(filepath.Join(coreDir, "docs", "modules", "contracts", name))
		if err != nil {
			t.Logf("the pinned core doesn't ship docs/modules/contracts/%s yet", name)
			continue
		}
		if !bytes.Equal(core, local) {
			t.Errorf("docs/contracts/%s differs from the pinned core's copy", name)
		}
	}
}
