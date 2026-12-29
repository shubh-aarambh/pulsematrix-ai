package services

import (
	"testing"
	"time"

	"expense-matrix/config"
)

func TestHeuristicReceiptAndSMSParser(t *testing.T) {
	ai := NewAIService(&config.Config{EnableAIServices: true})

	parsed, err := ai.ParseReceiptOrText("Paid Rs 450.00 to Starbucks Coffee via Google Pay UPI on 25-Nov-2026 ref 9981273")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.Currency != "INR" {
		t.Errorf("expected currency INR, got %s", parsed.Currency)
	}
	if parsed.Amount != 450.0 {
		t.Errorf("expected amount 450.0, got %.2f", parsed.Amount)
	}
	if parsed.Vendor != "Starbucks Coffee" {
		t.Errorf("expected vendor Starbucks Coffee, got %s", parsed.Vendor)
	}
	if parsed.SuggestedCategory != "Food & Dining" {
		t.Errorf("expected category Food & Dining, got %s", parsed.SuggestedCategory)
	}
	if parsed.PaymentMethod != "Google Pay / UPI" {
		t.Errorf("expected payment method Google Pay / UPI, got %s", parsed.PaymentMethod)
	}
}

func TestIndianBankUPISMSAndNonExpenseFiltering(t *testing.T) {
	ai := NewAIService(&config.Config{EnableAIServices: true})

	// 1. OTP should be ignored
	if ignore, _ := ai.IsNonExpenseMessage("482910 is your OTP for HDFC Bank UPI transaction. Do not share with anyone."); !ignore {
		t.Errorf("expected OTP message to be ignored")
	}

	// 2. Failed transaction should be ignored
	if ignore, _ := ai.IsNonExpenseMessage("Your UPI payment of Rs 500.00 to Swiggy failed due to insufficient balance."); !ignore {
		t.Errorf("expected failed payment to be ignored")
	}

	// 3. Incoming credit should be ALLOWED and parsed as Salary & Income!
	creditMsg := "Rs 1500.00 credited to your A/c XX1234 via UPI from Rahul Ref 436355667788"
	if ignore, reason := ai.IsNonExpenseMessage(creditMsg); ignore {
		t.Errorf("expected incoming credit NOT to be ignored, got: %s", reason)
	}
	parsedCredit, _ := ai.ParseReceiptOrText(creditMsg)
	if parsedCredit.Amount != 1500.0 || parsedCredit.SuggestedCategory != "Salary & Income" || parsedCredit.Vendor != "Rahul" || parsedCredit.ExternalRef != "436355667788" {
		t.Errorf("unexpected credit parse: %+v", parsedCredit)
	}

	// 4. ICICI debit format (contains "credited" for merchant) MUST NOT be ignored
	icici := "ICICI Bank Acct XX123 debited for Rs 199.00 on 29-Dec-26; NETFLIX credited. UPI:436312345678."
	if ignore, reason := ai.IsNonExpenseMessage(icici); ignore {
		t.Errorf("expected ICICI debit alert not to be ignored, got reason: %s", reason)
	}
	parsedICICI, _ := ai.ParseReceiptOrText(icici)
	if parsedICICI.Amount != 199.0 || parsedICICI.ExternalRef != "436312345678" || parsedICICI.Vendor != "Netflix" {
		t.Errorf("unexpected ICICI parse: %+v", parsedICICI)
	}

	// 5. SBI UPI SMS (debit verb without currency prefix)
	sbi := "Dear UPI user A/C X5678 debited by 245.50 on date 29Dec26 trf to ZOMATO Refno 436398765432"
	parsedSBI, _ := ai.ParseReceiptOrText(sbi)
	if parsedSBI.Amount != 245.50 || parsedSBI.Currency != "INR" || parsedSBI.ExternalRef != "436398765432" || parsedSBI.Vendor != "Zomato" {
		t.Errorf("unexpected SBI parse: %+v", parsedSBI)
	}

	// 6. HDFC UPI SMS with VPA
	hdfc := "Sent Rs.150.00 From HDFC Bank A/C *1234 To chaipoint@okaxis On 29/12/26 Ref 436311223344"
	parsedHDFC, _ := ai.ParseReceiptOrText(hdfc)
	if parsedHDFC.Amount != 150.0 || parsedHDFC.ExternalRef != "436311223344" || parsedHDFC.Vendor != "chaipoint" {
		t.Errorf("unexpected HDFC parse: %+v", parsedHDFC)
	}

	// 7. slice savings account UPI debit email
	sliceMail := "Hi SHUBH,\n\n₹1 debited from your slice account xx8261 via UPI.\n\nTransaction date 29-Dec-26\nTo        SHUBH SHUKLA\nRRN       477773481499\n\nBest,\nTeam slice"
	if ignore, reason := ai.IsNonExpenseMessage(sliceMail); ignore {
		t.Errorf("expected slice debit email not to be ignored, got: %s", reason)
	}
	parsedSlice, _ := ai.ParseReceiptOrText(sliceMail)
	if parsedSlice.Amount != 1.0 || parsedSlice.Currency != "INR" || parsedSlice.ExternalRef != "477773481499" || parsedSlice.Vendor != "SHUBH SHUKLA" || parsedSlice.PaymentMethod != "slice / UPI" {
		t.Errorf("unexpected slice email parse: %+v", parsedSlice)
	}

	// 8. GPay incoming credit notification ("paid you")
	gpayCredit := "Rahul Sharma paid you ₹250.00"
	parsedGpayCredit, _ := ai.ParseReceiptOrText(gpayCredit)
	if parsedGpayCredit.Amount != 250.0 || parsedGpayCredit.SuggestedCategory != "Salary & Income" || parsedGpayCredit.Vendor != "Rahul Sharma" {
		t.Errorf("unexpected GPay credit parse: %+v", parsedGpayCredit)
	}

	// 9. False-positive regression: promo/scholarship email with "dollars" + "scholarship" must NOT match Gmail bank filter or Ola Cabs
	promoMail := "Congratulations! Win a $3500 dollars scholarship paid by our partners. Click to unsubscribe."
	if IsBankTransactionEmail(promoMail) {
		t.Errorf("expected promo/scholarship email to be rejected by IsBankTransactionEmail")
	}
	parsedPromo, _ := ai.ParseReceiptOrText(promoMail)
	if parsedPromo.Vendor == "Ola Cabs" {
		t.Errorf("expected 'scholarship' NOT to falsely match Ola Cabs, got %+v", parsedPromo)
	}

	// 10. Real slice & HDFC bank emails MUST pass IsBankTransactionEmail
	if !IsBankTransactionEmail(sliceMail) {
		t.Errorf("expected slice debit email to pass IsBankTransactionEmail")
	}
	if !IsBankTransactionEmail(creditMsg) {
		t.Errorf("expected bank credit alert to pass IsBankTransactionEmail")
	}

	// 11. Exact user-reported slice ₹800 credit SMS with "Ref ID:"
	sliceCreditSMS := "Rs. 800 received in slice A/c xx8261 on 29-Dec-26 from SHAILESH KUMAR JAIN via UPI (Ref ID: 672974797569). Avl. Bal. Rs. 844.55 - slice"
	if !ai.IsCreditMessage(sliceCreditSMS) {
		t.Errorf("expected slice ₹800 SMS to be detected as credit")
	}
	parsedSliceCredit, _ := ai.ParseReceiptOrText(sliceCreditSMS)
	if parsedSliceCredit.Amount != 800.0 || parsedSliceCredit.SuggestedCategory != "Salary & Income" || parsedSliceCredit.Vendor != "SHAILESH KUMAR JAIN" || parsedSliceCredit.ExternalRef != "672974797569" || parsedSliceCredit.PaymentMethod != "slice / UPI" {
		t.Errorf("unexpected slice credit SMS parse: %+v", parsedSliceCredit)
	}
}

func TestCurrencyConversionAndSymbols(t *testing.T) {
	cs := NewCurrencyService(&config.Config{})
	// Set lastFetch to now so test runs offline deterministically against defaults
	cs.mu.Lock()
	cs.lastFetch = time.Now()
	cs.mu.Unlock()

	if SymbolFor("INR") != "₹" || SymbolFor("USD") != "$" || SymbolFor("EUR") != "€" {
		t.Fatalf("unexpected currency symbols")
	}

	inrAmt, rate, err := cs.Convert(10.0, "USD", "INR")
	if err != nil {
		t.Fatalf("convert failed: %v", err)
	}
	if inrAmt < 700 || rate < 70 {
		t.Fatalf("unexpected USD->INR conversion: amt=%.2f rate=%.2f", inrAmt, rate)
	}
}

func TestMetricsServicePercentiles(t *testing.T) {
	m := NewMetricsService()
	m.RecordRequest(200, 10*time.Millisecond)
	m.RecordRequest(200, 20*time.Millisecond)
	m.RecordRequest(500, 50*time.Millisecond)
	m.RecordRequest(429, 5*time.Millisecond)

	snap := m.Snapshot()
	if snap.TotalRequests != 4 || snap.ErrorRequests != 1 || snap.RateLimited != 1 {
		t.Fatalf("unexpected counters: %+v", snap)
	}
	if snap.P95LatencyMs < 20 {
		t.Fatalf("expected p95 >= 20ms, got %.2f", snap.P95LatencyMs)
	}
}

