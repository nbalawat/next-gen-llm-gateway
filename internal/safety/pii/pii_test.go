package pii

import (
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func TestEmailDetector(t *testing.T) {
	c := NewDefaultChain(Policy{CatEmail: ActionRedact})
	r, err := c.FilterText("ping me at alice@example.com please")
	if err != nil {
		t.Fatalf("filter: %v", err)
	}
	if len(r.Findings) != 1 {
		t.Fatalf("findings: %v", r.Findings)
	}
	if !strings.Contains(r.Redacted, "[REDACTED:email]") {
		t.Errorf("redacted: %q", r.Redacted)
	}
	if strings.Contains(r.Redacted, "alice@example.com") {
		t.Errorf("email leaked: %q", r.Redacted)
	}
}

func TestSSNDetector(t *testing.T) {
	c := NewDefaultChain(Policy{CatSSN: ActionRedact})
	r, _ := c.FilterText("SSN: 123-45-6789")
	if len(r.Findings) != 1 || r.Findings[0].Category != CatSSN {
		t.Fatalf("findings: %v", r.Findings)
	}
	if !strings.Contains(r.Redacted, "[REDACTED:ssn]") {
		t.Errorf("not redacted: %q", r.Redacted)
	}
}

func TestCreditCardDetector_LuhnRejectsFakes(t *testing.T) {
	c := NewDefaultChain(Policy{CatCreditCard: ActionRedact})
	// "1234 5678 9012 3456" fails Luhn — must NOT detect.
	r, _ := c.FilterText("card: 1234 5678 9012 3456")
	if len(r.Findings) != 0 {
		t.Errorf("non-Luhn shouldn't match: %v", r.Findings)
	}
	// A known Luhn-valid test number (NOT a real card; the canonical
	// Visa test number is widely published).
	r2, _ := c.FilterText("card: 4111 1111 1111 1111")
	if len(r2.Findings) != 1 {
		t.Errorf("Luhn-valid test card should match: %v", r2.Findings)
	}
}

func TestBlockActionReturnsError(t *testing.T) {
	c := NewDefaultChain(Policy{CatSSN: ActionBlock})
	_, err := c.FilterText("contains 123-45-6789 here")
	if err == nil {
		t.Fatal("expected blocking error")
	}
	if !strings.Contains(err.Error(), "ssn=1") {
		t.Errorf("error summary missing: %v", err)
	}
}

func TestAllowDoesNotRedact(t *testing.T) {
	c := NewDefaultChain(Policy{CatEmail: ActionAllow})
	r, _ := c.FilterText("write to bob@x.com please")
	if !strings.Contains(r.Redacted, "bob@x.com") {
		t.Errorf("allow should preserve: %q", r.Redacted)
	}
	if len(r.Findings) != 1 {
		t.Errorf("but still detected and recorded: %v", r.Findings)
	}
}

func TestAWSKeysAndJWTAndPrivateKey(t *testing.T) {
	c := NewDefaultChain(Policy{
		CatAWSKey:     ActionRedact,
		CatJWT:        ActionRedact,
		CatPrivateKey: ActionRedact,
	})
	// AWS keys are AKIA + 16 base32 chars; JWT is base64.base64.base64.
	s := "key=AKIAIOSFODNN7EXAMPLE token=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NSJ9.signature_part body=-----BEGIN RSA PRIVATE KEY-----"
	r, _ := c.FilterText(s)
	gotCats := map[Category]bool{}
	for _, f := range r.Findings {
		gotCats[f.Category] = true
	}
	for _, want := range []Category{CatAWSKey, CatJWT, CatPrivateKey} {
		if !gotCats[want] {
			t.Errorf("missing %q in %v", want, gotCats)
		}
	}
}

func TestFilterIR_WalksTextBlocksAndRedacts(t *testing.T) {
	c := NewDefaultChain(Policy{CatEmail: ActionRedact, CatSSN: ActionRedact})
	req := &ir.Request{
		Model: "x",
		Messages: ir.Messages{{
			Role: ir.RoleUser,
			Content: ir.Content{
				&ir.TextBlock{Text: "I'm at a@b.com and SSN 123-45-6789"},
				&ir.ImageBlock{Source: ir.ImageSource{Type: "url", URL: "https://x/y.png"}},
			},
		}},
	}
	_, err := c.FilterIR(req)
	if err != nil {
		t.Fatalf("filter: %v", err)
	}
	tb := req.Messages[0].Content[0].(*ir.TextBlock)
	if strings.Contains(tb.Text, "a@b.com") || strings.Contains(tb.Text, "123-45-6789") {
		t.Errorf("PII not redacted in IR: %q", tb.Text)
	}
	if !strings.Contains(tb.Text, "[REDACTED:email]") || !strings.Contains(tb.Text, "[REDACTED:ssn]") {
		t.Errorf("missing redaction markers: %q", tb.Text)
	}
}

func TestPhoneAndIPDetectors(t *testing.T) {
	c := NewDefaultChain(Policy{CatPhoneUS: ActionRedact, CatIPv4: ActionRedact})
	r, _ := c.FilterText("call (415) 555-0123 or ping 192.168.1.1")
	if !strings.Contains(r.Redacted, "[REDACTED:phone_us]") {
		t.Errorf("phone not redacted: %q", r.Redacted)
	}
	if !strings.Contains(r.Redacted, "[REDACTED:ipv4]") {
		t.Errorf("ip not redacted: %q", r.Redacted)
	}
}

func TestEmptyAndNoMatchPassthrough(t *testing.T) {
	c := NewDefaultChain(Policy{CatSSN: ActionBlock})
	r, err := c.FilterText("")
	if err != nil || r.Redacted != "" {
		t.Errorf("empty: %v %q", err, r.Redacted)
	}
	r2, err := c.FilterText("nothing to see here")
	if err != nil || r2.Redacted != "nothing to see here" || len(r2.Findings) != 0 {
		t.Errorf("clean input mangled: %+v err=%v", r2, err)
	}
}
