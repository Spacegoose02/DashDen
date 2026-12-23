package dynacat

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func hangingApp(t *testing.T) (*application, chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/hang") {
			<-release
		}
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	widget := func(path string) string {
		return fmt.Sprintf("{type: custom-api, title: %s, url: %s/%s, template: 'loaded %s'}", path, srv.URL, path, path)
	}
	cfg, err := newConfigFromYAML([]byte(`server:
  db-path: ` + t.TempDir() + `/db.sqlite
pages:
  - name: Stuck
    columns:
      - size: full
        widgets:
          - ` + widget("quick") + `
          - ` + widget("hang1") + `
          - type: group
            widgets:
              - ` + widget("hang2") + `
              - ` + widget("quick2") + `
  - name: Fine
    columns:
      - size: full
        widgets:
          - ` + widget("quick3") + `
`))
	if err != nil {
		t.Fatal(err)
	}
	app, err := newApplication(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return app, release
}

func nextUpdate(t *testing.T, c *sseClient) string {
	t.Helper()
	select {
	case msg := <-c.ch:
		return msg
	case <-time.After(3 * time.Second):
		t.Fatal("no live update arrived")
		return ""
	}
}

func TestHangingWidgetDoesNotHoldUpOthers(t *testing.T) {
	app, release := hangingApp(t)
	defer func(d time.Duration) { pageWidgetWait = d }(pageWidgetWait)
	pageWidgetWait = 200 * time.Millisecond

	screen := &sseClient{ch: make(chan string, 64)}
	app.sseClients[screen] = struct{}{}
	app.sseCheckAndPushUpdates(context.Background())

	got := nextUpdate(t, screen) + nextUpdate(t, screen) + nextUpdate(t, screen)
	for _, want := range []string{"loaded quick", "loaded quick2", "loaded quick3"} {
		if !strings.Contains(got, want) {
			t.Errorf("%s should have been sent while others hang", want)
		}
	}

	load := func() (string, time.Duration) {
		r := httptest.NewRequest("GET", "/api/pages/stuck/content/", nil)
		r.SetPathValue("page", "stuck")
		rec := httptest.NewRecorder()
		start := time.Now()
		app.handlePageContentRequest(rec, r)
		return rec.Body.String(), time.Since(start)
	}

	body, took := load()
	if took > 2*time.Second {
		t.Errorf("the page took %s", took)
	}
	if !strings.Contains(body, "widget-still-loading") || !strings.Contains(body, "hang1") {
		t.Errorf("widgets without data should be placeholders: %s", body)
	}

	close(release)
	got = nextUpdate(t, screen) + nextUpdate(t, screen)
	if !strings.Contains(got, "loaded hang1") || !strings.Contains(got, "loaded hang2") {
		t.Errorf("late widgets should arrive when they're done: %s", got)
	}

	// Locked again by something slow: the last HTML is served.
	pg := app.slugToPage["stuck"]
	pg.mu.Lock()
	body, _ = load()
	pg.mu.Unlock()
	for _, want := range []string{"loaded quick", "loaded hang1", "loaded hang2"} {
		if !strings.Contains(body, want) {
			t.Errorf("snapshot is missing %q", want)
		}
	}
}
