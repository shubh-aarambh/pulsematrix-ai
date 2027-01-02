package handlers

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"expense-matrix/db"
	"expense-matrix/middleware"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

type AuthHandler struct {
	DB                 *db.DB
	LoginTemplate      *template.Template
	AdminLoginTemplate *template.Template
	RegisterTemplate   *template.Template
	JWTSecret          string
	OwnerEmail         string
	OwnerAccessKey     string
	AdminPortalPath    string
	GoogleClientID     string
	GoogleClientSecret string
	GoogleRedirectURL  string
	OnGmailOAuth       func(http.ResponseWriter, *http.Request)
}

var nonAlnumRe = regexp.MustCompile(`[^a-z0-9_]+`)

func (h *AuthHandler) GoogleEnabled() bool {
	return strings.TrimSpace(h.GoogleClientID) != "" && strings.TrimSpace(h.GoogleClientSecret) != ""
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (h *AuthHandler) googleCallbackURL(r *http.Request) string {
	if strings.TrimSpace(h.GoogleRedirectURL) != "" {
		return strings.TrimSpace(h.GoogleRedirectURL)
	}
	scheme := "http"
	if isHTTPS(r) {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s/auth/google/callback", scheme, r.Host)
}

func (h *AuthHandler) issueSessionCookie(w http.ResponseWriter, r *http.Request, userID int64, username, role string) error {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":      userID,
		"username": username,
		"role":     role,
		"exp":      time.Now().Add(7 * 24 * time.Hour).Unix(),
	})
	tokenString, err := token.SignedString([]byte(h.JWTSecret))
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "jwt_token",
		Value:    tokenString,
		Path:     "/",
		Expires:  time.Now().Add(7 * 24 * time.Hour),
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func (h *AuthHandler) ShowLogin(w http.ResponseWriter, r *http.Request) {
	settings := h.DB.GetSystemSettings()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = h.LoginTemplate.Execute(w, map[string]interface{}{
		"Title":             "Sign in — PulseMatrix",
		"Error":             r.URL.Query().Get("error"),
		"Success":           r.URL.Query().Get("success"),
		"AllowRegistration": settings.AllowRegistration,
		"GoogleEnabled":     h.GoogleEnabled(),
	})
}

func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	identifier := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	var id int64
	var dbUsername, hash, role, status string

	err := h.DB.QueryRow(`SELECT id, username, password, role, status FROM users WHERE LOWER(username) = LOWER(?) OR LOWER(email) = LOWER(?)`, identifier, identifier).Scan(&id, &dbUsername, &hash, &role, &status)
	if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = h.LoginTemplate.Execute(w, map[string]interface{}{
			"Title":             "Sign in — PulseMatrix",
			"Error":             "Invalid username/email or password.",
			"AllowRegistration": h.DB.GetSystemSettings().AllowRegistration,
			"GoogleEnabled":     h.GoogleEnabled(),
		})
		return
	}

	if status != "active" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = h.LoginTemplate.Execute(w, map[string]interface{}{
			"Title":             "Sign in — PulseMatrix",
			"Error":             "Your account has been suspended.",
			"AllowRegistration": h.DB.GetSystemSettings().AllowRegistration,
			"GoogleEnabled":     h.GoogleEnabled(),
		})
		return
	}

	if err := h.issueSessionCookie(w, r, id, dbUsername, role); err != nil {
		http.Error(w, "Failed to generate session token", http.StatusInternalServerError)
		return
	}

	nowStr := time.Now().Format("2006-01-02 15:04")
	_, _ = h.DB.Exec(`UPDATE users SET last_login_at = ? WHERE id = ?`, nowStr, id)
	_, _ = h.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'user_login', ?)`, id, fmt.Sprintf("User %s signed in", dbUsername))

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// GoogleLogin starts the OAuth 2.0 Authorization Code flow with a CSRF state cookie.
func (h *AuthHandler) GoogleLogin(w http.ResponseWriter, r *http.Request) {
	if !h.GoogleEnabled() {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Google Sign-In is not configured yet. Add GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET in environment settings."), http.StatusSeeOther)
		return
	}

	stateBytes := make([]byte, 24)
	if _, err := rand.Read(stateBytes); err != nil {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Could not initialize Google sign-in."), http.StatusSeeOther)
		return
	}
	state := hex.EncodeToString(stateBytes)

	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    state,
		Path:     "/",
		MaxAge:   600,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})

	params := url.Values{}
	params.Set("client_id", h.GoogleClientID)
	params.Set("redirect_uri", h.googleCallbackURL(r))
	params.Set("response_type", "code")
	params.Set("scope", "openid email profile")
	params.Set("state", state)
	params.Set("prompt", "select_account")

	http.Redirect(w, r, "https://accounts.google.com/o/oauth2/v2/auth?"+params.Encode(), http.StatusTemporaryRedirect)
}

type googleTokenResponse struct {
	AccessToken string `json:"access_token"`
	IDToken     string `json:"id_token"`
	TokenType   string `json:"token_type"`
	Error       string `json:"error"`
	ErrorDesc   string `json:"error_description"`
}

type googleUserInfo struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	GivenName     string `json:"given_name"`
	Picture       string `json:"picture"`
}

// GoogleCallback completes the Google OAuth 2.0 handshake, links or creates the user, and issues a JWT session.
func (h *AuthHandler) GoogleCallback(w http.ResponseWriter, r *http.Request) {
	if !h.GoogleEnabled() {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Google Sign-In is not configured."), http.StatusSeeOther)
		return
	}

	// If this callback was initiated by "Connect Gmail with Google" (gmail_oauth_state cookie present),
	// hand off directly to BankSyncHandler so we reuse the exact already-registered /auth/google/callback URI!
	if gc, err := r.Cookie("gmail_oauth_state"); err == nil && gc != nil && strings.TrimSpace(gc.Value) != "" && h.OnGmailOAuth != nil {
		h.OnGmailOAuth(w, r)
		return
	}

	if oauthErr := strings.TrimSpace(r.URL.Query().Get("error")); oauthErr != "" {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Google sign-in was cancelled."), http.StatusSeeOther)
		return
	}

	// Verify CSRF state cookie in constant time and clear it immediately
	stateCookie, err := r.Cookie("oauth_state")
	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	queryState := strings.TrimSpace(r.URL.Query().Get("state"))
	if err != nil || stateCookie == nil || queryState == "" ||
		subtle.ConstantTimeCompare([]byte(stateCookie.Value), []byte(queryState)) != 1 {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Security verification expired. Please try Google sign-in again."), http.StatusSeeOther)
		return
	}

	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Missing authorization code from Google."), http.StatusSeeOther)
		return
	}

	httpClient := &http.Client{Timeout: 12 * time.Second}

	// Exchange authorization code for access token
	form := url.Values{}
	form.Set("code", code)
	form.Set("client_id", h.GoogleClientID)
	form.Set("client_secret", h.GoogleClientSecret)
	form.Set("redirect_uri", h.googleCallbackURL(r))
	form.Set("grant_type", "authorization_code")

	tokenReq, err := http.NewRequest("POST", "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Failed to contact Google auth server."), http.StatusSeeOther)
		return
	}
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	tokenResp, err := httpClient.Do(tokenReq)
	if err != nil {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Google token exchange failed. Please try again."), http.StatusSeeOther)
		return
	}
	defer tokenResp.Body.Close()

	bodyBytes, _ := io.ReadAll(io.LimitReader(tokenResp.Body, 1<<16))
	var tok googleTokenResponse
	if err := json.Unmarshal(bodyBytes, &tok); err != nil || tok.AccessToken == "" {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Google authentication failed. Verify OAuth client credentials."), http.StatusSeeOther)
		return
	}

	// Fetch verified profile from Google OpenID Connect userinfo endpoint
	infoReq, err := http.NewRequest("GET", "https://openidconnect.googleapis.com/v1/userinfo", nil)
	if err != nil {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Could not load Google profile."), http.StatusSeeOther)
		return
	}
	infoReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)

	infoResp, err := httpClient.Do(infoReq)
	if err != nil {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Failed to fetch Google profile."), http.StatusSeeOther)
		return
	}
	defer infoResp.Body.Close()

	infoBytes, _ := io.ReadAll(io.LimitReader(infoResp.Body, 1<<16))
	var profile googleUserInfo
	if err := json.Unmarshal(infoBytes, &profile); err != nil || profile.Email == "" || profile.Sub == "" {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Google did not return a valid email profile."), http.StatusSeeOther)
		return
	}
	if !profile.EmailVerified {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Your Google email must be verified to sign in."), http.StatusSeeOther)
		return
	}

	email := strings.ToLower(strings.TrimSpace(profile.Email))
	nowStr := time.Now().Format("2006-01-02 15:04")

	var userID int64
	var username, role, status string

	// 1. Lookup by google_id first, then by email (safe link for verified email)
	err = h.DB.QueryRow(
		`SELECT id, username, role, status FROM users WHERE (google_id != '' AND google_id = ?) OR LOWER(email) = ? LIMIT 1`,
		profile.Sub, email,
	).Scan(&userID, &username, &role, &status)

	if err == nil {
		if status != "active" {
			http.Redirect(w, r, "/login?error="+url.QueryEscape("Your account has been suspended."), http.StatusSeeOther)
			return
		}
		_, _ = h.DB.Exec(
			`UPDATE users SET google_id = ?, avatar_url = ?, last_login_at = ? WHERE id = ?`,
			profile.Sub, profile.Picture, nowStr, userID,
		)
		_, _ = h.DB.Exec(
			`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'google_oauth_login', ?)`,
			userID, fmt.Sprintf("User %s (%s) signed in via Google", username, email),
		)
	} else if err == sql.ErrNoRows {
		settings := h.DB.GetSystemSettings()
		if !settings.AllowRegistration {
			http.Redirect(w, r, "/login?error="+url.QueryEscape("New user registrations are currently paused."), http.StatusSeeOther)
			return
		}

		username = h.generateUniqueUsername(profile.Name, email)
		randSecret := make([]byte, 24)
		_, _ = rand.Read(randSecret)
		hashed, hashErr := bcrypt.GenerateFromPassword([]byte(hex.EncodeToString(randSecret)), bcrypt.DefaultCost)
		if hashErr != nil {
			http.Redirect(w, r, "/login?error="+url.QueryEscape("Account initialization failed."), http.StatusSeeOther)
			return
		}

		res, insErr := h.DB.Exec(
			`INSERT INTO users (username, email, password, role, status, preferred_currency, monthly_budget_goal, last_login_at, google_id, auth_provider, avatar_url)
			 VALUES (?, ?, ?, 'user', 'active', 'INR', 0, ?, ?, 'google', ?)`,
			username, email, string(hashed), nowStr, profile.Sub, profile.Picture,
		)
		if insErr != nil {
			http.Redirect(w, r, "/login?error="+url.QueryEscape("Could not create account with Google."), http.StatusSeeOther)
			return
		}
		userID, _ = res.LastInsertId()
		role = "user"
		_ = h.DB.SeedStarterCategories(userID)
		_, _ = h.DB.Exec(
			`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'google_oauth_registered', ?)`,
			userID, fmt.Sprintf("New user %s (%s) created via Google", username, email),
		)
	} else {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Database error during Google sign-in."), http.StatusSeeOther)
		return
	}

	if err := h.issueSessionCookie(w, r, userID, username, role); err != nil {
		http.Redirect(w, r, "/login?error="+url.QueryEscape("Failed to create session."), http.StatusSeeOther)
		return
	}

	http.Redirect(w, r, "/?success="+url.QueryEscape("Signed in with Google"), http.StatusSeeOther)
}

func (h *AuthHandler) generateUniqueUsername(fullName, email string) string {
	base := strings.ToLower(strings.TrimSpace(fullName))
	if base == "" {
		if idx := strings.IndexByte(email, '@'); idx > 0 {
			base = strings.ToLower(email[:idx])
		} else {
			base = "member"
		}
	}
	base = nonAlnumRe.ReplaceAllString(base, "_")
	base = strings.Trim(base, "_")
	if len(base) < 3 {
		base = "member"
	}
	if len(base) > 20 {
		base = base[:20]
	}

	candidate := base
	for i := 1; i <= 99; i++ {
		var exists int
		err := h.DB.QueryRow(`SELECT COUNT(1) FROM users WHERE LOWER(username) = LOWER(?)`, candidate).Scan(&exists)
		if err == nil && exists == 0 {
			return candidate
		}
		candidate = fmt.Sprintf("%s_%d", base, i)
	}
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s_%s", base, hex.EncodeToString(b))
}

// ShowAdminLogin serves the private owner-only gateway at AdminPortalPath.
func (h *AuthHandler) ShowAdminLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = h.AdminLoginTemplate.Execute(w, map[string]interface{}{
		"Title":      "Owner Control Plane — PulseMatrix",
		"Error":      r.URL.Query().Get("error"),
		"PortalPath": h.AdminPortalPath,
	})
}

// AdminLogin enforces strict 3-factor owner verification:
// 1) Owner account email/username & role == 'admin'
// 2) Valid Bcrypt password
// 3) Constant-time match against Owner Master Access Key (ADMIN_ACCESS_KEY)
func (h *AuthHandler) AdminLogin(w http.ResponseWriter, r *http.Request) {
	identifier := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	accessKey := strings.TrimSpace(r.FormValue("access_key"))

	keyMatch := h.OwnerAccessKey != "" && subtle.ConstantTimeCompare([]byte(accessKey), []byte(h.OwnerAccessKey)) == 1
	if !keyMatch {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = h.AdminLoginTemplate.Execute(w, map[string]interface{}{
			"Title":      "Owner Control Plane — PulseMatrix",
			"Error":      "Invalid owner access key or credentials.",
			"PortalPath": h.AdminPortalPath,
		})
		return
	}

	var id int64
	var dbUsername, dbEmail, hash, role, status string

	err := h.DB.QueryRow(`SELECT id, username, email, password, role, status FROM users WHERE LOWER(username) = LOWER(?) OR LOWER(email) = LOWER(?)`, identifier, identifier).Scan(&id, &dbUsername, &dbEmail, &hash, &role, &status)
	isOwner := err == nil && role == "admin" && status == "active" &&
		(h.OwnerEmail == "" || strings.EqualFold(strings.TrimSpace(dbEmail), strings.TrimSpace(h.OwnerEmail))) &&
		bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil

	if !isOwner {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = h.AdminLoginTemplate.Execute(w, map[string]interface{}{
			"Title":      "Owner Control Plane — PulseMatrix",
			"Error":      "Access denied. Owner-only authentication failed.",
			"PortalPath": h.AdminPortalPath,
		})
		return
	}

	if err := h.issueSessionCookie(w, r, id, dbUsername, "admin"); err != nil {
		http.Error(w, "Failed to generate session token", http.StatusInternalServerError)
		return
	}

	nowStr := time.Now().Format("2006-01-02 15:04")
	_, _ = h.DB.Exec(`UPDATE users SET last_login_at = ? WHERE id = ?`, nowStr, id)
	_, _ = h.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'owner_admin_login', ?)`, id, fmt.Sprintf("Owner %s authenticated via private gateway", dbUsername))

	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (h *AuthHandler) ShowRegister(w http.ResponseWriter, r *http.Request) {
	settings := h.DB.GetSystemSettings()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = h.RegisterTemplate.Execute(w, map[string]interface{}{
		"Title":             "Create account — PulseMatrix",
		"Error":             r.URL.Query().Get("error"),
		"AllowRegistration": settings.AllowRegistration,
		"GoogleEnabled":     h.GoogleEnabled(),
	})
}

func (h *AuthHandler) Register(w http.ResponseWriter, r *http.Request) {
	settings := h.DB.GetSystemSettings()
	if !settings.AllowRegistration {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = h.RegisterTemplate.Execute(w, map[string]interface{}{
			"Title":             "Create account — PulseMatrix",
			"Error":             "New user registrations are currently paused.",
			"AllowRegistration": false,
			"GoogleEnabled":     h.GoogleEnabled(),
		})
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	password := r.FormValue("password")

	if username == "" || email == "" || password == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_ = h.RegisterTemplate.Execute(w, map[string]interface{}{
			"Title":             "Create account — PulseMatrix",
			"Error":             "All fields are required.",
			"AllowRegistration": true,
			"GoogleEnabled":     h.GoogleEnabled(),
		})
		return
	}

	if len(password) < 6 {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_ = h.RegisterTemplate.Execute(w, map[string]interface{}{
			"Title":             "Create account — PulseMatrix",
			"Error":             "Password must be at least 6 characters.",
			"AllowRegistration": true,
			"GoogleEnabled":     h.GoogleEnabled(),
		})
		return
	}

	hashed, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		http.Error(w, "Error processing security key", http.StatusInternalServerError)
		return
	}

	nowStr := time.Now().Format("2006-01-02 15:04")
	res, err := h.DB.Exec(
		`INSERT INTO users (username, email, password, role, status, preferred_currency, monthly_budget_goal, last_login_at, auth_provider) VALUES (?, ?, ?, 'user', 'active', 'INR', 0, ?, 'local')`,
		username, email, string(hashed), nowStr,
	)
	if err != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		_ = h.RegisterTemplate.Execute(w, map[string]interface{}{
			"Title":             "Create account — PulseMatrix",
			"Error":             "Username or email is already registered.",
			"AllowRegistration": true,
			"GoogleEnabled":     h.GoogleEnabled(),
		})
		return
	}

	userID, _ := res.LastInsertId()
	_ = h.DB.SeedStarterCategories(userID)
	_, _ = h.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'user_registered', ?)`, userID, fmt.Sprintf("New user %s (%s) registered", username, email))

	if err := h.issueSessionCookie(w, r, userID, username, "user"); err != nil {
		http.Error(w, "Failed to generate session token", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/?success=Welcome+to+PulseMatrix!", http.StatusSeeOther)
}

func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     "jwt_token",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (h *AuthHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)

	currency := strings.ToUpper(strings.TrimSpace(r.FormValue("preferredCurrency")))
	budgetStr := strings.TrimSpace(r.FormValue("monthlyBudgetGoal"))

	allowedCurrencies := map[string]bool{
		"INR": true, "USD": true, "EUR": true, "GBP": true, "CAD": true, "AUD": true, "JPY": true,
	}
	if allowedCurrencies[currency] {
		_, _ = h.DB.Exec(`UPDATE users SET preferred_currency = ? WHERE id = ?`, currency, userID)
	}
	if budgetStr != "" {
		if goal, err := strconv.ParseFloat(budgetStr, 64); err == nil && goal >= 0 {
			_, _ = h.DB.Exec(`UPDATE users SET monthly_budget_goal = ? WHERE id = ?`, goal, userID)
		}
	}

	http.Redirect(w, r, "/?success=Account+settings+updated", http.StatusSeeOther)
}

func (h *AuthHandler) ResetWorkspace(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	if err := h.DB.ResetUserWorkspace(userID); err != nil {
		http.Redirect(w, r, "/?error=Could+not+reset+workspace", http.StatusSeeOther)
		return
	}
	_, _ = h.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'workspace_reset', 'User reset workspace balances and entries to zero')`, userID)
	http.Redirect(w, r, "/?success=Workspace+reset+to+%E2%82%B90", http.StatusSeeOther)
}

func (h *AuthHandler) SwitchCurrency(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	currency := strings.ToUpper(strings.TrimSpace(r.FormValue("currency")))
	allowed := map[string]bool{
		"INR": true, "USD": true, "EUR": true, "GBP": true, "CAD": true, "AUD": true, "JPY": true,
	}
	if allowed[currency] {
		_, _ = h.DB.Exec(`UPDATE users SET preferred_currency = ? WHERE id = ?`, currency, userID)
	}
	back := r.Header.Get("Referer")
	if back == "" || !strings.HasPrefix(back, "http") {
		back = "/"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
