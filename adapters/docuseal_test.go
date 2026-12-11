package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testResponse(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

// Exercise each public PDF path, including CompletedPDF's first-document fallback.
// The transport records actual requests so a refusal must happen before any fetch.
func TestDocuSealDocumentDownloads(t *testing.T) {
	for _, tc := range []struct {
		name, base, target, redirect, refusal string
		fetches                               int
	}{
		{name: "self hosted LAN", base: "https://192.168.1.20", target: "https://192.168.1.20/file", fetches: 1},
		{name: "self hosted DNS", base: "https://sign.firm.lan", target: "https://sign.firm.lan/file", fetches: 1},
		{name: "relative same host", base: "https://sign.firm.lan", target: "/file", fetches: 1},
		{name: "US cloud", base: "https://api.docuseal.com", target: "https://docuseal.com/file", fetches: 1},
		{name: "EU cloud", base: "https://api.docuseal.eu", target: "https://docuseal.eu/file", fetches: 1},
		{name: "cloud base host", base: "https://api.docuseal.com", target: "https://api.docuseal.com/file", fetches: 1},
		{name: "case insensitive", base: "https://API.DOCUSEAL.COM", target: "https://DOCUSEAL.COM/file", fetches: 1},
		{name: "off host", base: "https://sign.firm.lan", target: "https://outside.invalid/file?token=private", refusal: "host is outside"},
		{name: "US cloud off host", base: "https://api.docuseal.com", target: "https://outside.invalid/file?token=private", refusal: "host is outside"},
		{name: "EU cloud off host", base: "https://api.docuseal.eu", target: "https://outside.invalid/file?token=private", refusal: "host is outside"},
		{name: "self hosted cannot use cloud files", base: "https://sign.firm.lan", target: "https://docuseal.com/file", refusal: "host is outside"},
		{name: "cloud suffix lookalike", base: "https://api.docuseal.com.evil.invalid", target: "https://docuseal.com/file", refusal: "host is outside"},
		{name: "download subdomain", base: "https://api.docuseal.com", target: "https://files.docuseal.com/file", refusal: "host is outside"},
		{name: "download suffix lookalike", base: "https://api.docuseal.com", target: "https://docuseal.com.evil.invalid/file", refusal: "host is outside"},
		{name: "plain HTTP", base: "https://sign.firm.lan", target: "http://sign.firm.lan/file", refusal: "HTTPS is required"},
		{name: "URL credentials", base: "https://sign.firm.lan", target: "https://user:private@sign.firm.lan/file", refusal: "URL credentials"},
		{name: "invalid URL", base: "https://sign.firm.lan", target: "https://sign.firm.lan/%private", refusal: "invalid document URL"},
		{name: "off host redirect", base: "https://sign.firm.lan", target: "https://sign.firm.lan/redirect", redirect: "https://outside.invalid/file?token=private", fetches: 1, refusal: "host is outside"},
		{name: "US cloud API off host redirect", base: "https://api.docuseal.com", target: "https://api.docuseal.com/redirect", redirect: "https://outside.invalid/file?token=private", fetches: 1, refusal: "host is outside"},
		{name: "EU cloud API off host redirect", base: "https://api.docuseal.eu", target: "https://api.docuseal.eu/redirect", redirect: "https://outside.invalid/file?token=private", fetches: 1, refusal: "host is outside"},
		{name: "US cloud file off host redirect", base: "https://api.docuseal.com", target: "https://docuseal.com/redirect", redirect: "https://outside.invalid/file?token=private", fetches: 1, refusal: "host is outside"},
		{name: "EU cloud file off host redirect", base: "https://api.docuseal.eu", target: "https://docuseal.eu/redirect", redirect: "https://outside.invalid/file?token=private", fetches: 1, refusal: "host is outside"},
		{name: "HTTP redirect", base: "https://sign.firm.lan", target: "https://sign.firm.lan/redirect", redirect: "http://sign.firm.lan/file", fetches: 1, refusal: "HTTPS is required"},
		{name: "same host redirect", base: "https://sign.firm.lan", target: "https://sign.firm.lan/redirect", redirect: "/file", fetches: 2},
		{name: "cloud redirect strips key", base: "https://api.docuseal.com", target: "https://api.docuseal.com/redirect", redirect: "https://docuseal.com/file", fetches: 2},
		{name: "cloud file redirect", base: "https://api.docuseal.eu", target: "https://docuseal.eu/redirect", redirect: "https://docuseal.com/file", fetches: 2},
		{name: "cloud redirect restores base key", base: "https://api.docuseal.eu", target: "https://docuseal.eu/redirect", redirect: "https://api.docuseal.eu/file", fetches: 2},
	} {
		for _, variant := range []string{"current", "completed combined", "completed fallback"} {
			t.Run(tc.name+"/"+variant, func(t *testing.T) {
				key := t.Name()
				var logs bytes.Buffer
				apiCalls, fetches := 0, 0
				client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					wantKey := ""
					if strings.EqualFold(r.URL.Scheme+"://"+r.URL.Host, tc.base) {
						wantKey = key
					}
					if got := r.Header.Get("X-Auth-Token"); got != wantKey {
						t.Error("API key did not follow the base-host rule")
					}
					if strings.HasPrefix(r.URL.Path, "/api/submissions/") {
						apiCalls++
						obj := map[string]any{"documents": []map[string]string{{"url": tc.target}}}
						if variant == "completed combined" {
							obj["combined_document_url"] = tc.target
						}
						body, err := json.Marshal(obj)
						if err != nil {
							t.Fatal(err)
						}
						return testResponse(r, http.StatusOK, string(body)), nil
					}
					fetches++
					if tc.redirect != "" && r.URL.Path == "/redirect" {
						resp := testResponse(r, http.StatusFound, "")
						resp.Header.Set("Location", tc.redirect)
						return resp, nil
					}
					return testResponse(r, http.StatusOK, "%PDF-test"), nil
				})}
				d := NewDocuSealHTTP(tc.base, key, client)
				d.Logf = func(format string, args ...any) { fmt.Fprintf(&logs, format+"\n", args...) }
				read := d.CompletedPDF
				if variant == "current" {
					read = d.CurrentPDF
				}
				pdf, err := read(context.Background(), "42")
				if tc.refusal == "" {
					if err != nil || string(pdf) != "%PDF-test" {
						t.Fatalf("download = %q, %v", pdf, err)
					}
					if logs.Len() != 0 {
						t.Errorf("successful download logged a refusal: %s", logs.String())
					}
				} else {
					if err == nil || !strings.Contains(err.Error(), tc.refusal) || len(pdf) != 0 {
						t.Errorf("expected refusal %q, got %q, %v", tc.refusal, pdf, err)
					}
					if !strings.Contains(logs.String(), tc.refusal) || strings.Contains(logs.String(), "private") || strings.Contains(logs.String(), key) {
						t.Errorf("missing reason or sensitive refusal log: %s", logs.String())
					}
				}
				if apiCalls != 1 || fetches != tc.fetches {
					t.Errorf("API calls %d, file fetches %d; want 1, %d", apiCalls, fetches, tc.fetches)
				}
				if client.CheckRedirect != nil {
					t.Error("adapter mutated the caller's client")
				}
			})
		}
	}
}

func TestDocuSealAPIKeyOnRedirect(t *testing.T) {
	for _, target := range []string{"https://docuseal.com/template", "https://files.api.docuseal.com/template", "/template"} {
		t.Run(target, func(t *testing.T) {
			key := t.Name()
			calls, redirects := 0, 0
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				wantKey := ""
				if r.URL.Host == "api.docuseal.com" {
					wantKey = key
				}
				if r.Header.Get("X-Auth-Token") != wantKey {
					t.Error("API redirect leaked or lost the API key")
				}
				if calls == 1 {
					resp := testResponse(r, http.StatusFound, "")
					resp.Header.Set("Location", target)
					return resp, nil
				}
				return testResponse(r, http.StatusOK, "{}"), nil
			}), CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				redirects++
				return nil
			}}
			d := NewDocuSealHTTP("https://api.docuseal.com", key, client)
			if err := d.Template(context.Background(), 1); err != nil {
				t.Fatal(err)
			}
			if calls != 2 || redirects != 1 {
				t.Fatalf("requests %d, caller redirect checks %d", calls, redirects)
			}
		})
	}
}

func TestPinnedDocuSealArchiveRejectsOtherOrigin(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		res := testResponse(r, http.StatusTemporaryRedirect, "")
		res.Header.Set("Location", "https://other.example.com/api/submissions/123")
		return res, nil
	})}
	d := NewDocuSealHTTP("https://sign.example.com", t.Name(), client).PinAPIOrigin()
	if err := d.Archive(t.Context(), "123"); err == nil || calls != 1 {
		t.Fatalf("archive followed an instance redirect: calls=%d, err=%v", calls, err)
	}
}

func TestDocuSealPreservesRedirectRefusal(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := testResponse(r, http.StatusFound, "")
		resp.Header.Set("Location", "/file")
		return resp, nil
	}), CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	d := NewDocuSealHTTP("https://sign.firm.lan", t.Name(), client)
	if _, err := d.download(context.Background(), "https://sign.firm.lan/redirect"); err == nil {
		t.Fatal("ignored the caller's redirect refusal")
	}
}

func TestDocuSealPreservesDefaultRedirectCap(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		resp := testResponse(r, http.StatusFound, "")
		resp.Header.Set("Location", "/loop")
		return resp, nil
	})}
	d := NewDocuSealHTTP("https://sign.firm.lan", t.Name(), client)
	_, err := d.download(context.Background(), "https://sign.firm.lan/loop")
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") || calls != 10 {
		t.Fatalf("default redirect cap: calls %d, error %v", calls, err)
	}
}
