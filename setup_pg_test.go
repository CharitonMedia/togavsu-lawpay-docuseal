package lawpaydocuseal

import (
	"net/http"
	"testing"
)

// GET /api/setup gives an admin what the DocuSeal setup tab shows, with no secret, and
// refuses a missing or bad context token and every role but admin.
func TestPGSetupAPI(t *testing.T) {
	e := newEnv(t)
	r := e.api(http.MethodGet, "/api/setup", e.admin, nil)
	if r.status != http.StatusOK {
		t.Fatalf("admin: %d %s", r.status, r.body)
	}
	e.noSecrets("GET /api/setup", string(r.body))
	got := r.json(t)
	want := map[string]any{"docuseal": "set", "docuseal_base_url": "https://docuseal.invalid", "settings_link": settingsLink,
		"webhook_path": "/hooks/lawpay-docuseal/docuseal", "webhook_header": "X-Webhook-Token"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}

	// Without the webhook token, DocuSeal isn't set up: the same answer the tab gives.
	e.setting("docuseal_webhook_token", "")
	if s := e.api(http.MethodGet, "/api/setup", e.admin, nil).str(t, "docuseal"); s != "not set up" {
		t.Fatalf("no webhook token: %q", s)
	}

	// A missing or bad context token is unauthenticated.
	if r := e.do(http.MethodGet, e.mod.URL+"/api/setup", nil, nil); r.status != http.StatusUnauthorized || r.str(t, "code") != "unauthenticated" {
		t.Fatalf("no token: %d %s", r.status, r.body)
	}
	if r := e.do(http.MethodGet, e.mod.URL+"/api/setup", map[string]string{"X-Togavsu-Context-Token": "not-a-token"}, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("bad token: %d %s", r.status, r.body)
	}

	// Only an admin reads it.
	for name, u := range map[string]User{"attorney": e.attorney, "staff": e.staff, "accountant": e.accountant, "client": e.client} {
		if r := e.api(http.MethodGet, "/api/setup", u, nil); r.status != http.StatusForbidden || r.str(t, "code") != "forbidden" {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
}
