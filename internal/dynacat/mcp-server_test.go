package dynacat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

const (
	mcpMomToken  = "mom-token-0123456789abcdef"
	mcpKidToken  = "kid-token-0123456789abcdef"
	mcpGoneToken = "gone-token-0123456789abcdef"
)

func mcpTestApp(t *testing.T) (*application, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := newConfigFromYAML([]byte(`
server:
  assets-path: ` + dir + `
  db-path: ` + filepath.Join(dir, "dashden.db") + `
auth:
  secret-key: ` + strings.Repeat("A", 86) + `==
  users:
    mom: {password: correct horse}
    kid: {password: correct horse}
household:
  members:
    mom: {role: admin}
    kid: {role: kid}
mcp:
  enabled: true
  tokens:
    - {user: Mom, token: ` + mcpMomToken + `}
    - {user: kid, token: ` + mcpKidToken + `}
    - {user: gone, token: ` + mcpGoneToken + `}
pages:
  - name: Home
    columns:
      - size: full
        widgets:
          - {type: to-do, id: mine, storage: server, per-person: true, title: Mine}
          - {type: to-do, id: shared, storage: server, title: Shared}
          - {type: to-do, title: Browser only}
          - {type: html, source: "<h1>Pizza &amp; games</h1><script>bad()</script><p>at <b>six</b></p>"}
          - type: group
            allowed-groups: [adult]
            widgets:
              - {type: html, title: Presents, source: "a bike"}
  - name: Grown-ups
    allowed-groups: [adult]
    columns:
      - size: full
        widgets:
          - {type: to-do, id: shared, storage: server, title: Shared again}
`))
	if err != nil {
		t.Fatal(err)
	}
	a, err := newApplication(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	a.registerMCPRoutes(mux)
	srv := httptest.NewServer(sameOriginMiddleware(mux))
	t.Cleanup(srv.Close)
	return a, srv
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func mcpConnect(t *testing.T, srv *httptest.Server, token string) (*mcp.ClientSession, error) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + mcpPath,
		HTTPClient: &http.Client{Transport: bearer(token)},
	}, nil)
	if err == nil {
		t.Cleanup(func() { session.Close() })
	}
	return session, err
}

func mcpCall(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), result.IsError
}

func TestMCPNeedsAKnownToken(t *testing.T) {
	_, srv := mcpTestApp(t)
	for name, token := range map[string]string{"none": "", "wrong": "nope", "of someone who's gone": mcpGoneToken} {
		if _, err := mcpConnect(t, srv, token); err == nil {
			t.Errorf("a token %s got in", name)
		}
	}
	resp, err := http.Post(srv.URL+mcpPath, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d without a token", resp.StatusCode)
	}
}

func TestMCPShowsWhatThePersonSees(t *testing.T) {
	a, srv := mcpTestApp(t)
	for list, text := range map[string]string{"mine\x1fmom": "mom only", "mine\x1fkid": "kid only", "shared": "milk"} {
		if err := a.todoStorage.saveTasks(list, []todoTask{{Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	mom, err := mcpConnect(t, srv, mcpMomToken)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := mcpConnect(t, srv, mcpKidToken)
	if err != nil {
		t.Fatal(err)
	}

	tools, err := mom.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 5 {
		t.Fatalf("tools: %v %v", tools, err)
	}
	for _, tool := range tools.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s isn't marked read-only", tool.Name)
		}
	}

	check := func(who string, session *mcp.ClientSession, tool string, args map[string]any, want, hidden []string) {
		t.Helper()
		got, _ := mcpCall(t, session, tool, args)
		for _, s := range want {
			if !strings.Contains(got, s) {
				t.Errorf("%s, %s: missing %q in %s", who, tool, s, got)
			}
		}
		for _, s := range hidden {
			if strings.Contains(got, s) {
				t.Errorf("%s, %s: %q should be hidden in %s", who, tool, s, got)
			}
		}
	}
	check("mom", mom, "list_pages", nil, []string{"grown-ups", "Presents"}, nil)
	check("kid", kid, "list_pages", nil, []string{"home"}, []string{"grown-ups", "Presents", "group"})
	home := map[string]any{"page": "home"}
	check("mom", mom, "read_page", home, []string{"a bike", `Pizza \u0026 games\nat six`}, []string{"bad()"})
	check("kid", kid, "read_page", home, []string{"Pizza"}, []string{"bike"})
	check("mom", mom, "read_todos", nil, []string{"mom only", "milk"}, []string{"kid only"})
	// The shared list is also on a page the kid can't open.
	check("kid", kid, "read_todos", nil, []string{"kid only"}, []string{"mom only", "milk"})

	if _, failed := mcpCall(t, kid, "read_page", map[string]any{"page": "grown-ups"}); !failed {
		t.Error("the kid read the grown-ups page")
	}
	for id, w := range a.widgetByID {
		if w.GetTitle() != "Presents" {
			continue
		}
		args := map[string]any{"widget": newMCPWidget(w, "").ID}
		if got, failed := mcpCall(t, kid, "read_widget", args); !failed {
			t.Errorf("the kid read widget %d: %s", id, got)
		}
		check("mom", mom, "read_widget", args, []string{"a bike"}, nil)
	}
	if _, failed := mcpCall(t, mom, "read_calendar", map[string]any{"month": "1990-01"}); !failed {
		t.Error("a month far away should be refused")
	}
}

func TestMCPIsOffUnlessTurnedOn(t *testing.T) {
	a, _ := mcpTestApp(t)
	a.Config.MCP.Enabled = false
	mux := http.NewServeMux()
	a.registerMCPRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", mcpPath, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestValidateMCPConfig(t *testing.T) {
	good := mcpTokenConfig{User: "mom", Token: mcpMomToken}
	for name, c := range map[string]struct {
		cfg mcpConfig
		ok  bool
	}{
		"off":       {mcpConfig{Tokens: []mcpTokenConfig{{Token: "x"}}}, true},
		"good":      {mcpConfig{Enabled: true, Tokens: []mcpTokenConfig{good}}, true},
		"no tokens": {mcpConfig{Enabled: true}, false},
		"short":     {mcpConfig{Enabled: true, Tokens: []mcpTokenConfig{{User: "mom", Token: "short"}}}, false},
		"twice":     {mcpConfig{Enabled: true, Tokens: []mcpTokenConfig{good, good}}, false},
	} {
		if err := validateMCPConfig(&c.cfg); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRenameInMCPTokens(t *testing.T) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte("mcp:\n  tokens:\n    - user: Mom\n      token: x\n    - user: kid\n      token: y\n"), &doc); err != nil {
		t.Fatal(err)
	}
	renameInMCPTokens(documentRoot(&doc), "mom", "Mum")
	out, _ := yaml.Marshal(&doc)
	if !strings.Contains(string(out), "user: Mum") || !strings.Contains(string(out), "user: kid") {
		t.Fatalf("%s", out)
	}
}

func TestMCPLimits(t *testing.T) {
	got := mcpLimits{text: 5, list: 2}.shorten(map[string]any{
		"Items":    []any{"a", "b", "c", "d"},
		"Long":     "abcdefgh",
		"Image":    "data:image/png;base64,AAAA",
		"BodyHTML": "<p>hi</p>",
	}).(map[string]any)
	if items := got["Items"].([]any); len(items) != 3 || items[2] != "(2 more left out)" {
		t.Errorf("list: %v", items)
	}
	if got["Long"] != "abcde… (shortened)" || strings.Contains(got["Image"].(string), "AAAA") || got["BodyHTML"] != "hi" {
		t.Errorf("%v", got)
	}
}
