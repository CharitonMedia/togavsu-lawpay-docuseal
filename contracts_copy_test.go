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
	"sms.send.v1.md":      "c411170121897fbfd264b40e2c6dc9c9aff6164f6d2d09b1b22522acd9fef349",
	"payment.plans.v1.md": "aa598627c0a3df9e2047d7b555ec1e7ae1a67b872a79ecd73f6b910a891e9c17",
	"README.md":           "815d93382de661565a86fa8172d8856f38281edce39479a16336b453a066e220",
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
