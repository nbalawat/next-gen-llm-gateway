// Package pii implements a pluggable PII / sensitive-data detection
// and redaction chain. Default detectors are regex-based and run
// entirely in-process; pluggable Detector implementations may call out
// to external services (Microsoft Presidio over HTTP, custom NER
// models, etc) without changing this package.
package pii

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

// Category names the kind of finding. Adding a category here is
// non-breaking; tenants opt in to categories via Policy.
type Category string

const (
	CatEmail        Category = "email"
	CatSSN          Category = "ssn"
	CatCreditCard   Category = "credit_card"
	CatPhoneUS      Category = "phone_us"
	CatIPv4         Category = "ipv4"
	CatIPv6         Category = "ipv6"
	CatAWSKey       Category = "aws_access_key"
	CatAWSSecret    Category = "aws_secret_key"
	CatJWT          Category = "jwt"
	CatPrivateKey   Category = "private_key"
)

// Finding is one instance of detected PII in a string.
type Finding struct {
	Category Category
	Start    int    // byte offset, inclusive
	End      int    // byte offset, exclusive
	Match    string // the matched substring
}

// Detector finds Findings inside text.
type Detector interface {
	Name() string
	Detect(text string) []Finding
}

// Action determines what the filter chain does with each finding.
type Action string

const (
	// ActionRedact replaces the match with a category marker.
	ActionRedact Action = "redact"
	// ActionBlock rejects the entire request (filter returns an error).
	ActionBlock Action = "block"
	// ActionAllow lets the value pass through (still recorded).
	ActionAllow Action = "allow"
)

// Policy maps a Category to an Action. Categories not present default
// to ActionAllow.
type Policy map[Category]Action

// Result is the output of running the filter chain over a piece of
// text or an IR Content slice.
type Result struct {
	// Findings are all detections, regardless of action.
	Findings []Finding
	// Blocked is non-empty when at least one finding's action was Block.
	Blocked []Finding
	// Redacted is the input string with each ActionRedact finding
	// replaced by a marker like "[REDACTED:email]".
	Redacted string
}

// Chain runs a set of Detectors and applies a Policy.
type Chain struct {
	Detectors []Detector
	Policy    Policy
}

// NewDefaultChain returns a Chain with all built-in detectors loaded.
// Tenants can layer additional detectors via Add.
func NewDefaultChain(policy Policy) *Chain {
	return &Chain{
		Detectors: []Detector{
			NewRegexDetector(CatEmail, emailRE),
			NewRegexDetector(CatSSN, ssnRE),
			&creditCardDetector{},
			NewRegexDetector(CatPhoneUS, phoneUSRE),
			NewRegexDetector(CatIPv4, ipv4RE),
			NewRegexDetector(CatIPv6, ipv6RE),
			NewRegexDetector(CatAWSKey, awsKeyRE),
			NewRegexDetector(CatAWSSecret, awsSecretRE),
			NewRegexDetector(CatJWT, jwtRE),
			NewRegexDetector(CatPrivateKey, privateKeyRE),
		},
		Policy: policy,
	}
}

// Add appends a custom detector to the chain.
func (c *Chain) Add(d Detector) { c.Detectors = append(c.Detectors, d) }

// FilterText runs every detector over s and applies the chain Policy.
// Returns Result and a non-nil error iff any finding triggered Block.
func (c *Chain) FilterText(s string) (Result, error) {
	if len(c.Detectors) == 0 || s == "" {
		return Result{Redacted: s}, nil
	}
	var all []Finding
	for _, d := range c.Detectors {
		all = append(all, d.Detect(s)...)
	}
	all = dedupe(all)
	sort.Slice(all, func(i, j int) bool {
		if all[i].Start != all[j].Start {
			return all[i].Start < all[j].Start
		}
		return all[i].End > all[j].End // longer wins
	})
	res := Result{Findings: all}
	// Build redacted output in one pass.
	var b strings.Builder
	cursor := 0
	for _, f := range all {
		action := c.actionFor(f.Category)
		if action == ActionBlock {
			res.Blocked = append(res.Blocked, f)
		}
		if f.Start < cursor {
			// Overlapping finding; skip to honor first-wins-by-length sort.
			continue
		}
		b.WriteString(s[cursor:f.Start])
		switch action {
		case ActionRedact, ActionBlock:
			b.WriteString("[REDACTED:")
			b.WriteString(string(f.Category))
			b.WriteString("]")
		default:
			b.WriteString(s[f.Start:f.End])
		}
		cursor = f.End
	}
	b.WriteString(s[cursor:])
	res.Redacted = b.String()
	if len(res.Blocked) > 0 {
		return res, fmt.Errorf("pii: %d blocking finding(s): %s", len(res.Blocked), summarize(res.Blocked))
	}
	return res, nil
}

// FilterIR walks every text/document block in the IR Request, applies
// FilterText, and rewrites blocks in place with redacted text. Returns
// the aggregate Result. Tool input maps are NOT walked here — that is
// a separate concern (the schema author decides what data is in args).
func (c *Chain) FilterIR(req *ir.Request) (Result, error) {
	if req == nil {
		return Result{}, nil
	}
	agg := Result{}
	var blocked []Finding

	rewrite := func(content ir.Content) error {
		for _, b := range content {
			switch v := b.(type) {
			case *ir.TextBlock:
				r, err := c.FilterText(v.Text)
				agg.Findings = append(agg.Findings, r.Findings...)
				agg.Blocked = append(agg.Blocked, r.Blocked...)
				v.Text = r.Redacted
				if err != nil {
					blocked = append(blocked, r.Blocked...)
				}
			case *ir.DocumentBlock:
				if v.Source.Text == "" {
					continue
				}
				r, err := c.FilterText(v.Source.Text)
				agg.Findings = append(agg.Findings, r.Findings...)
				agg.Blocked = append(agg.Blocked, r.Blocked...)
				v.Source.Text = r.Redacted
				if err != nil {
					blocked = append(blocked, r.Blocked...)
				}
			}
		}
		return nil
	}
	_ = rewrite(req.System)
	for i := range req.Messages {
		_ = rewrite(req.Messages[i].Content)
	}
	agg.Redacted = "(walked)"
	if len(blocked) > 0 {
		return agg, fmt.Errorf("pii: %d blocking finding(s): %s", len(blocked), summarize(blocked))
	}
	return agg, nil
}

func (c *Chain) actionFor(cat Category) Action {
	if a, ok := c.Policy[cat]; ok {
		return a
	}
	return ActionAllow
}

func summarize(fs []Finding) string {
	counts := map[Category]int{}
	for _, f := range fs {
		counts[f.Category]++
	}
	var parts []string
	for c, n := range counts {
		parts = append(parts, fmt.Sprintf("%s=%d", c, n))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

func dedupe(fs []Finding) []Finding {
	seen := make(map[string]struct{}, len(fs))
	out := make([]Finding, 0, len(fs))
	for _, f := range fs {
		key := fmt.Sprintf("%s|%d|%d", f.Category, f.Start, f.End)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, f)
	}
	return out
}

// regexDetector is a generic Detector backed by a compiled RE2.
type regexDetector struct {
	cat Category
	re  *regexp.Regexp
}

func NewRegexDetector(cat Category, re *regexp.Regexp) Detector {
	return &regexDetector{cat: cat, re: re}
}

func (r *regexDetector) Name() string { return string(r.cat) }

func (r *regexDetector) Detect(text string) []Finding {
	var out []Finding
	for _, m := range r.re.FindAllStringIndex(text, -1) {
		out = append(out, Finding{
			Category: r.cat,
			Start:    m[0],
			End:      m[1],
			Match:    text[m[0]:m[1]],
		})
	}
	return out
}

// creditCardDetector finds plausible credit-card-shaped digit groups
// and confirms them with a Luhn check. Without Luhn, the false-positive
// rate is too high (e.g. "1234 5678 9012 3456" in tutorials).
type creditCardDetector struct{}

func (creditCardDetector) Name() string { return string(CatCreditCard) }

func (creditCardDetector) Detect(text string) []Finding {
	var out []Finding
	for _, m := range creditCardRE.FindAllStringIndex(text, -1) {
		s := text[m[0]:m[1]]
		digits := stripNonDigits(s)
		if len(digits) < 13 || len(digits) > 19 {
			continue
		}
		if !luhn(digits) {
			continue
		}
		out = append(out, Finding{
			Category: CatCreditCard,
			Start:    m[0],
			End:      m[1],
			Match:    s,
		})
	}
	return out
}

func luhn(digits string) bool {
	sum := 0
	alt := false
	for i := len(digits) - 1; i >= 0; i-- {
		n, err := strconv.Atoi(digits[i : i+1])
		if err != nil {
			return false
		}
		if alt {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		alt = !alt
	}
	return sum%10 == 0
}

func stripNonDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Compiled patterns. RE2-compatible (no backrefs).
var (
	emailRE       = regexp.MustCompile(`(?i)\b[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}\b`)
	ssnRE         = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	creditCardRE  = regexp.MustCompile(`\b(?:\d[ -]?){13,19}\b`)
	phoneUSRE     = regexp.MustCompile(`\b(?:\+?1[\s\-.]?)?(?:\(?\d{3}\)?[\s\-.]?)\d{3}[\s\-.]?\d{4}\b`)
	ipv4RE        = regexp.MustCompile(`\b(?:(?:25[0-5]|2[0-4]\d|[01]?\d\d?)\.){3}(?:25[0-5]|2[0-4]\d|[01]?\d\d?)\b`)
	ipv6RE        = regexp.MustCompile(`\b(?:[0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}\b`)
	awsKeyRE      = regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)
	awsSecretRE   = regexp.MustCompile(`\b[A-Za-z0-9/+=]{40}\b`)
	jwtRE         = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]+\.eyJ[A-Za-z0-9_\-]+\.[A-Za-z0-9_\-]+\b`)
	privateKeyRE  = regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP )?PRIVATE KEY-----`)
)
