package services

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"expense-matrix/db"
)

type GmailSyncService struct {
	DB                 *db.DB
	AIService          *AIService
	CurrencyService    *CurrencyService
	GoogleClientID     string
	GoogleClientSecret string
}

func NewGmailSyncService(database *db.DB, ai *AIService, cs *CurrencyService, googleClientID, googleClientSecret string) *GmailSyncService {
	return &GmailSyncService{
		DB:                 database,
		AIService:          ai,
		CurrencyService:    cs,
		GoogleClientID:     strings.TrimSpace(googleClientID),
		GoogleClientSecret: strings.TrimSpace(googleClientSecret),
	}
}

type GmailSyncSummary struct {
	Scanned  int    `json:"scanned"`
	Imported int    `json:"imported"`
	Skipped  int    `json:"skipped"`
	Error    string `json:"error,omitempty"`
}

var (
	reHTMLTag         = regexp.MustCompile(`<[^>]+>`)
	reMultiSpace      = regexp.MustCompile(`[ \t]{2,}`)
	reMultiNewline    = regexp.MustCompile(`\n{3,}`)
	reIMAPSizeMarker  = regexp.MustCompile(`\{(\d+)\}$`)
	reGmailCurrency   = regexp.MustCompile(`(?i)(?:₹|\brs\.?\s*[0-9]|\binr\s*[0-9])`)
	reGmailBankSignal = regexp.MustCompile(`(?i)(?:\bdebited\s+(?:from|by|for|with)\b|\bcredited\s+(?:to|by|with|for)\b|\breceived\s+in\b|\bspent\s+on\b|\bvia\s+upi\b|\bupi\s*ref|\brrn\b|\butr\b|\bvpa\b|\ba/c\b|\bacct\b|\baccount\s+x{1,4}[0-9]{2,6}|\bslice\s+account\b|\bcard\s+ending\b|\btrf\s+to\b)`)
	reGmailPromoNoise = regexp.MustCompile(`(?i)(?:\bunsubscribe\b|\bview\s+in\s+browser\b|\bnewsletter\b|\bwebinar\b|\bjob\s+alert\b|\bscholarship\b|\bpre-approved\b|\bapply\s+now\b|\bspecial\s+offer\b)`)
)

// IsBankTransactionEmail strictly validates whether an email is a genuine bank/UPI debit or credit alert
// (rejecting newsletters, scholarships, job alerts, and promotional emails that casually mention money).
func IsBankTransactionEmail(combined string) bool {
	if !reGmailCurrency.MatchString(combined) {
		return false
	}
	if !reGmailBankSignal.MatchString(combined) {
		return false
	}
	// If it looks like a newsletter/promo, only allow if it has explicit bank account/RRN/UPI ref markers
	if reGmailPromoNoise.MatchString(combined) {
		lower := strings.ToLower(combined)
		hasStrictBankRef := strings.Contains(lower, "rrn") ||
			strings.Contains(lower, "upi ref") ||
			strings.Contains(lower, "utr") ||
			strings.Contains(lower, "a/c") ||
			strings.Contains(lower, "slice account")
		if !hasStrictBankRef {
			return false
		}
	}
	return true
}

// SyncAllEnabledUsers polls Gmail (via OAuth REST API or IMAP) for every enabled user.
func (g *GmailSyncService) SyncAllEnabledUsers() {
	rows, err := g.DB.Query(`
		SELECT user_id, COALESCE(auth_mode, 'imap'), COALESCE(email, ''), COALESCE(app_password, ''),
		       COALESCE(access_token, ''), COALESCE(refresh_token, ''), COALESCE(token_expiry, '')
		FROM gmail_integrations
		WHERE enabled = 1 AND email != ''`)
	if err != nil {
		return
	}
	defer rows.Close()

	type cfgRow struct {
		userID       int64
		authMode     string
		email        string
		pass         string
		accessToken  string
		refreshToken string
		tokenExpiry  string
	}
	var list []cfgRow
	for rows.Next() {
		var r cfgRow
		if rows.Scan(&r.userID, &r.authMode, &r.email, &r.pass, &r.accessToken, &r.refreshToken, &r.tokenExpiry) == nil {
			list = append(list, r)
		}
	}

	for _, item := range list {
		if item.authMode == "oauth" && (item.refreshToken != "" || item.accessToken != "") {
			_, _ = g.SyncUserOAuth(item.userID, item.email, item.accessToken, item.refreshToken, item.tokenExpiry)
		} else if item.pass != "" {
			_, _ = g.SyncUser(item.userID, item.email, item.pass)
		}
	}
}

// RefreshOAuthToken exchanges a stored Google refresh_token for a fresh access_token.
func (g *GmailSyncService) RefreshOAuthToken(userID int64, refreshToken string) (string, error) {
	if g.GoogleClientID == "" || g.GoogleClientSecret == "" || strings.TrimSpace(refreshToken) == "" {
		return "", fmt.Errorf("Gmail OAuth refresh token not available; please reconnect Gmail with Google")
	}
	form := url.Values{}
	form.Set("client_id", g.GoogleClientID)
	form.Set("client_secret", g.GoogleClientSecret)
	form.Set("refresh_token", refreshToken)
	form.Set("grant_type", "refresh_token")

	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.PostForm("https://oauth2.googleapis.com/token", form)
	if err != nil {
		return "", fmt.Errorf("failed to refresh Gmail token: %w", err)
	}
	defer resp.Body.Close()

	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("Google token refresh failed (%s) — please reconnect Gmail with Google", tok.Error)
	}

	expiry := time.Now().Add(time.Duration(tok.ExpiresIn-60) * time.Second).UTC().Format(time.RFC3339)
	_, _ = g.DB.Exec(`UPDATE gmail_integrations SET access_token = ?, token_expiry = ?, updated_at = CURRENT_TIMESTAMP WHERE user_id = ?`, tok.AccessToken, expiry, userID)
	return tok.AccessToken, nil
}

// SyncUserOAuth fetches recent bank/UPI emails via the official Gmail REST API (1-Click Google OAuth).
func (g *GmailSyncService) SyncUserOAuth(userID int64, emailAddr, accessToken, refreshToken, tokenExpiry string) (*GmailSyncSummary, error) {
	summary := &GmailSyncSummary{}

	// Refresh token if missing or expired
	needsRefresh := strings.TrimSpace(accessToken) == ""
	if !needsRefresh && strings.TrimSpace(tokenExpiry) != "" {
		if exp, err := time.Parse(time.RFC3339, tokenExpiry); err == nil && time.Now().After(exp) {
			needsRefresh = true
		}
	}
	if needsRefresh {
		fresh, err := g.RefreshOAuthToken(userID, refreshToken)
		if err != nil {
			return summary, err
		}
		accessToken = fresh
	}

	client := &http.Client{Timeout: 20 * time.Second}
	q := url.QueryEscape(`newer_than:30d (debited OR credited OR "received in" OR UPI OR slice OR "spent on")`)
	listURL := "https://gmail.googleapis.com/gmail/v1/users/me/messages?maxResults=40&q=" + q

	req, _ := http.NewRequest("GET", listURL, nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := client.Do(req)
	if err != nil {
		return summary, fmt.Errorf("Gmail API request failed: %w", err)
	}

	// Retry once on 401 by refreshing token
	if resp.StatusCode == http.StatusUnauthorized && refreshToken != "" {
		resp.Body.Close()
		fresh, rErr := g.RefreshOAuthToken(userID, refreshToken)
		if rErr != nil {
			return summary, rErr
		}
		accessToken = fresh
		req, _ = http.NewRequest("GET", listURL, nil)
		req.Header.Set("Authorization", "Bearer "+accessToken)
		resp, err = client.Do(req)
		if err != nil {
			return summary, fmt.Errorf("Gmail API retry failed: %w", err)
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return summary, fmt.Errorf("Gmail API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var listResp struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		return summary, fmt.Errorf("failed to parse Gmail list response: %w", err)
	}

	for _, m := range listResp.Messages {
		msgKey := "gmailapi:" + m.ID
		var seen int
		if err := g.DB.QueryRow(`SELECT 1 FROM processed_external_refs WHERE user_id = ? AND external_ref = ? LIMIT 1`, userID, msgKey).Scan(&seen); err == nil && seen == 1 {
			summary.Skipped++
			continue
		}

		msgURL := fmt.Sprintf("https://gmail.googleapis.com/gmail/v1/users/me/messages/%s?format=full", m.ID)
		mReq, _ := http.NewRequest("GET", msgURL, nil)
		mReq.Header.Set("Authorization", "Bearer "+accessToken)
		mResp, err := client.Do(mReq)
		if err != nil || mResp.StatusCode != http.StatusOK {
			if mResp != nil {
				mResp.Body.Close()
			}
			continue
		}

		var fullMsg gmailAPIMessage
		err = json.NewDecoder(mResp.Body).Decode(&fullMsg)
		mResp.Body.Close()
		if err != nil {
			continue
		}

		summary.Scanned++
		from, subject, rfcMsgID, bodyText := extractGmailAPIFields(&fullMsg)
		if rfcMsgID != "" {
			altKey := "gmail:" + strings.Trim(rfcMsgID, "<> ")
			if err := g.DB.QueryRow(`SELECT 1 FROM processed_external_refs WHERE user_id = ? AND external_ref = ? LIMIT 1`, userID, altKey).Scan(&seen); err == nil && seen == 1 {
				_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, msgKey)
				summary.Skipped++
				continue
			}
		}

		if g.ingestParsedEmail(userID, from, subject, msgKey, bodyText) {
			summary.Imported++
		} else {
			summary.Skipped++
		}
	}

	_, _ = g.DB.Exec(`UPDATE gmail_integrations SET last_sync_at = CURRENT_TIMESTAMP, last_error = '' WHERE user_id = ?`, userID)
	return summary, nil
}

type gmailAPIMessage struct {
	ID      string           `json:"id"`
	Snippet string           `json:"snippet"`
	Payload *gmailAPIPayload `json:"payload"`
}

type gmailAPIPayload struct {
	MimeType string `json:"mimeType"`
	Headers  []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"headers"`
	Body *struct {
		Data string `json:"data"`
	} `json:"body"`
	Parts []*gmailAPIPayload `json:"parts"`
}

func extractGmailAPIFields(msg *gmailAPIMessage) (from, subject, rfcMsgID, body string) {
	if msg == nil || msg.Payload == nil {
		return "", "", "", ""
	}
	for _, h := range msg.Payload.Headers {
		switch strings.ToLower(h.Name) {
		case "from":
			from = h.Value
		case "subject":
			subject = h.Value
		case "message-id":
			rfcMsgID = h.Value
		}
	}
	plain, html := collectGmailAPIParts(msg.Payload)
	if strings.TrimSpace(plain) != "" {
		body = plain
	} else if strings.TrimSpace(html) != "" {
		body = stripHTML(html)
	} else {
		body = msg.Snippet
	}
	if len(body) > 1500 {
		body = body[:1500]
	}
	return from, subject, rfcMsgID, strings.TrimSpace(body)
}

func collectGmailAPIParts(p *gmailAPIPayload) (plain, html string) {
	if p == nil {
		return "", ""
	}
	if p.Body != nil && p.Body.Data != "" {
		if decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(p.Body.Data, "=")); err == nil {
			mt := strings.ToLower(p.MimeType)
			if strings.Contains(mt, "text/plain") {
				plain = string(decoded)
			} else if strings.Contains(mt, "text/html") {
				html = string(decoded)
			}
		}
	}
	for _, child := range p.Parts {
		cp, ch := collectGmailAPIParts(child)
		if plain == "" && cp != "" {
			plain = cp
		}
		if html == "" && ch != "" {
			html = ch
		}
	}
	return plain, html
}

func (g *GmailSyncService) ingestParsedEmail(userID int64, from, subject, msgKey, bodyText string) bool {
	combined := strings.TrimSpace(subject + "\n" + bodyText)
	if len(combined) < 10 {
		return false
	}
	if !IsBankTransactionEmail(combined) {
		return false
	}
	if ignore, _ := g.AIService.IsNonExpenseMessage(combined); ignore {
		return false
	}

	parsed, err := g.AIService.ParseReceiptOrText(combined)
	if err != nil || parsed == nil || parsed.Amount <= 0 {
		return false
	}

	extRef := strings.TrimSpace(parsed.ExternalRef)
	if extRef == "" {
		extRef = msgKey
	}

	if extRef != "" {
		var seen int
		if err := g.DB.QueryRow(`SELECT 1 FROM processed_external_refs WHERE user_id = ? AND external_ref = ? LIMIT 1`, userID, extRef).Scan(&seen); err == nil && seen == 1 {
			return false
		}
		var exists int64
		if err := g.DB.QueryRow(`SELECT id FROM transactions WHERE user_id = ? AND external_ref = ? LIMIT 1`, userID, extRef).Scan(&exists); err == nil && exists > 0 {
			_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, extRef)
			return false
		}
	}

	txDirectionType := "expense"
	if strings.EqualFold(parsed.SuggestedCategory, "Salary & Income") {
		txDirectionType = "income"
	}
	oppositeType := "income"
	if txDirectionType == "income" {
		oppositeType = "expense"
	}
	var pairedID int64
	if err := g.DB.QueryRow(`
		SELECT t.id
		FROM transactions t
		LEFT JOIN categories c ON t.category_id = c.id
		WHERE t.user_id = ? AND ABS(t.original_amount - ?) < 0.01 AND t.date = ?
		  AND COALESCE(c.type, 'expense') = ?
		  AND t.source IN ('sms_auto_sync', 'payment_app_api', 'gmail_auto_sync')
		  AND t.created_at >= datetime('now', '-2 minutes')
		LIMIT 1`, userID, parsed.Amount, parsed.Date, oppositeType).Scan(&pairedID); err == nil && pairedID > 0 {
		_, _ = g.DB.Exec(`DELETE FROM transactions WHERE id = ? AND user_id = ?`, pairedID, userID)
		if extRef != "" {
			_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, extRef)
		}
		if msgKey != "" {
			_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, msgKey)
		}
		return false
	}

	var recentID int64
	if err := g.DB.QueryRow(`
		SELECT t.id
		FROM transactions t
		LEFT JOIN categories c ON t.category_id = c.id
		WHERE t.user_id = ? AND ABS(t.original_amount - ?) < 0.01 AND t.date = ?
		  AND COALESCE(c.type, 'expense') = ?
		  AND t.source IN ('sms_auto_sync', 'payment_app_api', 'gmail_auto_sync')
		  AND t.created_at >= datetime('now', '-5 minutes')
		LIMIT 1`, userID, parsed.Amount, parsed.Date, txDirectionType).Scan(&recentID); err == nil && recentID > 0 {
		return false
	}

	baseAmount, rate, _ := g.CurrencyService.Convert(parsed.Amount, parsed.Currency, "INR")

	var catID *int64
	if parsed.SuggestedCategory != "" {
		var cid int64
		if err := g.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND name = ?`, userID, parsed.SuggestedCategory).Scan(&cid); err == nil && cid > 0 {
			catID = &cid
		}
	}
	if catID == nil && txDirectionType == "income" {
		var cid int64
		if err := g.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND type = 'income' LIMIT 1`, userID).Scan(&cid); err == nil && cid > 0 {
			catID = &cid
		}
	}

	method := parsed.PaymentMethod
	if method == "" {
		method = "Gmail Bank Alert"
	}
	desc := "Auto-synced from Gmail"
	if from != "" {
		desc = fmt.Sprintf("Gmail (%s)", truncateStr(from, 36))
	}
	if parsed.ExternalRef != "" {
		desc += fmt.Sprintf(" · Ref %s", parsed.ExternalRef)
	}

	isAnomaly := 0
	if parsed.IsAnomaly {
		isAnomaly = 1
	}

	_, err = g.DB.Exec(`
		INSERT INTO transactions (
			user_id, category_id, amount, original_amount, original_currency, exchange_rate,
			vendor, description, date, source, payment_method, is_recurring, is_anomaly, anomaly_reason, external_ref
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'gmail_auto_sync', ?, 0, ?, ?, ?)`,
		userID, catID, baseAmount, parsed.Amount, parsed.Currency, rate,
		parsed.Vendor, desc, parsed.Date, method, isAnomaly, parsed.AnomalyReason, extRef,
	)
	if err != nil {
		return false
	}
	if extRef != "" {
		_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, extRef)
	}
	if msgKey != "" && msgKey != extRef {
		_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, msgKey)
	}
	_, _ = g.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'gmail_payment_synced', ?)`,
		userID, fmt.Sprintf("Gmail Sync: %.2f %s (₹%.2f INR) — %s (%s)", parsed.Amount, parsed.Currency, baseAmount, parsed.Vendor, parsed.SuggestedCategory),
	)
	return true
}

// SyncUser connects to Gmail IMAP over TLS, fetches recent bank/UPI emails without marking them read,
// parses debit & credit alerts, and inserts new transactions into the user's ledger.
func (g *GmailSyncService) SyncUser(userID int64, emailAddr, appPassword string) (*GmailSyncSummary, error) {
	summary := &GmailSyncSummary{}
	emailAddr = strings.TrimSpace(emailAddr)
	cleanPass := strings.ReplaceAll(strings.TrimSpace(appPassword), " ", "")

	if emailAddr == "" || cleanPass == "" {
		return summary, fmt.Errorf("Gmail address and App Password are required")
	}

	dialer := &net.Dialer{Timeout: 12 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", "imap.gmail.com:993", &tls.Config{
		ServerName: "imap.gmail.com",
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		return summary, fmt.Errorf("could not connect to Gmail IMAP: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(35 * time.Second))

	ic := &imapClient{
		conn: conn,
		r:    bufio.NewReaderSize(conn, 64*1024),
	}

	// Read server greeting
	if _, err := ic.r.ReadString('\n'); err != nil {
		return summary, fmt.Errorf("Gmail IMAP greeting failed: %w", err)
	}

	if _, err := ic.cmd(fmt.Sprintf("LOGIN %s %s", imapQuote(emailAddr), imapQuote(cleanPass))); err != nil {
		return summary, fmt.Errorf("Gmail login failed — verify your 16-character Google App Password (2-Step Verification must be ON)")
	}
	defer func() { _, _ = ic.cmd("LOGOUT") }()

	if _, err := ic.cmd("SELECT INBOX"); err != nil {
		return summary, fmt.Errorf("failed to open INBOX: %w", err)
	}

	// Search messages from the last 30 days (never deletes old transactions)
	sinceDate := time.Now().AddDate(0, 0, -30).Format("02-Jan-2006")
	searchLines, err := ic.cmd("SEARCH SINCE " + sinceDate)
	if err != nil {
		return summary, fmt.Errorf("Gmail search failed: %w", err)
	}

	var seqNums []string
	for _, line := range searchLines {
		if strings.HasPrefix(line, "* SEARCH") {
			fields := strings.Fields(strings.TrimPrefix(line, "* SEARCH"))
			seqNums = append(seqNums, fields...)
		}
	}

	// Process up to the 60 most recent emails per sync cycle
	if len(seqNums) > 60 {
		seqNums = seqNums[len(seqNums)-60:]
	}

	for i := len(seqNums) - 1; i >= 0; i-- {
		seq := seqNums[i]
		rawEmail, err := ic.fetchBodyPeek(seq)
		if err != nil || len(rawEmail) == 0 {
			continue
		}
		summary.Scanned++

		from, subject, msgID, bodyText := extractEmailFields(rawEmail)
		msgKey := ""
		if strings.TrimSpace(msgID) != "" {
			msgKey = "gmail:" + strings.Trim(msgID, "<> ")
			var seen int
			if err := g.DB.QueryRow(`SELECT 1 FROM processed_external_refs WHERE user_id = ? AND external_ref = ? LIMIT 1`, userID, msgKey).Scan(&seen); err == nil && seen == 1 {
				summary.Skipped++
				continue
			}
		}

		combined := strings.TrimSpace(subject + "\n" + bodyText)
		if len(combined) < 10 {
			summary.Skipped++
			continue
		}

		if !IsBankTransactionEmail(combined) {
			summary.Skipped++
			continue
		}

		if ignore, _ := g.AIService.IsNonExpenseMessage(combined); ignore {
			summary.Skipped++
			continue
		}

		parsed, err := g.AIService.ParseReceiptOrText(combined)
		if err != nil || parsed == nil || parsed.Amount <= 0 {
			summary.Skipped++
			continue
		}

		extRef := strings.TrimSpace(parsed.ExternalRef)
		if extRef == "" {
			extRef = msgKey
		}

		// Deduplicate against BOTH active transactions AND previously processed/deleted refs
		if extRef != "" {
			var seen int
			if err := g.DB.QueryRow(`SELECT 1 FROM processed_external_refs WHERE user_id = ? AND external_ref = ? LIMIT 1`, userID, extRef).Scan(&seen); err == nil && seen == 1 {
				summary.Skipped++
				continue
			}
			var exists int64
			if err := g.DB.QueryRow(`SELECT id FROM transactions WHERE user_id = ? AND external_ref = ? LIMIT 1`, userID, extRef).Scan(&exists); err == nil && exists > 0 {
				_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, extRef)
				summary.Skipped++
				continue
			}
		}

		// Self-transfer detection: if an opposite-direction synced txn for the exact same amount arrived within 2 minutes, cancel out the pair
		txDirectionType := "expense"
		if strings.EqualFold(parsed.SuggestedCategory, "Salary & Income") {
			txDirectionType = "income"
		}
		oppositeType := "income"
		if txDirectionType == "income" {
			oppositeType = "expense"
		}
		var pairedID int64
		if err := g.DB.QueryRow(`
			SELECT t.id
			FROM transactions t
			LEFT JOIN categories c ON t.category_id = c.id
			WHERE t.user_id = ? AND ABS(t.original_amount - ?) < 0.01 AND t.date = ?
			  AND COALESCE(c.type, 'expense') = ?
			  AND t.source IN ('sms_auto_sync', 'payment_app_api', 'gmail_auto_sync')
			  AND t.created_at >= datetime('now', '-2 minutes')
			LIMIT 1`, userID, parsed.Amount, parsed.Date, oppositeType).Scan(&pairedID); err == nil && pairedID > 0 {
			_, _ = g.DB.Exec(`DELETE FROM transactions WHERE id = ? AND user_id = ?`, pairedID, userID)
			if extRef != "" {
				_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, extRef)
			}
			if msgKey != "" {
				_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, msgKey)
			}
			summary.Skipped++
			continue
		}

		// Deduplicate against an SMS/notification logged within 5 minutes for the same amount & direction (debit vs credit)
		var recentID int64
		if err := g.DB.QueryRow(`
			SELECT t.id
			FROM transactions t
			LEFT JOIN categories c ON t.category_id = c.id
			WHERE t.user_id = ? AND ABS(t.original_amount - ?) < 0.01 AND t.date = ?
			  AND COALESCE(c.type, 'expense') = ?
			  AND t.source IN ('sms_auto_sync', 'payment_app_api', 'gmail_auto_sync')
			  AND t.created_at >= datetime('now', '-5 minutes')
			LIMIT 1`, userID, parsed.Amount, parsed.Date, txDirectionType).Scan(&recentID); err == nil && recentID > 0 {
			summary.Skipped++
			continue
		}

		baseAmount, rate, _ := g.CurrencyService.Convert(parsed.Amount, parsed.Currency, "INR")

		var catID *int64
		if parsed.SuggestedCategory != "" {
			var cid int64
			if err := g.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND name = ?`, userID, parsed.SuggestedCategory).Scan(&cid); err == nil && cid > 0 {
				catID = &cid
			}
		}
		if catID == nil && txDirectionType == "income" {
			var cid int64
			if err := g.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND type = 'income' LIMIT 1`, userID).Scan(&cid); err == nil && cid > 0 {
				catID = &cid
			}
		}

		method := parsed.PaymentMethod
		if method == "" {
			method = "Gmail Bank Alert"
		}
		desc := "Auto-synced from Gmail"
		if from != "" {
			desc = fmt.Sprintf("Gmail (%s)", truncateStr(from, 36))
		}
		if parsed.ExternalRef != "" {
			desc += fmt.Sprintf(" · Ref %s", parsed.ExternalRef)
		}

		isAnomaly := 0
		if parsed.IsAnomaly {
			isAnomaly = 1
		}

		_, err = g.DB.Exec(`
			INSERT INTO transactions (
				user_id, category_id, amount, original_amount, original_currency, exchange_rate,
				vendor, description, date, source, payment_method, is_recurring, is_anomaly, anomaly_reason, external_ref
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'gmail_auto_sync', ?, 0, ?, ?, ?)`,
			userID, catID, baseAmount, parsed.Amount, parsed.Currency, rate,
			parsed.Vendor, desc, parsed.Date, method, isAnomaly, parsed.AnomalyReason, extRef,
		)
		if err == nil {
			summary.Imported++
			if extRef != "" {
				_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, extRef)
			}
			if msgKey != "" && msgKey != extRef {
				_, _ = g.DB.Exec(`INSERT OR IGNORE INTO processed_external_refs (user_id, external_ref) VALUES (?, ?)`, userID, msgKey)
			}
			_, _ = g.DB.Exec(`INSERT INTO audit_logs (user_id, action, details) VALUES (?, 'gmail_payment_synced', ?)`,
				userID, fmt.Sprintf("Gmail Sync: %.2f %s (₹%.2f INR) — %s (%s)", parsed.Amount, parsed.Currency, baseAmount, parsed.Vendor, parsed.SuggestedCategory),
			)
		}
	}

	_, _ = g.DB.Exec(`UPDATE gmail_integrations SET last_sync_at = CURRENT_TIMESTAMP, last_error = '' WHERE user_id = ?`, userID)
	return summary, nil
}

type imapClient struct {
	conn net.Conn
	r    *bufio.Reader
	seq  int
}

func imapQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func (c *imapClient) nextTag() string {
	c.seq++
	return fmt.Sprintf("A%04d", c.seq)
}

func (c *imapClient) cmd(command string) ([]string, error) {
	tag := c.nextTag()
	if _, err := fmt.Fprintf(c.conn, "%s %s\r\n", tag, command); err != nil {
		return nil, err
	}
	var lines []string
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			return lines, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(trimmed, tag+" ") {
			rest := strings.TrimPrefix(trimmed, tag+" ")
			if strings.HasPrefix(rest, "OK") {
				return lines, nil
			}
			return lines, fmt.Errorf("IMAP error: %s", rest)
		}
		lines = append(lines, trimmed)
	}
}

func (c *imapClient) fetchBodyPeek(seqNum string) ([]byte, error) {
	tag := c.nextTag()
	if _, err := fmt.Fprintf(c.conn, "%s FETCH %s (BODY.PEEK[])\r\n", tag, seqNum); err != nil {
		return nil, err
	}
	var payload []byte
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			return payload, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(trimmed, tag+" ") {
			rest := strings.TrimPrefix(trimmed, tag+" ")
			if strings.HasPrefix(rest, "OK") {
				return payload, nil
			}
			return nil, fmt.Errorf("FETCH failed: %s", rest)
		}
		if m := reIMAPSizeMarker.FindStringSubmatch(trimmed); len(m) > 1 {
			if sz, err := strconv.Atoi(m[1]); err == nil && sz > 0 && sz < 4*1024*1024 {
				buf := make([]byte, sz)
				if _, err := io.ReadFull(c.r, buf); err == nil {
					payload = buf
				}
			}
		}
	}
}

func extractEmailFields(raw []byte) (from, subject, msgID, body string) {
	msg, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		return "", "", "", stripHTML(string(raw))
	}
	dec := new(mime.WordDecoder)
	from = msg.Header.Get("From")
	if decoded, err := dec.DecodeHeader(from); err == nil && decoded != "" {
		from = decoded
	}
	subject = msg.Header.Get("Subject")
	if decoded, err := dec.DecodeHeader(subject); err == nil && decoded != "" {
		subject = decoded
	}
	msgID = msg.Header.Get("Message-ID")

	contentType := msg.Header.Get("Content-Type")
	mediaType, params, _ := mime.ParseMediaType(contentType)

	if strings.HasPrefix(mediaType, "multipart/") && params["boundary"] != "" {
		mr := multipart.NewReader(msg.Body, params["boundary"])
		var plainPart, htmlPart string
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			pType := strings.ToLower(p.Header.Get("Content-Type"))
			pEnc := strings.ToLower(p.Header.Get("Content-Transfer-Encoding"))
			content := decodePartBody(p, pEnc)
			if strings.Contains(pType, "text/plain") && plainPart == "" {
				plainPart = content
			} else if strings.Contains(pType, "text/html") && htmlPart == "" {
				htmlPart = content
			}
		}
		if plainPart != "" {
			body = plainPart
		} else {
			body = stripHTML(htmlPart)
		}
	} else {
		enc := strings.ToLower(msg.Header.Get("Content-Transfer-Encoding"))
		rawBody := decodePartBody(msg.Body, enc)
		if strings.Contains(strings.ToLower(mediaType), "html") {
			body = stripHTML(rawBody)
		} else {
			body = rawBody
		}
	}

	if len(body) > 1500 {
		body = body[:1500]
	}
	return from, subject, msgID, strings.TrimSpace(body)
}

func decodePartBody(r io.Reader, encoding string) string {
	switch encoding {
	case "quoted-printable":
		b, _ := io.ReadAll(quotedprintable.NewReader(r))
		return string(b)
	case "base64":
		b, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, r))
		return string(b)
	default:
		b, _ := io.ReadAll(r)
		return string(b)
	}
}

func stripHTML(s string) string {
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br />", "\n")
	s = strings.ReplaceAll(s, "</p>", "\n")
	s = strings.ReplaceAll(s, "</div>", "\n")
	s = strings.ReplaceAll(s, "</tr>", "\n")
	s = strings.ReplaceAll(s, "</td>", " ")
	s = reHTMLTag.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&#8377;", "₹")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = reMultiSpace.ReplaceAllString(s, " ")
	s = reMultiNewline.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
