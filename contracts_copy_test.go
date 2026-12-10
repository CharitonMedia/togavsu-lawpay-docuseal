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
	"sms.provider.v1.md":  "78646e5386678cfc7ba488e9d014d5b38cd2808788cbe7a109c8a43c07440d4c",
	"sms.send.v1.md":      "fbbf046311f3e99c4158a22d8d0a0b96f2af12f8be4ec60a4fe9058fb724fac1",
	"payment.plans.v1.md": "ef3336d147b546efe14d313d47d656a02d5a36baffb568f0dd96e3950cbf5be1",
	"README.md":           "749eab42e32c2f253816f7c9056d85491fa2497c8648214a6758809a709ea82e",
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
