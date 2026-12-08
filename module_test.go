package lawpaydocuseal

import (
	"strings"
	"testing"
)

// The manifest carries the PRD identity and every setting the module reads.
func TestManifestIdentityAndSettings(t *testing.T) {
	files, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	m := string(files[ManifestFile])
	for _, line := range []string{"id: lawpay-docuseal", `version: "2.0.0"`, "name: DocuSeal signing", "author: Chariton Media", "license: Same as Togavsu", "price: Free"} {
		if !strings.Contains(m, "\n"+line+"\n") {
			t.Errorf("manifest lacks %q", line)
		}
	}
	defaults := manifestDefaults(t)
	for _, k := range []string{"docuseal_api_key", "docuseal_base_url", "docuseal_template_id", "docuseal_webhook_token",
		"firm_signer_email", "firm_signer_name", "reconcile_interval_minutes", "retry_limit", "signing_expire_days"} {
		if _, ok := defaults[k]; !ok {
			t.Errorf("setting %s not in the manifest", k)
		}
	}
	// The payment settings are gone with the payment half: payments run through the
	// LawPay built into the core.
	for k := range defaults {
		if strings.HasPrefix(k, "lawpay_") || strings.Contains(k, "charge") || strings.Contains(k, "pay_") || k == "core_trust_account_id" {
			t.Errorf("payment setting %s still in the manifest", k)
		}
	}
	for _, k := range secretSettings {
		if defaults[k] != "" {
			t.Errorf("secret %s has a default", k)
		}
	}
}
