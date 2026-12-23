//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestBrowser connects to /browser/mcp and opens a page. It needs the browser
// stack and its way out to the internet, so it runs only when asked for with
// E2E_BROWSER=1; the messaging suite does not depend on it.
func TestBrowser(t *testing.T) {
	if os.Getenv("E2E_BROWSER") == "" {
		t.Skip("E2E_BROWSER unset")
	}
	e := load(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	began := time.Now()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   e.baseURL + "/browser/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: e.token(t)}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = session.Close() }()
	t.Logf("connected in %v", time.Since(began).Round(100*time.Millisecond))

	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) < 10 {
		t.Fatalf("tools: %v", err)
	}
	for _, page := range []struct{ url, want string }{
		{"https://example.com", "Example Domain"},
		{"https://en.wikipedia.org/wiki/Granola", "Granola"},
	} {
		began = time.Now()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "browser_navigate", Arguments: map[string]any{"url": page.url}})
		if err != nil || res.IsError {
			t.Fatalf("open %s: %v %+v", page.url, err, res)
		}
		var text strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		if !strings.Contains(text.String(), page.want) {
			t.Fatalf("%s did not show %q", page.url, page.want)
		}
		t.Logf("opened %s in %v", page.url, time.Since(began).Round(100*time.Millisecond))
	}
}
