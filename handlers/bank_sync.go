package handlers

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"expense-matrix/db"
	"expense-matrix/middleware"
	"expense-matrix/models"
	"expense-matrix/services"
)

type BankSyncHandler struct {
	DB                 *db.DB
	Templates          *template.Template
	AIService          *services.AIService
	CurrencyService    *services.CurrencyService
	MetricsService     *services.MetricsService
	GmailSyncService   *services.GmailSyncService
	JWTSecret          string
	WebhookSecret      string
	GoogleClientID     string
	GoogleClientSecret string
	GoogleRedirectURL  string
}

func NewBankSyncHandler(database *db.DB, tmpl *template.Template, ai *services.AIService, cs *services.CurrencyService, ms *services.MetricsService, gs *services.GmailSyncService, jwtSecret, webhookSecret, googleClientID, googleClientSecret, googleRedirectURL string) *BankSyncHandler {
	return &BankSyncHandler{
		DB:                 database,
		Templates:          tmpl,
		AIService:          ai,
		CurrencyService:    cs,
		MetricsService:     ms,
		GmailSyncService:   gs,
		JWTSecret:          jwtSecret,
		WebhookSecret:      webhookSecret,
		GoogleClientID:     strings.TrimSpace(googleClientID),
		GoogleClientSecret: strings.TrimSpace(googleClientSecret),
		GoogleRedirectURL:  strings.TrimSpace(googleRedirectURL),
	}
}

func (h *BankSyncHandler) gmailOAuthCallbackURL(r *http.Request) string {
	// Reuse the exact already-registered Google Sign-In callback URI so zero extra Redirect URI setup is needed
	if h.GoogleRedirectURL != "" {
		return h.GoogleRedirectURL
	}
	scheme := "http"
	if isHTTPS(r) {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s/auth/google/callback", scheme, r.Host)
}

// extractWebhookToken looks for a per-user API key in X-API-Key, Authorization: Bearer pm_..., or ?token=...
func extractWebhookToken(r *http.Request) string {
	if k := strings.TrimSpace(r.Header.Get("X-API-Key")); k != "" {
		return k
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if strings.HasPrefix(tok, "pm_") {
			return tok
		}
	}
	if q := strings.TrimSpace(r.URL.Query().Get("token")); q != "" {
		return q
	}
	return ""
}

// readAndVerifyWebhook reads body once, validates either a per-user API token, browser session,
// or optional HMAC-SHA256 X-Webhook-Signature, and checks X-Idempotency-Key.
func (h *BankSyncHandler) readAndVerifyWebhook(w http.ResponseWriter, r *http.Request) ([]byte, string, int64, bool) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, "Failed to read request body")
		return nil, "", 0, false
	}

	var tokenUserID int64
	if tok := extractWebhookToken(r); tok != "" {
		uid, err := h.DB.GetUserIDByWebhookToken(tok, h.JWTSecret)
		if err != nil || uid <= 0 {
			WriteJSONError(w, http.StatusUnauthorized, "Invalid or revoked webhook API token")
			return nil, "", 0, false
		}
		tokenUserID = uid
	} else {
		// Verify HMAC-SHA256 signature for external webhook callers when WEBHOOK_SECRET is set
		_, isBrowserSession := ExtractOptionalUserID(r, h.JWTSecret)
		if h.WebhookSecret != "" && !isBrowserSession {
			sigHeader := strings.TrimPrefix(strings.TrimSpace(r.Header.Get("X-Webhook-Signature")), "sha256=")
			mac := hmac.New(sha256.New, []byte(h.WebhookSecret))
			mac.Write(bodyBytes)
			expected := hex.EncodeToString(mac.Sum(nil))
			if !hmac.Equal([]byte(strings.ToLower(sigHeader)), []byte(expected)) {
				WriteJSONError(w, http.StatusUnauthorized, "Invalid HMAC-SHA256 webhook signature (or provide your personal X-API-Key / ?token=)")
				return nil, "", 0, false
			}
		}
	}

	// Check X-Idempotency-Key for safe duplicate retry deduplication
	idemKey := strings.TrimSpace(r.Header.Get("X-Idempotency-Key"))
	if idemKey != "" {
		var cachedResp string
		if err := h.DB.QueryRow(`SELECT response FROM idempotency_keys WHERE key = ?`, idemKey).Scan(&cachedResp); err == nil && cachedResp != "" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Idempotency-Replay", "true")
			_, _ = w.Write([]byte(cachedResp))
			return nil, idemKey, tokenUserID, false
		}
	}

	return bodyBytes, idemKey, tokenUserID, true
}

func (h *BankSyncHandler) writeIdempotentJSON(w http.ResponseWriter, idemKey string, payload map[string]interface{}) {
	raw, _ := json.Marshal(payload)
	if idemKey != "" {
		_, _ = h.DB.Exec(`INSERT OR IGNORE INTO idempotency_keys (key, response) VALUES (?, ?)`, idemKey, string(raw))
	}
	if h.MetricsService != nil {
		h.MetricsService.IncWebhook()
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func (h *BankSyncHandler) resolveWebhookUserID(r *http.Request, tokenUserID int64) (int64, error) {
	if tokenUserID > 0 {
		return tokenUserID, nil
	}
	if uid, ok := r.Context().Value(middleware.UserIDKey).(int64); ok && uid > 0 {
		return uid, nil
	}
	if uid, ok := ExtractOptionalUserID(r, h.JWTSecret); ok && uid > 0 {
		return uid, nil
	}
	var firstUserID int64
	if err := h.DB.QueryRow(`SELECT id FROM users ORDER BY id ASC LIMIT 1`).Scan(&firstUserID); err != nil {
		return 0, fmt.Errorf("no registered user found to receive webhook")
	}
	return firstUserID, nil
}

func (h *BankSyncHandler) RotateToken(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	if _, err := h.DB.RotateUserWebhookToken(userID); err != nil {
		http.Redirect(w, r, "/bank-sync?error=Failed+to+rotate+API+token", http.StatusSeeOther)
		return
	}
	_, _ = h.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'payment_token_rotated', 'Rotated personal UPI/SMS auto-sync API token')`, userID)
	http.Redirect(w, r, "/bank-sync?success=Personal+webhook+API+token+rotated", http.StatusSeeOther)
}

// GetWebhookTokenAPI returns the authenticated user's personal UPI/SMS webhook token (used by the Android app to auto-link after login).
func (h *BankSyncHandler) GetWebhookTokenAPI(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	token, err := h.DB.EnsureUserWebhookToken(userID, h.JWTSecret)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "Failed to retrieve webhook token")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"token": token,
	})
}

func (h *BankSyncHandler) Show(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	username, _ := r.Context().Value(middleware.UsernameKey).(string)

	viewCtx := GetBaseContext(h.DB, h.CurrencyService, userID, username)

	rows, err := h.DB.Query(`
		SELECT id, action, details, created_at
		FROM audit_logs
		WHERE user_id = ? AND (action LIKE 'bank_%' OR action LIKE 'payment_%' OR action LIKE 'sms_%' OR action LIKE 'gmail_%')
		ORDER BY created_at DESC, id DESC LIMIT 15`, userID)

	type LogView struct {
		ID        int64
		Action    string
		Details   string
		CreatedAt string
	}

	var logs []LogView
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var l LogView
			if err := rows.Scan(&l.ID, &l.Action, &l.Details, &l.CreatedAt); err == nil {
				logs = append(logs, l)
			}
		}
	}

	webhookToken, _ := h.DB.EnsureUserWebhookToken(userID, h.JWTSecret)

	var gmailEmail, gmailLastSync, gmailLastErr, gmailAuthMode string
	var gmailEnabled int
	_ = h.DB.QueryRow(`SELECT COALESCE(email, ''), COALESCE(enabled, 0), COALESCE(last_sync_at, ''), COALESCE(last_error, ''), COALESCE(auth_mode, 'imap') FROM gmail_integrations WHERE user_id = ?`, userID).Scan(
		&gmailEmail, &gmailEnabled, &gmailLastSync, &gmailLastErr, &gmailAuthMode,
	)

	viewCtx["Title"] = "Integrations"
	viewCtx["ActivePage"] = "bank-sync"
	viewCtx["Logs"] = logs
	viewCtx["WebhookToken"] = webhookToken
	viewCtx["GmailConnected"] = gmailEnabled == 1 && gmailEmail != ""
	viewCtx["GmailEmail"] = gmailEmail
	viewCtx["GmailAuthMode"] = gmailAuthMode
	viewCtx["GmailLastSync"] = gmailLastSync
	viewCtx["GmailLastError"] = gmailLastErr
	viewCtx["GoogleOAuthEnabled"] = h.GoogleClientID != "" && h.GoogleClientSecret != ""
	viewCtx["GmailCallbackURL"] = h.gmailOAuthCallbackURL(r)
	viewCtx["FlashSuccess"] = r.URL.Query().Get("success")
	viewCtx["Error"] = r.URL.Query().Get("error")

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = h.Templates.Execute(w, viewCtx)
}

// GmailOAuthStart launches 1-click Google OAuth consent with gmail.readonly scope.
func (h *BankSyncHandler) GmailOAuthStart(w http.ResponseWriter, r *http.Request) {
	if h.GoogleClientID == "" || h.GoogleClientSecret == "" {
		http.Redirect(w, r, "/bank-sync?error="+url.QueryEscape("Google OAuth is not configured on the server yet."), http.StatusSeeOther)
		return
	}

	stateBytes := make([]byte, 24)
	if _, err := rand.Read(stateBytes); err != nil {
		http.Redirect(w, r, "/bank-sync?error=Could+not+initialize+Gmail+OAuth", http.StatusSeeOther)
		return
	}
	state := hex.EncodeToString(stateBytes)

	http.SetCookie(w, &http.Cookie{
		Name:     "gmail_oauth_state",
		Value:    state,
		Path:     "/",
		MaxAge:   600,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})

	params := url.Values{}
	params.Set("client_id", h.GoogleClientID)
	params.Set("redirect_uri", h.gmailOAuthCallbackURL(r))
	params.Set("response_type", "code")
	params.Set("scope", "https://www.googleapis.com/auth/gmail.readonly openid email")
	params.Set("access_type", "offline")
	params.Set("prompt", "consent select_account")
	params.Set("state", state)

	http.Redirect(w, r, "https://accounts.google.com/o/oauth2/v2/auth?"+params.Encode(), http.StatusTemporaryRedirect)
}

// GmailOAuthCallback exchanges the Google code for access+refresh tokens, saves them, and runs an initial sync.
func (h *BankSyncHandler) GmailOAuthCallback(w http.ResponseWriter, r *http.Request) {
	var userID int64
	if uid, ok := r.Context().Value(middleware.UserIDKey).(int64); ok && uid > 0 {
		userID = uid
	} else if uid, ok := ExtractOptionalUserID(r, h.JWTSecret); ok && uid > 0 {
		userID = uid
	}
	if userID <= 0 {
		http.Redirect(w, r, "/login?error=Please+sign+in+before+connecting+Gmail", http.StatusSeeOther)
		return
	}

	if oauthErr := strings.TrimSpace(r.URL.Query().Get("error")); oauthErr != "" {
		http.Redirect(w, r, "/bank-sync?error="+url.QueryEscape("Google Gmail permission was cancelled."), http.StatusSeeOther)
		return
	}

	stateCookie, err := r.Cookie("gmail_oauth_state")
	http.SetCookie(w, &http.Cookie{
		Name:     "gmail_oauth_state",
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
		http.Redirect(w, r, "/bank-sync?error="+url.QueryEscape("Gmail OAuth session expired. Please try again."), http.StatusSeeOther)
		return
	}

	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		http.Redirect(w, r, "/bank-sync?error=Missing+authorization+code+from+Google", http.StatusSeeOther)
		return
	}

	httpClient := &http.Client{Timeout: 15 * time.Second}
	form := url.Values{}
	form.Set("code", code)
	form.Set("client_id", h.GoogleClientID)
	form.Set("client_secret", h.GoogleClientSecret)
	form.Set("redirect_uri", h.gmailOAuthCallbackURL(r))
	form.Set("grant_type", "authorization_code")

	tokResp, err := httpClient.PostForm("https://oauth2.googleapis.com/token", form)
	if err != nil {
		http.Redirect(w, r, "/bank-sync?error="+url.QueryEscape("Could not reach Google token server."), http.StatusSeeOther)
		return
	}
	defer tokResp.Body.Close()

	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		http.Redirect(w, r, "/bank-sync?error="+url.QueryEscape("Google token exchange failed: "+tok.Error), http.StatusSeeOther)
		return
	}

	// Fetch connected Gmail address
	uReq, _ := http.NewRequest("GET", "https://www.googleapis.com/oauth2/v2/userinfo", nil)
	uReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	uResp, err := httpClient.Do(uReq)
	gmailAddr := ""
	if err == nil && uResp != nil {
		defer uResp.Body.Close()
		var uInfo struct {
			Email string `json:"email"`
		}
		if json.NewDecoder(uResp.Body).Decode(&uInfo) == nil {
			gmailAddr = strings.TrimSpace(uInfo.Email)
		}
	}
	if gmailAddr == "" {
		_ = h.DB.QueryRow(`SELECT email FROM users WHERE id = ?`, userID).Scan(&gmailAddr)
	}

	expiry := time.Now().Add(time.Duration(tok.ExpiresIn-60) * time.Second).UTC().Format(time.RFC3339)

	// Keep existing refresh token if Google didn't reissue one
	if tok.RefreshToken == "" {
		var prevRefresh string
		_ = h.DB.QueryRow(`SELECT COALESCE(refresh_token, '') FROM gmail_integrations WHERE user_id = ?`, userID).Scan(&prevRefresh)
		tok.RefreshToken = prevRefresh
	}

	_, _ = h.DB.Exec(`
		INSERT INTO gmail_integrations (user_id, email, app_password, auth_mode, access_token, refresh_token, token_expiry, enabled, last_sync_at, last_error, updated_at)
		VALUES (?, ?, '', 'oauth', ?, ?, ?, 1, CURRENT_TIMESTAMP, '', CURRENT_TIMESTAMP)
		ON CONFLICT(user_id) DO UPDATE SET
			email = excluded.email,
			auth_mode = 'oauth',
			access_token = excluded.access_token,
			refresh_token = CASE WHEN excluded.refresh_token != '' THEN excluded.refresh_token ELSE gmail_integrations.refresh_token END,
			token_expiry = excluded.token_expiry,
			enabled = 1,
			last_error = '',
			updated_at = CURRENT_TIMESTAMP`,
		userID, gmailAddr, tok.AccessToken, tok.RefreshToken, expiry,
	)

	summary, syncErr := h.GmailSyncService.SyncUserOAuth(userID, gmailAddr, tok.AccessToken, tok.RefreshToken, expiry)
	if syncErr != nil {
		_, _ = h.DB.Exec(`UPDATE gmail_integrations SET last_error = ? WHERE user_id = ?`, syncErr.Error(), userID)
		http.Redirect(w, r, "/bank-sync?error="+url.QueryEscape("Gmail connected, but initial sync failed: "+syncErr.Error()), http.StatusSeeOther)
		return
	}

	msg := fmt.Sprintf("Gmail connected via Google! Scanned %d recent emails and synced %d transactions.", summary.Scanned, summary.Imported)
	http.Redirect(w, r, "/bank-sync?success="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (h *BankSyncHandler) ConnectGmail(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	emailAddr := strings.TrimSpace(r.FormValue("gmail_email"))
	appPass := strings.ReplaceAll(strings.TrimSpace(r.FormValue("gmail_app_password")), " ", "")

	if emailAddr == "" || appPass == "" {
		http.Redirect(w, r, "/bank-sync?error=Please+enter+both+your+Gmail+address+and+16-char+App+Password", http.StatusSeeOther)
		return
	}

	if h.GmailSyncService == nil {
		http.Redirect(w, r, "/bank-sync?error=Gmail+sync+service+unavailable", http.StatusSeeOther)
		return
	}

	// Verify credentials immediately by running an initial sync
	summary, err := h.GmailSyncService.SyncUser(userID, emailAddr, appPass)
	if err != nil {
		http.Redirect(w, r, "/bank-sync?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}

	_, _ = h.DB.Exec(`
		INSERT INTO gmail_integrations (user_id, email, app_password, enabled, last_sync_at, last_error, updated_at)
		VALUES (?, ?, ?, 1, CURRENT_TIMESTAMP, '', CURRENT_TIMESTAMP)
		ON CONFLICT(user_id) DO UPDATE SET
			email = excluded.email,
			app_password = excluded.app_password,
			enabled = 1,
			last_sync_at = CURRENT_TIMESTAMP,
			last_error = '',
			updated_at = CURRENT_TIMESTAMP`,
		userID, emailAddr, appPass,
	)

	msg := fmt.Sprintf("Gmail connected! Scanned %d recent emails and synced %d transactions.", summary.Scanned, summary.Imported)
	http.Redirect(w, r, "/bank-sync?success="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (h *BankSyncHandler) SyncGmailNow(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	var authMode, emailAddr, appPass, accessTok, refreshTok, expiry string
	if err := h.DB.QueryRow(`
		SELECT COALESCE(auth_mode, 'imap'), COALESCE(email, ''), COALESCE(app_password, ''),
		       COALESCE(access_token, ''), COALESCE(refresh_token, ''), COALESCE(token_expiry, '')
		FROM gmail_integrations WHERE user_id = ? AND enabled = 1`, userID).Scan(
		&authMode, &emailAddr, &appPass, &accessTok, &refreshTok, &expiry,
	); err != nil || emailAddr == "" {
		http.Redirect(w, r, "/bank-sync?error=Gmail+is+not+connected+yet", http.StatusSeeOther)
		return
	}

	var summary *services.GmailSyncSummary
	var err error
	if authMode == "oauth" {
		summary, err = h.GmailSyncService.SyncUserOAuth(userID, emailAddr, accessTok, refreshTok, expiry)
	} else {
		summary, err = h.GmailSyncService.SyncUser(userID, emailAddr, appPass)
	}
	if err != nil {
		_, _ = h.DB.Exec(`UPDATE gmail_integrations SET last_error = ? WHERE user_id = ?`, err.Error(), userID)
		http.Redirect(w, r, "/bank-sync?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("Gmail synced! Scanned %d emails, imported %d new transactions.", summary.Scanned, summary.Imported)
	http.Redirect(w, r, "/bank-sync?success="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (h *BankSyncHandler) DisconnectGmail(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	_, _ = h.DB.Exec(`DELETE FROM gmail_integrations WHERE user_id = ?`, userID)
	http.Redirect(w, r, "/bank-sync?success=Gmail+auto-sync+disconnected", http.StatusSeeOther)
}

func (h *BankSyncHandler) WebhookAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	bodyBytes, idemKey, tokenUserID, ok := h.readAndVerifyWebhook(w, r)
	if !ok {
		return
	}

	var payload models.BankWebhookPayload
	if err := json.NewDecoder(bytes.NewReader(bodyBytes)).Decode(&payload); err != nil {
		WriteJSONError(w, http.StatusBadRequest, "Invalid webhook JSON body")
		return
	}

	payload.Merchant = strings.TrimSpace(payload.Merchant)
	if payload.Merchant == "" || payload.Amount <= 0 {
		WriteJSONError(w, http.StatusBadRequest, "Missing required fields (merchant, amount)")
		return
	}

	userID, err := h.resolveWebhookUserID(r, tokenUserID)
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if payload.Currency == "" {
		payload.Currency = "INR"
	} else {
		payload.Currency = strings.ToUpper(strings.TrimSpace(payload.Currency))
	}

	txDate := strings.TrimSpace(payload.Date)
	if txDate == "" {
		txDate = time.Now().Format("2006-01-02")
	}

	baseAmount, rate, _ := h.CurrencyService.Convert(payload.Amount, payload.Currency, "INR")

	var catID *int64
	if payload.Category != "" {
		var cid int64
		if err := h.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND name = ?`, userID, payload.Category).Scan(&cid); err == nil && cid > 0 {
			catID = &cid
		}
	}

	var existingCount int
	_ = h.DB.QueryRow(`
		SELECT COUNT(*) FROM transactions
		WHERE user_id = ? AND vendor = ? AND original_amount = ? AND date = ?`,
		userID, payload.Merchant, payload.Amount, txDate).Scan(&existingCount)

	isAnomaly := 0
	anomalyReason := ""
	if existingCount > 0 {
		isAnomaly = 1
		anomalyReason = "Automated Bank Webhook Duplicate Charge Warning"
	}

	_, err = h.DB.Exec(`
		INSERT INTO transactions (
			user_id, category_id, amount, original_amount, original_currency, exchange_rate,
			vendor, description, date, source, payment_method, is_recurring, is_anomaly, anomaly_reason
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'Automated Bank Ingestion', ?, 'bank_sync', 'Bank Webhook', 0, ?, ?)`,
		userID, catID, baseAmount, payload.Amount, payload.Currency, rate, payload.Merchant, txDate, isAnomaly, anomalyReason,
	)

	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to record transaction: %v", err))
		return
	}

	_, _ = h.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'bank_webhook_received', ?)`,
		userID, fmt.Sprintf("Ingested %.2f %s (₹%.2f INR) from %s (TxID: %s)", payload.Amount, payload.Currency, baseAmount, payload.Merchant, payload.TransactionID),
	)

	h.writeIdempotentJSON(w, idemKey, map[string]interface{}{
		"status":           "success",
		"message":          "Bank transaction ingested into ledger",
		"transactionId":    payload.TransactionID,
		"normalizedAmount": baseAmount,
		"baseCurrency":     "INR",
		"isAnomaly":        isAnomaly == 1,
	})
}

func (h *BankSyncHandler) SMSIngestionAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	bodyBytes, idemKey, tokenUserID, ok := h.readAndVerifyWebhook(w, r)
	if !ok {
		return
	}

	var req struct {
		SMS     string `json:"sms"`
		Text    string `json:"text"`
		Message string `json:"message"`
		Body    string `json:"body"`
		Sender  string `json:"sender"`
		App     string `json:"app"`
	}

	contentType := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(contentType, "application/x-www-form-urlencoded") {
		if vals, err := url.ParseQuery(string(bodyBytes)); err == nil {
			req.SMS = firstNonEmpty(vals.Get("sms"), vals.Get("text"), vals.Get("message"), vals.Get("body"))
			req.Sender = firstNonEmpty(vals.Get("sender"), vals.Get("app"), vals.Get("from"))
		}
	} else if err := json.NewDecoder(bytes.NewReader(bodyBytes)).Decode(&req); err != nil {
		// Allow raw text/plain from simple phone forwarder apps
		raw := strings.TrimSpace(string(bodyBytes))
		if raw != "" && !strings.HasPrefix(raw, "{") {
			req.SMS = raw
		} else {
			WriteJSONError(w, http.StatusBadRequest, "Invalid JSON payload; expected {\"sms\": \"...\", \"sender\": \"...\"}")
			return
		}
	}

	smsText := strings.TrimSpace(firstNonEmpty(req.SMS, req.Text, req.Message, req.Body))
	if smsText == "" {
		WriteJSONError(w, http.StatusBadRequest, "SMS or notification text body is required")
		return
	}

	userID, err := h.resolveWebhookUserID(r, tokenUserID)
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Ignore OTPs, failed payments, incoming credits/refunds, and balance alerts cleanly (HTTP 200)
	if ignore, reason := h.AIService.IsNonExpenseMessage(smsText); ignore {
		h.writeIdempotentJSON(w, idemKey, map[string]interface{}{
			"status":  "ignored",
			"message": reason,
		})
		return
	}

	parsed, err := h.AIService.ParseReceiptOrText(smsText)
	if err != nil || parsed == nil {
		WriteJSONError(w, http.StatusInternalServerError, "Failed to parse SMS transaction text")
		return
	}

	if parsed.Amount <= 0 {
		h.writeIdempotentJSON(w, idemKey, map[string]interface{}{
			"status":  "ignored",
			"message": "No valid transaction amount detected in message",
		})
		return
	}

	// 1. Deduplicate by UPI Ref / UTR number
	if parsed.ExternalRef != "" {
		var existingID int64
		if err := h.DB.QueryRow(`SELECT id FROM transactions WHERE user_id = ? AND external_ref = ? LIMIT 1`, userID, parsed.ExternalRef).Scan(&existingID); err == nil && existingID > 0 {
			h.writeIdempotentJSON(w, idemKey, map[string]interface{}{
				"status":        "duplicate",
				"message":       fmt.Sprintf("Transaction already recorded (UPI Ref %s)", parsed.ExternalRef),
				"transactionId": existingID,
				"externalRef":   parsed.ExternalRef,
			})
			return
		}
	}

	// 2. Self-transfer detection: if an opposite-direction synced txn for the exact same amount arrived within 2 minutes,
	// cancel out the self-transfer pair so moving money between your own bank accounts doesn't inflate spend or income.
	txDirectionType := "expense"
	if strings.EqualFold(parsed.SuggestedCategory, "Salary & Income") {
		txDirectionType = "income"
	}
	oppositeType := "income"
	if txDirectionType == "income" {
		oppositeType = "expense"
	}
	var pairedID int64
	var pairedRef string
	if err := h.DB.QueryRow(`
		SELECT t.id, COALESCE(t.external_ref, '')
		FROM transactions t
		LEFT JOIN categories c ON t.category_id = c.id
		WHERE t.user_id = ? AND ABS(t.original_amount - ?) < 0.01 AND t.date = ?
		  AND COALESCE(c.type, 'expense') = ?
		  AND t.source IN ('sms_auto_sync', 'payment_app_api', 'gmail_auto_sync')
		  AND t.created_at >= datetime('now', '-2 minutes')
		ORDER BY t.id DESC LIMIT 1`,
		userID, parsed.Amount, parsed.Date, oppositeType,
	).Scan(&pairedID, &pairedRef); err == nil && pairedID > 0 {
		if pairedRef != "" {
			_, _ = h.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, pairedRef)
		}
		if parsed.ExternalRef != "" {
			_, _ = h.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, parsed.ExternalRef)
		}
		_, _ = h.DB.Exec(`DELETE FROM transactions WHERE id = ? AND user_id = ?`, pairedID, userID)
		_, _ = h.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'sms_self_transfer_ignored', ?)`,
			userID, fmt.Sprintf("Detected & excluded self-transfer pair of %.2f %s", parsed.Amount, parsed.Currency),
		)
		h.writeIdempotentJSON(w, idemKey, map[string]interface{}{
			"status":  "ignored",
			"message": fmt.Sprintf("Detected self-transfer of %.2f %s between your own accounts — excluded from spend/income", parsed.Amount, parsed.Currency),
		})
		return
	}

	// 3. Deduplicate GPay/PhonePe notification + Bank SMS arriving within 3 minutes for the same amount & direction (debit vs credit)
	var recentID int64
	var recentRef string
	if err := h.DB.QueryRow(`
		SELECT t.id, COALESCE(t.external_ref, '')
		FROM transactions t
		LEFT JOIN categories c ON t.category_id = c.id
		WHERE t.user_id = ? AND ABS(t.original_amount - ?) < 0.01 AND t.date = ?
		  AND COALESCE(c.type, 'expense') = ?
		  AND t.source IN ('sms_auto_sync', 'payment_app_api', 'gmail_auto_sync')
		  AND t.created_at >= datetime('now', '-3 minutes')
		ORDER BY t.id DESC LIMIT 1`,
		userID, parsed.Amount, parsed.Date, txDirectionType,
	).Scan(&recentID, &recentRef); err == nil && recentID > 0 {
		if recentRef == "" && parsed.ExternalRef != "" {
			_, _ = h.DB.Exec(`UPDATE transactions SET external_ref = ? WHERE id = ?`, parsed.ExternalRef, recentID)
		}
		h.writeIdempotentJSON(w, idemKey, map[string]interface{}{
			"status":        "duplicate",
			"message":       "Merged duplicate notification/SMS received within 3 minutes for the same amount",
			"transactionId": recentID,
			"externalRef":   parsed.ExternalRef,
		})
		return
	}

	baseAmount, rate, _ := h.CurrencyService.Convert(parsed.Amount, parsed.Currency, "INR")

	var catID *int64
	if parsed.SuggestedCategory != "" {
		var cid int64
		if err := h.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND name = ?`, userID, parsed.SuggestedCategory).Scan(&cid); err == nil && cid > 0 {
			catID = &cid
		}
	}
	if catID == nil && txDirectionType == "income" {
		var cid int64
		if err := h.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND type = 'income' LIMIT 1`, userID).Scan(&cid); err == nil && cid > 0 {
			catID = &cid
		}
	}

	isAnomaly := 0
	if parsed.IsAnomaly {
		isAnomaly = 1
	}

	method := parsed.PaymentMethod
	if sender := strings.TrimSpace(firstNonEmpty(req.Sender, req.App)); sender != "" {
		method = sender
	}
	if method == "" {
		method = "UPI"
	}

	desc := "Automated UPI / SMS Sync"
	if parsed.ExternalRef != "" {
		desc = fmt.Sprintf("Automated UPI / SMS Sync (Ref: %s)", parsed.ExternalRef)
	}

	_, err = h.DB.Exec(`
		INSERT INTO transactions (
			user_id, category_id, amount, original_amount, original_currency, exchange_rate,
			vendor, description, date, source, payment_method, is_recurring, is_anomaly, anomaly_reason, external_ref
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'sms_auto_sync', ?, 0, ?, ?, ?)`,
		userID, catID, baseAmount, parsed.Amount, parsed.Currency, rate,
		parsed.Vendor, desc, parsed.Date, method, isAnomaly, parsed.AnomalyReason, parsed.ExternalRef,
	)

	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to store transaction: %v", err))
		return
	}

	_, _ = h.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'sms_payment_synced', ?)`,
		userID, fmt.Sprintf("Parsed UPI/SMS from %s: %.2f %s (₹%.2f INR) at %s", method, parsed.Amount, parsed.Currency, baseAmount, parsed.Vendor),
	)

	h.writeIdempotentJSON(w, idemKey, map[string]interface{}{
		"status":           "success",
		"message":          "UPI / Payment alert parsed and added to ledger",
		"extractedData":    parsed,
		"normalizedAmount": baseAmount,
		"baseCurrency":     "INR",
		"paymentAppSender": method,
		"externalRef":      parsed.ExternalRef,
	})
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (h *BankSyncHandler) PaymentAppWebhookAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	bodyBytes, idemKey, tokenUserID, ok := h.readAndVerifyWebhook(w, r)
	if !ok {
		return
	}

	var payload struct {
		AppName       string  `json:"appName"`
		TxnID         string  `json:"txnId"`
		Merchant      string  `json:"merchant"`
		Amount        float64 `json:"amount"`
		Currency      string  `json:"currency"`
		Category      string  `json:"category"`
		PaymentMethod string  `json:"paymentMethod"`
		Date          string  `json:"date"`
	}

	if err := json.NewDecoder(bytes.NewReader(bodyBytes)).Decode(&payload); err != nil || strings.TrimSpace(payload.Merchant) == "" || payload.Amount <= 0 {
		WriteJSONError(w, http.StatusBadRequest, "Invalid payment webhook payload")
		return
	}

	userID, err := h.resolveWebhookUserID(r, tokenUserID)
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if payload.Currency == "" {
		payload.Currency = "INR"
	} else {
		payload.Currency = strings.ToUpper(strings.TrimSpace(payload.Currency))
	}
	if payload.Date == "" {
		payload.Date = time.Now().Format("2006-01-02")
	}
	if payload.AppName == "" {
		payload.AppName = "Payment App"
	}
	if payload.PaymentMethod == "" {
		payload.PaymentMethod = "UPI / Wallet"
	}

	baseAmount, rate, _ := h.CurrencyService.Convert(payload.Amount, payload.Currency, "INR")

	var catID *int64
	if payload.Category != "" {
		var cid int64
		_ = h.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND name = ?`, userID, payload.Category).Scan(&cid)
		if cid > 0 {
			catID = &cid
		}
	}

	_, err = h.DB.Exec(`
		INSERT INTO transactions (
			user_id, category_id, amount, original_amount, original_currency, exchange_rate,
			vendor, description, date, source, payment_method, is_recurring, is_anomaly, anomaly_reason
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'payment_app_api', ?, 0, 0, '')`,
		userID, catID, baseAmount, payload.Amount, payload.Currency, rate,
		strings.TrimSpace(payload.Merchant), fmt.Sprintf("Direct %s API Sync (Txn: %s)", payload.AppName, payload.TxnID), payload.Date, payload.PaymentMethod,
	)

	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to log payment transaction: %v", err))
		return
	}

	_, _ = h.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'payment_webhook_received', ?)`,
		userID, fmt.Sprintf("Ingested %.2f %s (₹%.2f INR) from %s via %s (Txn: %s)", payload.Amount, payload.Currency, baseAmount, payload.Merchant, payload.AppName, payload.TxnID),
	)

	h.writeIdempotentJSON(w, idemKey, map[string]interface{}{
		"status":           "success",
		"message":          fmt.Sprintf("Payment from %s successfully recorded into PulseMatrix Ledger", payload.AppName),
		"txnId":            payload.TxnID,
		"normalizedAmount": baseAmount,
		"baseCurrency":     "INR",
	})
}
