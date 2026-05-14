package compliance

import (
	"strings"
	"testing"
)

func TestBanner_USOnly(t *testing.T) {
	out := Banner(Posture{
		USOnly:         true,
		AllowedRegions: []string{"us-east-1", "us-east-2"},
		AuditMode:      "hash-chained, append-only, SHA-256",
		SOC2:           true,
		HIPAA:          true,
	})
	for _, want := range []string{
		"US-only",
		"us-east-1",
		"SOC 2",
		"HIPAA",
		"hash-chained",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("banner missing %q:\n%s", want, out)
		}
	}
}

func TestBanner_Unrestricted(t *testing.T) {
	out := Banner(Posture{})
	if !strings.Contains(out, "unrestricted") {
		t.Errorf("banner: %s", out)
	}
}

func TestBanner_AlwaysIncludesFIPSLine(t *testing.T) {
	out := Banner(Posture{})
	if !strings.Contains(out, "FIPS:") {
		t.Errorf("banner missing FIPS line:\n%s", out)
	}
}
