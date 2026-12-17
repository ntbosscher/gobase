package httpauth

import (
	"context"
	"encoding/json"
	"errors"
	"io/ioutil"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/ntbosscher/gobase/auth"
	"github.com/ntbosscher/gobase/auth/httpauth/oauth"
	"github.com/ntbosscher/gobase/env"
	"github.com/ntbosscher/gobase/er"
	"github.com/ntbosscher/gobase/ratelimit"
	"github.com/ntbosscher/gobase/requestip"
	"github.com/ntbosscher/gobase/res"
	"github.com/ntbosscher/gobase/strs"
)

// jwtKey setup during first call to Setup()
var jwtKey []byte

var IsVerbose bool

type ActiveUserValidator func(ctx context.Context, user *auth.UserInfo) error
type APITokenChecker func(ctx context.Context, token string) (*auth.UserInfo, error)

type Config struct {

	// Domain defines the domain setting for authorization cookies
	// default: "" (current domain only)
	Domain string

	// SecureCookies controls whether or not to set the secure flag on http cookies
	// default: !env.IsTesting
	SecureCookies *bool

	// PartitionedCookies controls whether or not to set the partitioned flag on http cookies (CHIPS)
	PartitionedCookies bool

	// SameSite controls the SameSite attribute on the authorization cookies.
	// default: http.SameSiteLaxMode — a secure default that stops the browser
	// from sending the auth cookie on cross-site state-changing requests, which
	// mitigates CSRF.
	//   - Sites spanning multiple apex domains need http.SameSiteNoneMode
	//     (which also requires Secure cookies to be accepted by browsers).
	//   - To emit no SameSite attribute at all, set http.SameSiteDefaultMode
	//     explicitly.
	SameSite http.SameSite

	// Optional oauth config
	OAuth *oauth.Config

	// Checks user credentials on login
	CredentialChecker CredentialChecker

	// APITokenChecker checks bearer tokens on requests for API access
	APITokenChecker APITokenChecker

	// ValidateActiveUser allows you to do extra db checks when
	// we do a access token refresh
	// e.g. check if the user has been archived.
	//
	// If ValidateActiveUser returns an error, we'll assume the user is no longer valid
	// and force them to re-login
	//
	// It gets the claims of the refresh token. Use it to end sessions (after a
	// password reset, or "log out everywhere"). Either:
	//   - compare claims.IssuedAt with a per-user "sessions valid after" time, or
	//   - put a per-user session version in claims.Extra from CredentialChecker,
	//     and compare it with the current version.
	// An access token that is already issued stays valid until it expires
	// (AccessTokenLifeTime).
	//
	// if not set, this check will be ignored
	ValidateActiveUser ActiveUserValidator

	// POST route that will accept login requests
	// default: /api/auth/login
	LoginPath string

	// route that will accept logout requests
	// default: /api/auth/logout
	LogoutPath string

	// route/url to redirect logout requests to after they've been logged out
	// default: /
	LogoutRedirectTo string

	// POST route that will accept register requests
	// default: /api/auth/register
	RegisterPath string

	// Handler for registration requests. If a non-nil auth.UserInfo is returned
	// httpauth will setup the user session
	// if nil, register feature will be disabled
	RegisterHandler func(rq *res.Request) (*auth.UserInfo, res.Responder)

	// POST route that will accept jwt refresh requests
	// default: /api/auth/refresh
	RefreshPath string

	// default: 30 min
	AccessTokenLifeTime time.Duration

	// default: 30 days
	RefreshTokenLifeTime time.Duration

	// default: token
	AccessTokenCookieName string

	// default: refresh-token
	RefreshTokenCookieName string

	// LoginPerIPRateLimitCount / LoginPerIPRateLimitWindow set the per-client-IP
	// rate limit on the login endpoint: a client IP is allowed
	// LoginPerIPRateLimitCount failed login attempts within
	// LoginPerIPRateLimitWindow before further attempts are rejected with 429 Too
	// Many Requests until its bucket refills. Successful logins don't consume the
	// bucket, so legitimate users are unaffected while online credential-stuffing
	// / brute-force is throttled.
	//
	// The client IP is taken from the requestip middleware (requestip.IP); if
	// that middleware isn't installed it falls back to the raw peer address.
	//
	// Defaults when unset: 10 attempts per minute. Set
	// LoginPerIPRateLimitDisabled to turn the limit off entirely.
	LoginPerIPRateLimitCount    int
	LoginPerIPRateLimitWindow   time.Duration
	LoginPerIPRateLimitDisabled bool

	// LoginPerUsernameRateLimitCount / LoginPerUsernameRateLimitWindow set two
	// buckets on the login endpoint. Each allows LoginPerUsernameRateLimitCount
	// failed login attempts within LoginPerUsernameRateLimitWindow:
	//
	//   - (username, client IP): when empty, attempts are rejected with 429 Too
	//     Many Requests until it refills.
	//   - username only: when empty, each attempt waits
	//     LoginPerUsernameThrottleDelay before the credential check. It is never
	//     rejected, so failed attempts from other IPs cannot lock out a user who
	//     has the correct password.
	//
	// Successful logins don't consume the buckets.
	//
	// Defaults when unset: 5 attempts per 15 minutes, 2s delay. Set
	// LoginPerUsernameRateLimitDisabled to turn both buckets off entirely.
	LoginPerUsernameRateLimitCount    int
	LoginPerUsernameRateLimitWindow   time.Duration
	LoginPerUsernameThrottleDelay     time.Duration
	LoginPerUsernameRateLimitDisabled bool

	// OmitTokensFromBody leaves the access and refresh tokens out of the JSON
	// body of the login and refresh responses. Set it when the client uses only
	// the HttpOnly cookies, so that script on the page cannot read the tokens.
	OmitTokensFromBody bool

	// route prefixes that don't require authentication
	PublicRoutePrefixes []string

	// exact match request paths that don't require authentication
	IgnoreRoutes []string

	// filters each request after authentication has been checked
	// default: nil
	PerRequestFilter PerRequestFilter

	NotAuthorizedResponder func(rq *res.Request, err error) res.Responder
}

type PerRequestFilter func(ctx context.Context, r *http.Request, user *auth.UserInfo) error

func (c Config) getRefreshTokenCookieName() string {
	return strs.Coalesce(c.RefreshTokenCookieName, "refresh-token")
}

func (c Config) getAccessTokenCookieName() string {
	return strs.Coalesce(c.AccessTokenCookieName, "token")
}

const defaultLoginEndpoint = "/api/auth/login"
const defaultRefreshEndpoint = "/api/auth/refresh"
const defaultLogoutEndpoint = "/api/auth/logout"
const defaultRegisterEndpoint = "/api/auth/register"

func Setup(router *res.Router, config Config) *AuthRouter {

	if jwtKey == nil {
		var err error
		if jwtKey, err = ioutil.ReadFile("./.jwtkey"); err != nil {
			log.Println("./.jwtkey should contain 2048 random bytes. Run `go run github.com/ntbosscher/gobase/auth/httpauth/jwtgen` to automatically generate one")
			log.Fatal("failed to read required file ./.jwtkey: " + err.Error())
		}
	}

	if config.SecureCookies == nil {
		secureDefault := !env.IsTesting
		config.SecureCookies = &secureDefault
	}

	// Secure default for SameSite. The zero value (http.SameSite(0)) emits no
	// SameSite attribute, which leaves cookie auth open to CSRF; default it to
	// Lax. Callers can still opt into any explicit mode (e.g. None for
	// multi-apex-domain sites, or DefaultMode to keep the attribute off).
	if config.SameSite == 0 {
		config.SameSite = http.SameSiteLaxMode
	}

	if config.SameSite == http.SameSiteNoneMode && !*config.SecureCookies {
		log.Println("httpauth: SameSite=None requires Secure cookies; browsers will reject the auth cookies without Secure set")
	}

	loginPath := strs.Coalesce(config.LoginPath, defaultLoginEndpoint)
	router.Post(loginPath, loginHandler(&config))
	logoutPath := strs.Coalesce(config.LogoutPath, defaultLogoutEndpoint)
	router.Post(logoutPath, logoutHandler(&config))
	router.Get(logoutPath, logoutHandler(&config))
	refreshPath := strs.Coalesce(config.RefreshPath, defaultRefreshEndpoint)
	router.Post(refreshPath, refreshHandler(&config))

	if env.IsTesting && config.Domain != "" {
		log.Println("httpauth: removing .Domain in testing mode")
		config.Domain = ""
	}

	if config.RegisterHandler != nil {
		router.Post(strs.Coalesce(config.RegisterPath, defaultRegisterEndpoint), registerHandler(&config))
	}

	config.IgnoreRoutes = append(config.IgnoreRoutes, loginPath, logoutPath, refreshPath)

	if config.OAuth != nil {
		config.IgnoreRoutes = append(config.IgnoreRoutes, config.OAuth.CallbackPath)
	}

	sessionSetter := func(rq *res.Request, user *auth.UserInfo) error {
		_, err := setupSession(rq, user, &config)
		return err
	}

	if config.OAuth != nil {
		oauth.Setup(router, config.OAuth, sessionSetter)
	}

	server := newServer(config)

	router.Use(func(handler http.Handler) http.Handler {
		return cloneServer(server, handler)
	})

	return &AuthRouter{
		config: &config,
		auth:   server,
		next:   router,
	}
}

func cloneServer(src *server, next http.Handler) *server {
	clone := &server{}
	*clone = *src
	clone.next = next
	return clone
}

func newServer(config Config) *server {

	if config.CredentialChecker == nil {
		log.Fatal("github.com/ntbosscher/gobase/auth/authhttp.Middleware(config): config requires CredentialChecker")
	}

	return &server{
		perRequestFilter:         config.PerRequestFilter,
		ignoreRoutesWithPrefixes: config.PublicRoutePrefixes,
		ignoreRoutes:             config.IgnoreRoutes,
		authHandler:              authHandler(&config),
	}
}

type server struct {
	next                     http.Handler
	perRequestFilter         PerRequestFilter
	ignoreRoutesWithPrefixes []string
	ignoreRoutes             []string
	authHandler              func(request *res.Request) (res.Responder, context.Context)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {

	ignoredRoute := false

	for _, path := range s.ignoreRoutes {
		if r.URL.Path == path {
			ignoredRoute = true
			break
		}
	}

	if !ignoredRoute {
		for _, prefix := range s.ignoreRoutesWithPrefixes {
			if strings.HasPrefix(r.URL.Path, prefix) {
				ignoredRoute = true
				break
			}
		}
	}

	err, ctx := s.authHandler(res.NewRequest(w, r))
	if err != nil {

		// attempt to authenticate, but ignore errors
		if ignoredRoute {
			s.next.ServeHTTP(w, r)
			return
		}

		err.Respond(w, r)
		return
	}

	r = r.WithContext(ctx)

	if !ignoredRoute && s.perRequestFilter != nil {
		if err := s.perRequestFilter(ctx, r, auth.Current(ctx)); err != nil {
			notAuthenticated.Respond(w, r)
			return
		}
	}

	s.next.ServeHTTP(w, r)
}

func logVerbose(err error) {
	if IsVerbose {
		log.Println(err)
	}
}

var notAuthenticated = res.NotAuthorized()

func registerHandler(config *Config) func(rq *res.Request) res.Responder {
	return func(rq *res.Request) res.Responder {
		info, response := config.RegisterHandler(rq)
		if info != nil {
			_, err := setupSession(rq, info, config)
			logVerbose(err)
		}

		return response
	}
}

func authHandler(config *Config) func(rq *res.Request) (res.Responder, context.Context) {
	notAuthenticatedResponder := config.NotAuthorizedResponder
	if notAuthenticatedResponder == nil {
		notAuthenticatedResponder = func(rq *res.Request, err error) res.Responder {
			if err != nil {
				// Log the specific reason server-side but don't echo it to the
				// client — token-parse / API-token-check errors can carry internal
				// detail. Apps needing a custom message can set NotAuthorizedResponder.
				er.ErrorLog.Println("httpauth: not authorized:", err)
			}

			return res.NotAuthorized()
		}
	}

	return func(rq *res.Request) (res.Responder, context.Context) {
		tokenString := cookieOrBearerToken(rq, config.getAccessTokenCookieName())
		if tokenString == "" {
			return notAuthenticatedResponder(rq, nil), nil
		}

		user, err := parseJwt(tokenString, auth.TokenTypeAccess)
		if err != nil {
			if config.APITokenChecker != nil {
				user, err = config.APITokenChecker(rq.Context(), tokenString)
			}

			if err != nil {
				return notAuthenticatedResponder(rq, err), nil
			}
		}

		ctx := auth.SetUser(rq.Context(), user)
		return nil, ctx
	}
}

func parseJwt(tokenString string, expected auth.TokenType) (*auth.UserInfo, error) {
	user := &auth.UserInfo{}
	// Pin the accepted signing algorithm. Tokens are signed with HS256
	// (createAccessToken/createRefreshToken), so refuse anything else — this
	// blocks alg-substitution attacks (e.g. "none", or an RS256/HS256 key
	// confusion) as defense-in-depth.
	token, err := jwt.ParseWithClaims(tokenString, user, func(token *jwt.Token) (interface{}, error) {
		return jwtKey, nil
	}, jwt.WithValidMethods([]string{"HS256"}))

	if err != nil {
		return nil, err
	}

	if !token.Valid {
		return nil, errors.New("invalid token")
	}

	// Enforce that the token was minted for the endpoint using it. Without this
	// an access token (readable from JS) could be replayed at the refresh
	// endpoint to mint fresh tokens indefinitely.
	if user.TokenType != expected {
		return nil, errors.New("invalid token type")
	}

	return user, nil
}

func cookieOrBearerToken(rq *res.Request, name string) string {
	if value := rq.Cookie(name); value != "" {
		return value
	}

	bearerToken := rq.Request().Header.Get("Authorization")
	return strings.TrimPrefix(bearerToken, "Bearer ")
}

func refreshHandler(config *Config) res.HandlerFunc2 {
	return func(rq *res.Request) res.Responder {

		refreshToken := cookieOrBearerToken(rq, config.getRefreshTokenCookieName())
		if refreshToken == "" {
			return res.NotAuthorized("Invalid refresh token")
		}

		claims, err := parseJwt(refreshToken, auth.TokenTypeRefresh)
		if err != nil {
			er.ErrorLog.Println("httpauth: refresh: parse token:", err)
			return res.NotAuthorized("Access denied")
		}

		if config.ValidateActiveUser != nil {
			if err := config.ValidateActiveUser(rq.Context(), claims); err != nil {
				// logout the user if using cookie authentication rather than redirecting to the logout page
				// b/c some applications will redirect the user to the landing page when hitting the logout
				// endpoint. This isn't desirable for api-access types.
				removeCookies(rq, config)

				er.ErrorLog.Println("httpauth: refresh: validate user:", err)
				return res.NotAuthorized("Access denied")
			}
		}

		accessToken, accessTokenExpiry, err := createAccessToken(claims, config.AccessTokenLifeTime)
		if err != nil {
			return res.Error(err)
		}

		http.SetCookie(rq.Writer(), &http.Cookie{
			Secure:      *config.SecureCookies,
			HttpOnly:    true,
			Name:        config.getAccessTokenCookieName(),
			Value:       accessToken,
			Expires:     accessTokenExpiry,
			Path:        "/",
			SameSite:    config.SameSite,
			Domain:      config.Domain,
			Partitioned: config.PartitionedCookies,
		})

		if config.OmitTokensFromBody {
			return res.Ok()
		}

		return res.Ok(map[string]interface{}{
			"accessToken": accessToken,
		})
	}
}

type SessionInfo struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

func setupSession(rq *res.Request, user *auth.UserInfo, config *Config) (info *SessionInfo, err error) {
	accessToken, accessTokenExpiry, err := createAccessToken(user, config.AccessTokenLifeTime)
	if err != nil {
		err = errors.New("Failed to create access token: " + err.Error())
		return
	}

	refreshToken, refreshTokenExpiry, err := createRefreshToken(user, config.RefreshTokenLifeTime)
	if err != nil {
		err = errors.New("Failed to create refresh token: " + err.Error())
		return
	}

	http.SetCookie(rq.Writer(), &http.Cookie{
		Secure:      *config.SecureCookies,
		HttpOnly:    true,
		Name:        config.getAccessTokenCookieName(),
		Value:       accessToken,
		Expires:     accessTokenExpiry,
		Path:        "/",
		SameSite:    config.SameSite,
		Domain:      config.Domain,
		Partitioned: config.PartitionedCookies,
	})

	http.SetCookie(rq.Writer(), &http.Cookie{
		Secure:      *config.SecureCookies,
		HttpOnly:    true,
		Name:        config.getRefreshTokenCookieName(),
		Value:       refreshToken,
		Expires:     refreshTokenExpiry,
		Path:        "/",
		SameSite:    config.SameSite,
		Domain:      config.Domain,
		Partitioned: config.PartitionedCookies,
	})

	info = &SessionInfo{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
	}

	return
}

func loginHandler(config *Config) res.HandlerFunc2 {

	// Throttles on failed login attempts, built once so all requests share the
	// same buckets. A token is reserved before the credential check and refunded
	// on success, so only failed logins count, and parallel requests cannot all
	// pass before the first failure is counted.
	//
	//   - ipLimiter keys by client IP: stops one source spamming logins.
	//   - accountLimiter keys by (username, IP): stops one source targeting an
	//     account, and does not lock the account out for other sources.
	//   - usernameThrottle keys by username: slows a distributed brute force
	//     spread across many IPs against a single account.
	var ipLimiter *ratelimit.KeyedLimiter
	if !config.LoginPerIPRateLimitDisabled {
		count := config.LoginPerIPRateLimitCount
		if count == 0 {
			count = 10
		}

		window := config.LoginPerIPRateLimitWindow
		if window == 0 {
			window = time.Minute
		}

		ipLimiter = ratelimit.NewKeyed(count, window)
	}

	var accountLimiter *ratelimit.KeyedLimiter
	var usernameThrottle *ratelimit.KeyedLimiter
	if !config.LoginPerUsernameRateLimitDisabled {
		count := config.LoginPerUsernameRateLimitCount
		if count == 0 {
			count = 5
		}

		window := config.LoginPerUsernameRateLimitWindow
		if window == 0 {
			window = 15 * time.Minute
		}

		accountLimiter = ratelimit.NewKeyed(count, window)
		usernameThrottle = ratelimit.NewKeyed(count, window)
	}

	throttleDelay := config.LoginPerUsernameThrottleDelay
	if throttleDelay == 0 {
		throttleDelay = 2 * time.Second
	}

	return func(rq *res.Request) res.Responder {
		ctx := rq.Context()
		ipKey := loginRateLimitKey(rq)

		if ipLimiter != nil {
			if err := ipLimiter.Take(ipKey); err != nil {
				return res.TooMayRequests()
			}
		}

		creds := &Credential{}

		jsonBytes, err := ioutil.ReadAll(rq.Request().Body)
		if err != nil {
			er.ErrorLog.Println("httpauth: login: read body:", err)
			return res.BadRequest("Invalid request")
		}

		if err := json.Unmarshal(jsonBytes, creds); err != nil {
			er.ErrorLog.Println("httpauth: login: parse body:", err)
			return res.BadRequest("Invalid request")
		}

		creds.Raw = jsonBytes

		username := accountLockoutKey(creds.Username)
		accountKey := ""
		if username != "" {
			accountKey = username + "\x00" + ipKey
		}

		if accountLimiter != nil && accountKey != "" {
			if err := accountLimiter.Take(accountKey); err != nil {
				return res.TooMayRequests()
			}
		}

		throttled := false
		if usernameThrottle != nil && username != "" {
			throttled = usernameThrottle.Take(username) != nil
		}

		if throttled {
			select {
			case <-ctx.Done():
				return res.TooMayRequests()
			case <-time.After(throttleDelay):
			}
		}

		user, err := config.CredentialChecker(ctx, creds)
		if err != nil {
			// The credential checker's error can carry internal detail (and even
			// distinguish "no such user" from "bad password"). Log it server-side
			// and return a single generic failure to the client.
			er.ErrorLog.Println("httpauth: login: credential check:", err)
			return res.NotAuthorized("Login failed")
		}

		if ipLimiter != nil {
			ipLimiter.Refund(ipKey)
		}

		if accountLimiter != nil && accountKey != "" {
			accountLimiter.Refund(accountKey)
		}

		if usernameThrottle != nil && username != "" && !throttled {
			usernameThrottle.Refund(username)
		}

		info, err := setupSession(rq, user, config)
		if err != nil {
			return res.Error(err)
		}

		if config.OmitTokensFromBody {
			return res.Ok()
		}

		return res.Ok(info)
	}
}

// loginRateLimitKey identifies the client for login rate limiting. It prefers
// the IP resolved by the requestip middleware (which applies the app's
// trusted-proxy policy); if that middleware isn't installed it falls back to the
// raw TCP peer address.
func loginRateLimitKey(rq *res.Request) string {
	return requestip.KeyFromRequest(rq.Context(), rq.Request().RemoteAddr)
}

// accountLockoutKey normalizes the submitted username into a stable lockout key
// so that case/whitespace variants of the same account can't each get their own
// fresh bucket. Returns "" when no username was supplied (nothing to key on).
func accountLockoutKey(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

type Credential struct {
	Username string
	Password string

	Raw json.RawMessage
}

type CredentialChecker = func(context.Context, *Credential) (*auth.UserInfo, error)

func createRefreshToken(user *auth.UserInfo, lifetime time.Duration) (token string, expiry time.Time, err error) {

	if lifetime == 0 {
		expiry = time.Now().AddDate(0, 0, 30)
	} else {
		expiry = time.Now().Add(lifetime)
	}

	user.RegisteredClaims.IssuedAt = jwt.NewNumericDate(time.Now())
	user.RegisteredClaims.ExpiresAt = jwt.NewNumericDate(expiry)
	user.TokenType = auth.TokenTypeRefresh

	tokenObj := jwt.NewWithClaims(jwt.SigningMethodHS256, user)
	token, err = tokenObj.SignedString(jwtKey)
	return
}

type Claims struct {
}

func createAccessToken(user *auth.UserInfo, lifetime time.Duration) (token string, expiry time.Time, err error) {

	if lifetime == 0 {
		expiry = time.Now().Add(30 * time.Minute)
	} else {
		expiry = time.Now().Add(lifetime)
	}

	user.RegisteredClaims.IssuedAt = jwt.NewNumericDate(time.Now())
	user.RegisteredClaims.ExpiresAt = jwt.NewNumericDate(expiry)
	user.TokenType = auth.TokenTypeAccess

	tokenObj := jwt.NewWithClaims(jwt.SigningMethodHS256, user)
	token, err = tokenObj.SignedString(jwtKey)
	return
}

func removeCookies(rq *res.Request, config *Config) {
	access := &http.Cookie{
		Secure:   *config.SecureCookies,
		Name:     config.getAccessTokenCookieName(),
		MaxAge:   -1,
		Path:     "/",
		SameSite: config.SameSite,
		Domain:   config.Domain,
	}

	// remove both cookie types to prevent collisions during migration
	access.Partitioned = true
	http.SetCookie(rq.Writer(), access)
	access.Partitioned = false
	http.SetCookie(rq.Writer(), access)

	refresh := &http.Cookie{
		Secure:   *config.SecureCookies,
		Name:     config.getRefreshTokenCookieName(),
		MaxAge:   -1,
		Path:     "/",
		SameSite: config.SameSite,
		Domain:   config.Domain,
	}

	refresh.Partitioned = true
	http.SetCookie(rq.Writer(), refresh)
	refresh.Partitioned = false
	http.SetCookie(rq.Writer(), refresh)
}

func logoutHandler(config *Config) res.HandlerFunc2 {
	return func(rq *res.Request) res.Responder {

		removeCookies(rq, config)

		if config.LogoutRedirectTo == "" {
			return res.Redirect("/")
		}

		return res.Redirect(config.LogoutRedirectTo)
	}
}
