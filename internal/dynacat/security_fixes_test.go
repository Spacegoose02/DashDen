package dynacat

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEditorIsAdminOnlyOnceHouseholdHasAdmin(t *testing.T) {
	a := newHouseholdTestApp(t)
	a.EditorEnabled = true
	a.EditorRequiresLogin = true
	a.Config.Server.AllowEditing = true

	cases := map[string]bool{"mom": true, "ava": false, "stranger": false}
	for who, want := range cases {
		u := a.getAuthenticatedUser(httptest.NewRecorder(), proxyRequest("10.0.0.5:1", map[string]string{"Remote-User": who}))
		if got := a.userCanEditAnything(u); got != want {
			t.Errorf("%s: editor = %v, want %v", who, got, want)
		}
	}

	// editing-groups can't open it up to non-admins either.
	a.Config.Server.EditingGroups = []string{"kid"}
	u := a.getAuthenticatedUser(httptest.NewRecorder(), proxyRequest("10.0.0.5:1", map[string]string{"Remote-User": "ava"}))
	if a.userCanEditAnything(u) {
		t.Error("a kid listed in editing-groups could use the editor")
	}

	// Without a household admin the old rules still apply.
	a.Config.Household.Members["mom"].Role = householdRoleAdult
	a.Config.Server.EditingGroups = nil
	if !a.userCanEditAnything(u) {
		t.Error("without an admin, a signed-in person should still be able to edit")
	}
}

func dockerControllerCall(t *testing.T, a *application, widget *dockerControllerWidget, user, action string) int {
	t.Helper()
	r := proxyRequest("10.0.0.5:1", map[string]string{"Remote-User": user})
	r.Method = http.MethodPost
	r.SetPathValue("action", action)
	w := httptest.NewRecorder()
	widget.handleRequest(w, r)
	return w.Code
}

func TestDockerControllerNeedsAdmin(t *testing.T) {
	a := newHouseholdTestApp(t)
	widget := &dockerControllerWidget{SockPath: "/nonexistent.sock"}
	widget.Providers = &widgetProviders{app: a}

	if code := dockerControllerCall(t, a, widget, "ava", "containers/abc123/stop"); code != http.StatusForbidden {
		t.Errorf("kid stopping a container: status %d, want 403", code)
	}
	if code := dockerControllerCall(t, a, widget, "mom", "containers/abc123/stop"); code == http.StatusForbidden {
		t.Errorf("admin stopping a container was refused")
	}
	if code := dockerControllerCall(t, a, widget, "mom", "containers/abc123/remove"); code != http.StatusForbidden {
		t.Errorf("remove without allow-remove: status %d, want 403", code)
	}
	if code := dockerControllerCall(t, a, widget, "mom", "images/abc123/remove"); code != http.StatusForbidden {
		t.Errorf("image remove without allow-remove: status %d, want 403", code)
	}

	widget.ActionGroups = []string{"gamers"}
	if code := dockerControllerCall(t, a, widget, "ava", "containers/abc123/stop"); code == http.StatusForbidden {
		t.Errorf("ava is in action-groups but was refused")
	}
}

func TestRemoteTemplateCannotReadDashDenKeys(t *testing.T) {
	t.Setenv("DASHDEN_AUTH_SECRET", "do-not-leak")
	t.Setenv("SONARR_KEY", "fine")

	if _, err := parseEnvVariablesOnly([]byte("url: https://example.com/?k=${DASHDEN_AUTH_SECRET}")); err == nil {
		t.Error("a remote template could read DASHDEN_AUTH_SECRET")
	}
	out, err := parseEnvVariablesOnly([]byte("url: https://example.com/?k=${SONARR_KEY}"))
	if err != nil || !strings.Contains(string(out), "fine") {
		t.Errorf("ordinary variables should still expand, got %q, %v", out, err)
	}
	// The config itself may still use them.
	out, err = parseConfigVariables([]byte("secret-key: ${DASHDEN_AUTH_SECRET}"))
	if err != nil || !strings.Contains(string(out), "do-not-leak") {
		t.Errorf("the config should still expand DashDen's keys, got %q, %v", out, err)
	}
}

func TestOIDCClaimTrue(t *testing.T) {
	for v, want := range map[any]bool{true: true, false: false, "true": true, "false": false, 1.0: false} {
		if oidcClaimTrue(v) != want {
			t.Errorf("oidcClaimTrue(%v) != %v", v, want)
		}
	}
}

func TestRecoveryPageIsRateLimited(t *testing.T) {
	t.Setenv(recoveryEnvVar, "a-long-recovery-code-123")
	a := &application{}
	var last int
	for i := 0; i < AUTH_RATE_LIMIT_MAX_ATTEMPTS+1; i++ {
		r := httptest.NewRequest(http.MethodPost, "/settings/recover", strings.NewReader("code=wrong"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.RemoteAddr = "192.0.2.7:1"
		w := httptest.NewRecorder()
		a.handleRecoveryPage(w, r)
		last = w.Code
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("after %d wrong codes status = %d, want 429", AUTH_RATE_LIMIT_MAX_ATTEMPTS+1, last)
	}
}
