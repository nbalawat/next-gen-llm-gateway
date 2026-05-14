package compliance

import (
	"fmt"
	"strings"
)

// Banner returns a multi-line startup banner that summarizes the
// gateway's compliance posture for audit logs.
//
// Example:
//
//	gateway compliance posture
//	  build: FIPS: disabled (build with -tags=fips for FIPS-validated crypto)
//	  data residency: US-only (us-east-1, us-east-2, us-west-1, us-west-2, us-central-1)
//	  audit: hash-chained, append-only, SHA-256
func Banner(p Posture) string {
	var b strings.Builder
	b.WriteString("gateway compliance posture\n")
	b.WriteString("  build: ")
	b.WriteString(FIPSBanner)
	b.WriteString("\n")
	if p.USOnly {
		b.WriteString("  data residency: US-only ")
		fmt.Fprintf(&b, "(%s)\n", strings.Join(p.AllowedRegions, ", "))
	} else if len(p.AllowedRegions) > 0 {
		b.WriteString("  data residency: limited to ")
		fmt.Fprintf(&b, "%s\n", strings.Join(p.AllowedRegions, ", "))
	} else {
		b.WriteString("  data residency: unrestricted (no region filter)\n")
	}
	if p.AuditMode != "" {
		fmt.Fprintf(&b, "  audit: %s\n", p.AuditMode)
	}
	if p.SOC2 {
		b.WriteString("  controls: SOC 2 Type II controls in effect (see docs/compliance/SOC2.md)\n")
	}
	if p.HIPAA {
		b.WriteString("  controls: HIPAA controls in effect (see docs/compliance/HIPAA.md)\n")
	}
	if p.FedRAMP {
		b.WriteString("  controls: FedRAMP Moderate controls in effect (see docs/compliance/FEDRAMP.md)\n")
	}
	return b.String()
}

// Posture captures the gateway's declared compliance configuration.
type Posture struct {
	USOnly         bool
	AllowedRegions []string
	AuditMode      string // "hash-chained, append-only, SHA-256" by default
	SOC2           bool
	HIPAA          bool
	FedRAMP        bool
}
