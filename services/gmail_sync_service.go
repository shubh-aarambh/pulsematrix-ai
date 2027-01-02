package services

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"

	"expense-matrix/db"
)

type GmailSyncService struct {
	DB              *db.DB
	AIService       *AIService
	CurrencyService *CurrencyService
}

func NewGmailSyncService(database *db.DB, ai *AIService, cs *CurrencyService) *GmailSyncService {
	return &GmailSyncService{
		DB:              database,
		AIService:       ai,
		CurrencyService: cs,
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

// SyncAllEnabledUsers polls Gmail for every user who has enabled built-in Gmail sync.
func (g *GmailSyncService) SyncAllEnabledUsers() {
	rows, err := g.DB.Query(`SELECT user_id, email, app_password FROM gmail_integrations WHERE enabled = 1 AND email != '' AND app_password != ''`)
	if err != nil {
		return
	}
	defer rows.Close()

	type cfgRow struct {
		userID int64
		email  string
		pass   string
	}
	var list []cfgRow
	for rows.Next() {
		var r cfgRow
		if rows.Scan(&r.userID, &r.email, &r.pass) == nil {
			list = append(list, r)
		}
	}

	for _, item := range list {
		_, _ = g.SyncUser(item.userID, item.email, item.pass)
	}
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
