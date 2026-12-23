package dynacat

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const AUTH_SESSION_COOKIE_NAME = "session_token"
const AUTH_RATE_LIMIT_WINDOW = 5 * time.Minute
const AUTH_RATE_LIMIT_MAX_ATTEMPTS = 5

const AUTH_TOKEN_SECRET_LENGTH = 32
const AUTH_USERNAME_HASH_LENGTH = 32
const AUTH_SECRET_KEY_LENGTH = AUTH_TOKEN_SECRET_LENGTH + AUTH_USERNAME_HASH_LENGTH
const AUTH_TIMESTAMP_LENGTH = 8
const AUTH_TOKEN_NONCE_LENGTH = 16
const AUTH_TOKEN_DATA_LENGTH = AUTH_USERNAME_HASH_LENGTH + AUTH_TIMESTAMP_LENGTH + AUTH_TOKEN_NONCE_LENGTH
const authLegacyTokenDataLength = AUTH_USERNAME_HASH_LENGTH + AUTH_TIMESTAMP_LENGTH

const AUTH_TOKEN_VALID_PERIOD = 14 * 24 * time.Hour
const AUTH_TOKEN_REGEN_BEFORE = 7 * 24 * time.Hour

// "Stay signed in" sessions last this long without a visit, and are renewed
// while they're used, so a wall tablet stays signed in indefinitely.
const AUTH_REMEMBER_VALID_PERIOD = 90 * 24 * time.Hour
const AUTH_REMEMBER_REGEN_BEFORE = 60 * 24 * time.Hour

// Set in a token's expiry field when it was made with "Stay signed in".
const authRememberFlag = uint64(1) << 62

var loginPageTemplate = mustParseTemplate("login.html", "document.html", "footer.html")

type authenticatedUser struct {
	Username string
	Name     string
	Email    string
	Groups   []string
	IsOIDC   bool
	IsProxy  bool
	// SignInName is the name the sign-in method reported and LinkedBy the
	// linked account it matched, when it differs from Username.
	SignInName string
	LinkedBy   string
	member     *householdMember
}

// DisplayName is the person's full name when the sign-in method sent one.
func (u *authenticatedUser) DisplayName() string {
	if u.Name != "" {
		return u.Name
	}
	return u.Username
}

type doWhenUnauthorized int

const (
	redirectToLogin doWhenUnauthorized = iota
	showUnauthorizedJSON
)

type failedAuthAttempt struct {
	attempts int
	first    time.Time
}

func generateSessionToken(usernameHash []byte, secret []byte, now time.Time) (string, error) {
	return generateSessionTokenFor(usernameHash, secret, now, false)
}

func generateSessionTokenFor(usernameHash []byte, secret []byte, now time.Time, remember bool) (string, error) {
	if len(secret) != AUTH_SECRET_KEY_LENGTH {
		return "", fmt.Errorf("secret key length is not %d bytes", AUTH_SECRET_KEY_LENGTH)
	}

	if len(usernameHash) != AUTH_USERNAME_HASH_LENGTH {
		return "", fmt.Errorf("username hash length is not %d bytes", AUTH_USERNAME_HASH_LENGTH)
	}

	data := make([]byte, AUTH_TOKEN_DATA_LENGTH)
	copy(data, usernameHash)
	period, flag := AUTH_TOKEN_VALID_PERIOD, uint64(0)
	if remember {
		period, flag = AUTH_REMEMBER_VALID_PERIOD, authRememberFlag
	}
	expires := now.Add(period).Unix()
	binary.LittleEndian.PutUint64(data[AUTH_USERNAME_HASH_LENGTH:], uint64(expires)|flag)
	// The nonce keeps a login in the same second as a logout from reissuing the revoked token.
	if _, err := rand.Read(data[AUTH_USERNAME_HASH_LENGTH+AUTH_TIMESTAMP_LENGTH:]); err != nil {
		return "", err
	}

	h := hmac.New(sha256.New, secret[0:AUTH_TOKEN_SECRET_LENGTH])
	h.Write(data)

	signature := h.Sum(nil)
	encodedToken := base64.StdEncoding.EncodeToString(append(data, signature...))

	return encodedToken, nil
}

// Mixing in the credential invalidates old tokens whenever the password changes.
func computeUsernameHash(username string, credential string, secret []byte) ([]byte, error) {
	if len(secret) != AUTH_SECRET_KEY_LENGTH {
		return nil, fmt.Errorf("secret key length is not %d bytes", AUTH_SECRET_KEY_LENGTH)
	}

	h := hmac.New(sha256.New, secret[AUTH_TOKEN_SECRET_LENGTH:])
	h.Write([]byte(username))
	h.Write([]byte{0})
	h.Write([]byte(credential))

	return h.Sum(nil), nil
}

func verifySessionToken(token string, secretBytes []byte, now time.Time) ([]byte, bool, error) {
	hash, regen, _, err := verifySessionTokenFor(token, secretBytes, now)
	return hash, regen, err
}

// verifySessionTokenFor also reports whether the token was made with "Stay
// signed in".
func verifySessionTokenFor(token string, secretBytes []byte, now time.Time) ([]byte, bool, bool, error) {
	// Strict rejects non-zero padding bits, so a revoked token can't be re-encoded into a string the denylist doesn't know.
	tokenBytes, err := base64.StdEncoding.Strict().DecodeString(token)
	if err != nil {
		return nil, false, false, err
	}

	// DashDen: tokens made before the nonce was added are still accepted, and replaced on their next visit.
	dataLength := len(tokenBytes) - sha256.Size
	legacy := dataLength == authLegacyTokenDataLength
	if !legacy && dataLength != AUTH_TOKEN_DATA_LENGTH {
		return nil, false, false, fmt.Errorf("token length is invalid")
	}

	if len(secretBytes) != AUTH_SECRET_KEY_LENGTH {
		return nil, false, false, fmt.Errorf("secret key length is not %d bytes", AUTH_SECRET_KEY_LENGTH)
	}

	usernameHashBytes := tokenBytes[0:AUTH_USERNAME_HASH_LENGTH]
	timestampBytes := tokenBytes[AUTH_USERNAME_HASH_LENGTH : AUTH_USERNAME_HASH_LENGTH+AUTH_TIMESTAMP_LENGTH]
	providedSignatureBytes := tokenBytes[dataLength:]

	h := hmac.New(sha256.New, secretBytes[0:32])
	h.Write(tokenBytes[0:dataLength])
	expectedSignatureBytes := h.Sum(nil)

	if !hmac.Equal(expectedSignatureBytes, providedSignatureBytes) {
		return nil, false, false, fmt.Errorf("signature does not match")
	}

	rawExpires := binary.LittleEndian.Uint64(timestampBytes)
	remember := rawExpires&authRememberFlag != 0
	expiresTimestamp := int64(rawExpires &^ authRememberFlag)
	if now.Unix() > expiresTimestamp {
		return nil, false, false, fmt.Errorf("token has expired")
	}

	regenBefore := AUTH_TOKEN_REGEN_BEFORE
	if remember {
		regenBefore = AUTH_REMEMBER_REGEN_BEFORE
	}
	return usernameHashBytes,
		legacy || time.Unix(expiresTimestamp, 0).Add(-regenBefore).Before(now),
		remember,
		nil
}

func makeAuthSecretKey(length int) (string, error) {
	key := make([]byte, length)
	_, err := rand.Read(key)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

func (a *application) handleAuthenticationAttempt(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Content-Type") != "application/json" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	waitOnFailure := 1*time.Second - time.Duration(mathrand.IntN(500))*time.Millisecond

	ip := a.addressOfRequest(r)

	if exceededRateLimit, retryAfter := a.checkAuthRateLimit(ip); exceededRateLimit {
		time.Sleep(waitOnFailure)
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	var creds struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}

	err = json.Unmarshal(body, &creds)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	logAuthFailure := func() {
		slog.Warn("Failed login attempt", "username", strconv.Quote(creds.Username), "ip", ip)
	}

	if len(creds.Username) == 0 || len(creds.Password) == 0 {
		time.Sleep(waitOnFailure)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	if len(creds.Username) > 50 || len(creds.Password) > 100 {
		logAuthFailure()
		time.Sleep(waitOnFailure)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	refuse := func() {
		logAuthFailure()
		time.Sleep(waitOnFailure)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]int{"triesLeft": a.authAttemptsLeft(ip)})
	}

	_, u := a.userWithPassword(creds.Username, creds.Password)
	if u == nil {
		refuse()
		return
	}

	token, err := generateSessionTokenFor(u.usernameHash, a.authSecretKey, time.Now(), creds.Remember)
	if err != nil {
		slog.Error("Could not compute session token during login attempt", "error", err)
		time.Sleep(waitOnFailure)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	a.setSessionCookie(w, r, token, creds.Remember)

	a.clearAuthRateLimit(ip)

	redirect := a.takeLoginRedirect(w, r)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{"redirect": redirect})
}

// Counts a login attempt for the IP and reports whether it has run out of allowance.
// Also prunes attempts that have aged out of the window.
func (a *application) checkAuthRateLimit(ip string) (bool, int) {
	a.authAttemptsMu.Lock()
	defer a.authAttemptsMu.Unlock()

	// The recovery page uses this too, and can be on without any sign-in.
	if a.failedAuthAttempts == nil {
		a.failedAuthAttempts = make(map[string]*failedAuthAttempt)
	}

	attempt, exists := a.failedAuthAttempts[ip]
	if !exists {
		a.failedAuthAttempts[ip] = &failedAuthAttempt{attempts: 1, first: time.Now()}
		return false, 0
	}

	elapsed := time.Since(attempt.first)
	if elapsed < AUTH_RATE_LIMIT_WINDOW && attempt.attempts >= AUTH_RATE_LIMIT_MAX_ATTEMPTS {
		return true, max(1, int(AUTH_RATE_LIMIT_WINDOW.Seconds()-elapsed.Seconds()))
	}

	attempt.attempts++

	for ipOfAttempt := range a.failedAuthAttempts {
		if time.Since(a.failedAuthAttempts[ipOfAttempt].first) > AUTH_RATE_LIMIT_WINDOW {
			delete(a.failedAuthAttempts, ipOfAttempt)
		}
	}

	return false, 0
}

// authAttemptsLeft is how many more tries the IP has before it has to wait.
func (a *application) authAttemptsLeft(ip string) int {
	a.authAttemptsMu.Lock()
	defer a.authAttemptsMu.Unlock()
	attempt, ok := a.failedAuthAttempts[ip]
	if !ok {
		return AUTH_RATE_LIMIT_MAX_ATTEMPTS
	}
	return max(0, AUTH_RATE_LIMIT_MAX_ATTEMPTS-attempt.attempts)
}

// findPasswordUser looks a sign-in name up without caring about capital
// letters, and returns the name as the config spells it.
func (a *application) findPasswordUser(name string) (string, *user) {
	name = strings.TrimSpace(name)
	if u, ok := a.Config.Auth.Users[name]; ok {
		return name, u
	}
	for configured, u := range a.Config.Auth.Users {
		if strings.EqualFold(configured, name) {
			return configured, u
		}
	}
	return "", nil
}

// Drops the IP's counter after a successful login so valid callers are never throttled.
func (a *application) clearAuthRateLimit(ip string) {
	a.authAttemptsMu.Lock()
	delete(a.failedAuthAttempts, ip)
	a.authAttemptsMu.Unlock()
}

// Verifies a username/password pair against the configured users. Password users have no
// groups, those only ever come from OIDC claims.
func (a *application) verifyUserPassword(username, password string) *authenticatedUser {
	if !a.PasswordEnabled || username == "" || password == "" {
		return nil
	}

	if len(username) > 50 || len(password) > 100 {
		return nil
	}

	username, u := a.userWithPassword(username, password)
	if u == nil {
		return nil
	}

	return &authenticatedUser{Username: username}
}

// Unknown usernames still run bcrypt against a dummy hash so they take as long to reject as a wrong password.
// Returns the name as the config spells it.
func (a *application) userWithPassword(username, password string) (string, *user) {
	configured, u := a.findPasswordUser(username)
	hash := a.Config.Auth.dummyPasswordHash
	if u != nil {
		hash = u.PasswordHash
	}

	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil || u == nil {
		return "", nil
	}

	return configured, u
}

// Logged-out password session tokens mapped to when they would expire anyway, shared across config reloads.
// DashDen: kept by hash and saved to the database, see session-revocations.go.
var revokedSessionTokens sync.Map
var revokedSessionTokensPruned atomic.Int64

func revokeSessionToken(token string) {
	now := time.Now()
	// The swap lets a single logout per minute do the pruning.
	if last := revokedSessionTokensPruned.Load(); now.Unix()-last >= 60 && revokedSessionTokensPruned.CompareAndSwap(last, now.Unix()) {
		revokedSessionTokens.Range(func(k, expires any) bool {
			if now.After(expires.(time.Time)) {
				revokedSessionTokens.Delete(k)
			}
			return true
		})
	}
	key, expires := sessionKey(token), now.Add(AUTH_REMEMBER_VALID_PERIOD)
	revokedSessionTokens.Store(key, expires)
	revokedSessions.save(key, expires, now)
}

func sessionTokenRevoked(token string) bool {
	_, revoked := revokedSessionTokens.Load(sessionKey(token))
	return revoked
}

func (a *application) getAuthenticatedUser(w http.ResponseWriter, r *http.Request) *authenticatedUser {
	return a.withHousehold(a.getSignedInUser(w, r))
}

func (a *application) getSignedInUser(w http.ResponseWriter, r *http.Request) *authenticatedUser {
	if user := a.getProxyAuthenticatedUser(r); user != nil {
		return user
	}

	if a.PasswordEnabled && len(a.Config.Auth.Users) > 0 {
		token, err := r.Cookie(AUTH_SESSION_COOKIE_NAME)
		if err == nil && token.Value != "" && !sessionTokenRevoked(token.Value) {
			usernameHash, shouldRegenerate, remember, err := verifySessionTokenFor(token.Value, a.authSecretKey, time.Now())
			if err == nil {
				username, exists := a.usernameHashToUsername[string(usernameHash)]
				if exists {
					if u, exists := a.Config.Auth.Users[username]; exists {
						if shouldRegenerate {
							newToken, err := generateSessionTokenFor(u.usernameHash, a.authSecretKey, time.Now(), remember)
							if err != nil {
								slog.Error("Could not compute session token during regeneration", "error", err)
							} else {
								a.setSessionCookie(w, r, newToken, remember)
							}
						}
						return &authenticatedUser{Username: username, IsOIDC: false}
					}
				}
			}
		}
	}

	if a.OIDCEnabled && a.oidcSessions != nil {
		sessionCookie, err := r.Cookie(OIDC_SESSION_COOKIE_NAME)
		if err == nil && sessionCookie.Value != "" {
			sess, ok := a.oidcSessions.get(sessionCookie.Value)
			if ok {
				now := time.Now()
				if !sess.expired(now) && !a.oidcUsernameTaken(sess.Username) &&
					oidcUserAllowed(a.Config.Auth.OIDC, sess.Username, sess.Groups) {
					if a.oidcSessions.touch(sessionCookie.Value, now) {
						a.setOIDCSessionCookie(w, r, sessionCookie.Value, sess.cookieExpiry(now))
					}
					return &authenticatedUser{
						Username: sess.Username,
						Groups:   sess.Groups,
						IsOIDC:   true,
					}
				}
				a.oidcSessions.delete(sessionCookie.Value)
			}
		}
	}

	return nil
}

func (a *application) isAuthorized(w http.ResponseWriter, r *http.Request) bool {
	if !a.RequiresAuth {
		return true
	}
	return a.getAuthenticatedUser(w, r) != nil
}

func (a *application) isUserAllowedOnPage(user *authenticatedUser, p *page) bool {
	if len(p.AllowedUsers) == 0 && len(p.AllowedGroups) == 0 {
		return true
	}

	for _, u := range p.AllowedUsers {
		if u == user.Username {
			return true
		}
	}

	for _, g := range p.AllowedGroups {
		for _, ug := range user.Groups {
			if g == ug {
				return true
			}
		}
	}

	return false
}

func (a *application) canUserAccessPage(user *authenticatedUser, p *page) bool {
	pageHasRestrictions := len(p.AllowedUsers) > 0 || len(p.AllowedGroups) > 0

	if !pageHasRestrictions {
		if !a.RequiresAuth {
			return true
		}

		return user != nil
	}

	if user == nil {
		return false
	}

	return a.isUserAllowedOnPage(user, p)
}

func (a *application) handleAccessControl(w http.ResponseWriter, r *http.Request, p *page, fallback doWhenUnauthorized) bool {
	user := a.getAuthenticatedUser(w, r)

	if a.canUserAccessPage(user, p) {
		return false
	}

	if user != nil {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("Forbidden"))
		return true
	}

	switch fallback {
	case redirectToLogin:
		a.redirectToLoginPage(w, r)
	case showUnauthorizedJSON:
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error": "Unauthorized"}`))
	}

	return true
}

func (a *application) handleUnauthorizedResponse(w http.ResponseWriter, r *http.Request, fallback doWhenUnauthorized) bool {
	if a.isAuthorized(w, r) {
		return false
	}

	switch fallback {
	case redirectToLogin:
		http.Redirect(w, r, a.Config.Server.BaseURL+"/login", http.StatusSeeOther)
	case showUnauthorizedJSON:
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error": "Unauthorized"}`))
	}

	return true
}

const AUTH_REDIRECT_COOKIE_NAME = "dynacat_redirect"

func isSafeLocalPath(target string) bool {
	return strings.HasPrefix(target, "/") &&
		!strings.HasPrefix(target, "//") &&
		!strings.HasPrefix(target, "/\\")
}

// Secure follows the request scheme because browsers drop Secure cookies set over plain HTTP.
func (a *application) setCookie(w http.ResponseWriter, r *http.Request, cookie *http.Cookie) {
	cookie.Secure = a.isRequestHTTPS(r)
	cookie.HttpOnly = true
	cookie.Path = a.Config.Server.BaseURL + "/"
	http.SetCookie(w, cookie)
}

func (a *application) clearCookie(w http.ResponseWriter, r *http.Request, name string) {
	a.setCookie(w, r, &http.Cookie{
		Name:     name,
		Value:    "",
		Expires:  time.Now().Add(-1 * time.Hour),
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *application) redirectToLoginPage(w http.ResponseWriter, r *http.Request) {
	if target := r.URL.RequestURI(); isSafeLocalPath(target) {
		a.setCookie(w, r, &http.Cookie{
			Name:     AUTH_REDIRECT_COOKIE_NAME,
			Value:    target,
			Expires:  time.Now().Add(OIDC_STATE_VALID_PERIOD),
			SameSite: http.SameSiteLaxMode,
		})
	}
	http.Redirect(w, r, a.Config.Server.BaseURL+"/login", http.StatusSeeOther)
}

func (a *application) takeLoginRedirect(w http.ResponseWriter, r *http.Request) string {
	target := a.Config.Server.BaseURL + "/"
	if c, err := r.Cookie(AUTH_REDIRECT_COOKIE_NAME); err == nil && isSafeLocalPath(c.Value) {
		target = c.Value
	}
	a.clearCookie(w, r, AUTH_REDIRECT_COOKIE_NAME)
	return target
}

func (a *application) AnyAuthEnabled() bool {
	return a.OIDCEnabled || a.PasswordEnabled || a.ProxyAuthEnabled
}

func (a *application) handleLogoutRequest(w http.ResponseWriter, r *http.Request) {
	// Only validly signed tokens are stored, so junk cookies can't grow the denylist.
	if token, err := r.Cookie(AUTH_SESSION_COOKIE_NAME); err == nil && token.Value != "" {
		if _, _, err := verifySessionToken(token.Value, a.authSecretKey, time.Now()); err == nil {
			revokeSessionToken(token.Value)
		}
	}
	a.setAuthSessionCookie(w, r, "", time.Now().Add(-1*time.Hour))

	var session *oidcSession

	if a.OIDCEnabled && a.oidcSessions != nil {
		sessionCookie, err := r.Cookie(OIDC_SESSION_COOKIE_NAME)
		if err == nil && sessionCookie.Value != "" {
			session, _ = a.oidcSessions.get(sessionCookie.Value)
			a.oidcSessions.delete(sessionCookie.Value)
		}
	}

	a.clearCookie(w, r, OIDC_SESSION_COOKIE_NAME)

	// The proxy owns the session, so signing out has to happen there.
	if a.Config.Auth.Proxy != nil && a.Config.Auth.Proxy.LogoutURL != "" && a.getProxyAuthenticatedUser(r) != nil {
		http.Redirect(w, r, a.Config.Auth.Proxy.LogoutURL, http.StatusSeeOther)
		return
	}

	if a.proxyOnly() {
		http.Redirect(w, r, a.Config.Server.BaseURL+"/login?logged-out=1", http.StatusSeeOther)
		return
	}

	if !a.Config.Auth.AutoRedirectOIDC || !a.OIDCEnabled {
		http.Redirect(w, r, a.Config.Server.BaseURL+"/login", http.StatusSeeOther)
		return
	}

	loggedOutURL := a.Config.Server.BaseURL + "/login?logged-out=1"
	http.Redirect(w, r, orDefault(a.oidcProviderLogoutURL(r, session, loggedOutURL), loggedOutURL), http.StatusSeeOther)
}

// Ends the session at the provider too, otherwise auto-redirect-oidc would sign the user straight back in.
func (a *application) oidcProviderLogoutURL(r *http.Request, session *oidcSession, loggedOutPath string) string {
	if session == nil || session.IDToken == "" {
		return ""
	}

	var discovery struct {
		EndSessionEndpoint string `json:"end_session_endpoint"`
	}

	if a.oidcProvider == nil {
		return ""
	}
	if err := a.oidcProvider.Claims(&discovery); err != nil || discovery.EndSessionEndpoint == "" {
		return ""
	}

	endSessionURL, err := url.Parse(discovery.EndSessionEndpoint)
	if err != nil {
		return ""
	}

	redirectURL, err := url.Parse(a.oidcCallbackURL(r))
	if err != nil {
		return ""
	}

	query := endSessionURL.Query()
	query.Set("client_id", a.Config.Auth.OIDC.ClientID)
	query.Set("post_logout_redirect_uri", redirectURL.Scheme+"://"+redirectURL.Host+loggedOutPath)

	query.Set("id_token_hint", session.IDToken)

	endSessionURL.RawQuery = query.Encode()
	return endSessionURL.String()
}

// setSessionCookie keeps the cookie across browser restarts only with "Stay
// signed in"; otherwise it ends when the browser closes.
func (a *application) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, remember bool) {
	var expires time.Time
	if remember {
		expires = time.Now().Add(AUTH_REMEMBER_VALID_PERIOD)
	}
	a.setAuthSessionCookie(w, r, token, expires)
}

func (a *application) setAuthSessionCookie(w http.ResponseWriter, r *http.Request, token string, expires time.Time) {
	a.setCookie(w, r, &http.Cookie{
		Name:     AUTH_SESSION_COOKIE_NAME,
		Value:    token,
		Expires:  expires,
		SameSite: http.SameSiteStrictMode,
	})
}

func (a *application) handleLoginPageRequest(w http.ResponseWriter, r *http.Request) {
	if a.getAuthenticatedUser(w, r) != nil {
		http.Redirect(w, r, a.Config.Server.BaseURL+"/", http.StatusSeeOther)
		return
	}

	if a.proxyOnly() {
		a.handleProxyOnlyLogin(w, r)
		return
	}

	oidcError := r.URL.Query().Get("error")

	// Show the page on OIDC errors so a failing provider can't cause a redirect loop.
	if a.Config.Auth.AutoRedirectOIDC && a.OIDCEnabled && oidcError == "" && !r.URL.Query().Has("logged-out") {
		http.Redirect(w, r, a.Config.Server.BaseURL+"/api/oidc/login", http.StatusSeeOther)
		return
	}

	data := &templateData{
		App:       a,
		OIDCError: oidcError,
	}
	a.populateTemplateRequestData(&data.Request, r, nil)

	var responseBytes bytes.Buffer
	err := loginPageTemplate.Execute(&responseBytes, data)
	if err != nil {
		slog.Error("Rendering login page failed", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("internal server error"))
		return
	}

	w.Write(responseBytes.Bytes())
}
