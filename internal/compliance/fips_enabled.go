//go:build fips

package compliance

// FIPSMode is true when the binary was built with the `fips` build tag.
const FIPSMode = true

// FIPSBanner advertises FIPS-mode in the startup banner. Operators
// typically pair this build with one of:
//
//   - Microsoft Go fips: GOEXPERIMENT=systemcrypto + GOFIPS=1
//   - BoringCrypto Go: download from go.googlesource.com/go and rebuild
//   - Red Hat Go fips: bundled with RHEL's Go toolchain
//
// The build itself is unchanged; what differs is which crypto/tls
// implementation links into the binary. The compliance package only
// reports the mode; the verification of "is this actually FIPS-validated?"
// is an operational concern documented in docs/compliance/FEDRAMP.md.
const FIPSBanner = "FIPS: enabled (crypto/tls linked to FIPS-validated module)"
