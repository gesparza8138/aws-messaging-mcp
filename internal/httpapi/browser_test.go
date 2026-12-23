package httpapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gesparza8138/aws-messaging-mcp/internal/auth"
	"github.com/gesparza8138/aws-messaging-mcp/internal/httpapi"
	"github.com/gesparza8138/aws-messaging-mcp/internal/settings"
	"github.com/gesparza8138/aws-messaging-mcp/internal/testkeys"
)

func browserHandler(t *testing.T, resource string, browser http.Handler) (http.Handler, *testkeys.Keys) {
	t.Helper()
	keys, err := testkeys.New(issuer, clientID)
	if err != nil {
		t.Fatal(err)
	}
	return httpapi.NewHandler(httpapi.Config{
		Settings: settings.Settings{PublicBaseURL: "https://x.test", CognitoIssuer: issuer, MCPResourceURL: "https://x.test/mcp/", BrowserResourceURL: resource},
		Verifier: auth.NewVerifier(issuer, []string{clientID}, keys.Provider()),
		Browser:  browser,
	}), keys
}

func get(h http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestBrowserMetadata(t *testing.T) {
	const doc = "/.well-known/oauth-protected-resource/browser/mcp"
	h, _ := browserHandler(t, "https://x.test/browser/mcp", nil)
	rec := get(h, http.MethodGet, doc)
	var body struct {
		Resource string   `json:"resource"`
		Scopes   []string `json:"scopes_supported"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Resource != "https://x.test/browser/mcp" ||
		len(body.Scopes) != 1 || body.Scopes[0] != settings.ScopeBrowser {
		t.Fatalf("%v %s", err, rec.Body)
	}
	// The messaging document must not start asking for the browser scope.
	if rec := get(h, http.MethodGet, "/.well-known/oauth-protected-resource"); strings.Contains(rec.Body.String(), "browser") {
		t.Fatalf("messaging metadata changed: %s", rec.Body)
	}
	off, _ := browserHandler(t, "", nil)
	if rec := get(off, http.MethodGet, doc); rec.Code != http.StatusNotFound {
		t.Fatalf("a stage without a browser served %d", rec.Code)
	}
}

func TestBrowserNeedsSignIn(t *testing.T) {
	called := false
	h, _ := browserHandler(t, "https://x.test/browser/mcp", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	rec := get(h, http.MethodPost, "/browser/mcp")
	if rec.Code != http.StatusUnauthorized || called ||
		!strings.Contains(rec.Header().Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource/browser/mcp") {
		t.Fatalf("%d called=%v %v", rec.Code, called, rec.Header())
	}
}
