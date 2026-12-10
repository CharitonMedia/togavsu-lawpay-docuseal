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
	"sms.provider.v1.md":  "ede2378e67ac1905cc9e06537db2ddc263b67d55c4a8f88ed204361d985af361",
	"sms.send.v1.md":      "fbbf046311f3e99c4158a22d8d0a0b96f2af12f8be4ec60a4fe9058fb724fac1",
	"payment.plans.v1.md": "8e4c91cb748ee866fe6807fb52947567d50c761ef1c8eae878db1e4a5c1f85ef",
	"README.md":           "7c1ac6992b9826b14393fd3691b591397b2036bc8e0d8bcf8171649b5cd022d0",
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
