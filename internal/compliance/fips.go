//go:build !fips

package compliance

// FIPSMode is true when the binary was built with the `fips` build tag.
// In that mode the crypto/tls path is linked to a FIPS 140-2/3
// validated module (Go's GOEXPERIMENT=opensslcrypto, BoringCrypto Go,
// or Microsoft Go's fips mode — depending on which toolchain produced
// the binary).
//
// This file is the no-FIPS variant; see fips_enabled.go for the
// counterpart compiled when -tags=fips is set.
const FIPSMode = false

// FIPSBanner is a short human-readable string the binary's startup
// banner can include in logs for auditors who want to see, in one line,
// whether the running gateway is the FIPS-mode build.
const FIPSBanner = "FIPS: disabled (build with -tags=fips for FIPS-validated crypto)"
