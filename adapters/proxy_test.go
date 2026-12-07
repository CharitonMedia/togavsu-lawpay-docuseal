package adapters

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// ProxyFromEnvironment caches the process environment, so use a fresh process.
// A local proxy refuses CONNECT: observing each attempt proves the live default
// clients use HTTPS_PROXY without contacting any provider or resolving its DNS.
func TestOutboundHTTPSProxy(t *testing.T) {
	if os.Getenv("DOCUSEAL_PROXY_TEST_CHILD") == "1" {
		ctx := context.Background()
		if _, err := NewLawPayHTTP("https://lawpay.invalid/v1", t.Name(), nil).Transaction(ctx, "42"); err == nil {
			t.Fatal("LawPay unexpectedly passed the refusing proxy")
		}
		d := NewDocuSealHTTP("https://api.docuseal.com", t.Name(), nil)
		if err := d.Template(ctx, 1); err == nil {
			t.Fatal("DocuSeal API unexpectedly passed the refusing proxy")
		}
		if _, err := d.download(ctx, "https://docuseal.com/file"); err == nil {
			t.Fatal("document download unexpectedly passed the refusing proxy")
		}
		return
	}
	var mu sync.Mutex
	connects := map[string]int{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("proxy method %s, want CONNECT", r.Method)
		}
		mu.Lock()
		connects[r.Host]++
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOutboundHTTPSProxy$")
	for _, value := range os.Environ() {
		name, _, _ := strings.Cut(value, "=")
		switch strings.ToUpper(name) {
		case "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY", "REQUEST_METHOD", "DOCUSEAL_PROXY_TEST_CHILD":
			continue
		}
		cmd.Env = append(cmd.Env, value)
	}
	cmd.Env = append(cmd.Env, "DOCUSEAL_PROXY_TEST_CHILD=1", "HTTPS_PROXY="+proxy.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("proxy subprocess: %v\n%s", err, out)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, host := range []string{"lawpay.invalid:443", "api.docuseal.com:443", "docuseal.com:443"} {
		if connects[host] != 1 {
			t.Errorf("proxy CONNECT count for %s: %d, want 1", host, connects[host])
		}
	}
}
