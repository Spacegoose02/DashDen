package dynacat

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func passwordApp(t *testing.T) (*application, *user) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("correct horse"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	a := &application{
		PasswordEnabled:        true,
		RequiresAuth:           true,
		authSecretKey:          bytes.Repeat([]byte{7}, AUTH_SECRET_KEY_LENGTH),
		usernameHashToUsername: map[string]string{},
	}
	u := &user{PasswordHash: hash}
	u.usernameHash, err = computeUsernameHash("Sam", string(hash), a.authSecretKey)
	if err != nil {
		t.Fatal(err)
	}
	a.usernameHashToUsername[string(u.usernameHash)] = "Sam"
	a.Config.Auth.Users = map[string]*user{"Sam": u}
	a.Config.Auth.dummyPasswordHash = hash
	return a, u
}

func requestWithSession(method, token string) *http.Request {
	r := httptest.NewRequest(method, "/", nil)
	r.AddCookie(&http.Cookie{Name: AUTH_SESSION_COOKIE_NAME, Value: token})
	return r
}

func TestSignedOutSessionStaysOutAfterRestart(t *testing.T) {
	a, u := passwordApp(t)
	path := filepath.Join(t.TempDir(), "dashden.db")
	saved := revokedSessions
	t.Cleanup(func() { revokedSessions = saved })
	revokedSessions = &revokedSessionStore{}
	revokedSessions.persistTo(path)

	token, err := generateSessionTokenFor(u.usernameHash, a.authSecretKey, time.Now(), true)
	if err != nil {
		t.Fatal(err)
	}
	signedIn := func() bool {
		return a.getSignedInUser(httptest.NewRecorder(), requestWithSession("GET", token)) != nil
	}
	if !signedIn() {
		t.Fatal("a fresh session should work")
	}

	a.handleLogoutRequest(httptest.NewRecorder(), requestWithSession("POST", token))
	if signedIn() {
		t.Fatal("a copied cookie still works after signing out")
	}

	// A restart starts with empty memory and the same database.
	revokedSessionTokens.Clear()
	if !signedIn() {
		t.Fatal("clearing memory should have forgotten the session")
	}
	revokedSessions = &revokedSessionStore{}
	revokedSessions.persistTo(path)
	if signedIn() {
		t.Fatal("a copied cookie works again after a restart")
	}

	// "Stay signed in" sessions last longest, so they have to be remembered as long.
	expires, _ := revokedSessionTokens.Load(sessionKey(token))
	if time.Until(expires.(time.Time)) < AUTH_REMEMBER_VALID_PERIOD-time.Minute {
		t.Fatal("the session would be forgotten before it ends")
	}
}

func TestSessionFromBeforeTheNonceIsReplaced(t *testing.T) {
	a, u := passwordApp(t)
	data := append([]byte{}, u.usernameHash...)
	data = binary.LittleEndian.AppendUint64(data, uint64(time.Now().Add(AUTH_REMEMBER_VALID_PERIOD).Unix())|authRememberFlag)
	h := hmac.New(sha256.New, a.authSecretKey[:AUTH_TOKEN_SECRET_LENGTH])
	h.Write(data)
	old := base64.StdEncoding.EncodeToString(h.Sum(data))

	rec := httptest.NewRecorder()
	if got := a.getSignedInUser(rec, requestWithSession("GET", old)); got == nil || got.Username != "Sam" {
		t.Fatal("an update shouldn't sign people out")
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || len(cookies[0].Value) <= len(old) {
		t.Fatalf("the old session wasn't replaced: %v", cookies)
	}
	if _, _, remember, err := verifySessionTokenFor(cookies[0].Value, a.authSecretKey, time.Now()); err != nil || !remember {
		t.Fatalf("the new session lost Stay signed in: %v", err)
	}
}

func TestPasswordSignInKeepsConfiguredSpelling(t *testing.T) {
	a, _ := passwordApp(t)
	if got := a.verifyUserPassword("sam", "correct horse"); got == nil || got.Username != "Sam" {
		t.Fatalf("got %+v", got)
	}
	if a.verifyUserPassword("stranger", "correct horse") != nil {
		t.Fatal("an unknown name must never sign in")
	}
}

func TestOIDCUsernameTaken(t *testing.T) {
	a, _ := passwordApp(t)
	if !a.oidcUsernameTaken("sam") {
		t.Fatal("a provider account must not take over a password user")
	}
	if a.oidcUsernameTaken("alex") {
		t.Fatal("alex isn't taken")
	}
	a.Config.Household.Members = map[string]*householdMember{"Sam": {}}
	if a.oidcUsernameTaken("sam") {
		t.Fatal("someone with a household profile can use both ways in")
	}
	a.Config.Household.Members = nil
	a.Config.Auth.DisablePassword = true
	if a.oidcUsernameTaken("sam") {
		t.Fatal("without password sign-in there's nobody to take over")
	}
}
