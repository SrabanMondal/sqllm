package server

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestPageFilesAreServedWithTheirTypes(t *testing.T) {
	ts := newTestServer(t, Config{Asker: scriptedRun(0)})
	for path, want := range map[string]string{
		"/":        "text/html; charset=utf-8",
		"/app.css": "text/css; charset=utf-8",
		"/app.js":  "text/javascript; charset=utf-8",
	} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(body) == 0 {
			t.Errorf("%s: status %d, %d bytes", path, resp.StatusCode, len(body))
		}
		if got := resp.Header.Get("Content-Type"); got != want {
			t.Errorf("%s: Content-Type %q, want %q", path, got, want)
		}
		if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
			t.Errorf("%s: CSP %q", path, csp)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: no nosniff", path)
		}
	}
	resp, err := http.Get(ts.URL + "/missing.js")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing file: status %d", resp.StatusCode)
	}
}

// TestPageUsesOnlyLocalAssets keeps the page working offline and under a
// strict CSP: no other origins, no inline scripts, styles or handlers.
func TestPageUsesOnlyLocalAssets(t *testing.T) {
	read := func(name string) string {
		b, err := webFS.ReadFile("web/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	html, css, js := read("index.html"), read("app.css"), read("app.js")

	// Every src and every stylesheet/script href is a relative path.
	refs := regexp.MustCompile(`(?i)<(script|link|img|iframe|source|video|audio|object|embed)\b[^>]*?\s(src|href)="([^"]*)"`)
	found := 0
	for _, m := range refs.FindAllStringSubmatch(html, -1) {
		found++
		if strings.Contains(m[3], ":") || strings.HasPrefix(m[3], "//") {
			t.Errorf("non-local asset: %s", m[0])
		}
	}
	if found < 2 {
		t.Errorf("found %d asset references, want app.css and app.js", found)
	}
	for _, bad := range []string{"<style", " style=", " onclick=", " onload=", "<script>"} {
		if strings.Contains(strings.ToLower(html), bad) {
			t.Errorf("index.html has inline %q", bad)
		}
	}
	if strings.Contains(css, "@import") || strings.Contains(css, "url(") {
		t.Error("app.css loads something")
	}
	// The only absolute URL in the script is the SVG namespace.
	for _, u := range regexp.MustCompile(`https?://[^"'\s)]+`).FindAllString(js, -1) {
		if u != "http://www.w3.org/2000/svg" {
			t.Errorf("app.js references %s", u)
		}
	}
	for _, m := range regexp.MustCompile(`fetch\("([^"]*)"`).FindAllStringSubmatch(js, -1) {
		if !strings.HasPrefix(m[1], "/api/") {
			t.Errorf("app.js fetches %s", m[1])
		}
	}
	if strings.Contains(js, "EventSource") {
		t.Error("app.js uses EventSource; /api/ask is a POST stream")
	}
}
