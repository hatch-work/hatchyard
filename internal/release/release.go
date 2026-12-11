// Package release checks that a Hatchyard release's SHA256SUMS was signed
// by this repository's release workflow for that release's tag, offline:
// the Sigstore bundle published with it (SHA256SUMS.sigstore.json) is
// verified against Sigstore's public-good trusted root, embedded in the
// binary (trusted_root.json; refresh it with go generate before each
// release).
package release

//go:generate go run gen_trusted_root.go

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"regexp"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

const (
	// SumsFile is a release's checksum list.
	SumsFile = "SHA256SUMS"
	// BundleFile is the Sigstore bundle that signs SumsFile.
	BundleFile = "SHA256SUMS.sigstore.json"
	// Issuer is the OIDC issuer of the release workflow's certificate.
	Issuer = "https://token.actions.githubusercontent.com"
	// workflowIdentity is the certificate identity of the release
	// workflow, without the tag: release.yml in this repository.
	workflowIdentity = "https://github.com/hatch-work/hatchyard/.github/workflows/release.yml@refs/tags/"
)

//go:embed trusted_root.json
var trustedRootJSON []byte

var tagRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// Identity is the certificate identity a release's signature must carry:
// the release workflow run for the tag version.
func Identity(version string) string { return workflowIdentity + version }

// VerifySums checks that bundleJSON is a valid Sigstore signature over
// sums, made by the release workflow of this repository for the tag
// version, with a certificate from Sigstore's public-good CA, logged in
// its transparency log. It needs no network.
func VerifySums(sums, bundleJSON []byte, version string) error {
	if !tagRe.MatchString(version) {
		return errors.New("the version is not a release name")
	}
	tr, err := root.NewTrustedRootFromJSON(trustedRootJSON)
	if err != nil {
		return fmt.Errorf("the trusted root built into hatchyard does not load: %v", err)
	}
	var b bundle.Bundle
	if err := b.UnmarshalJSON(bundleJSON); err != nil {
		return fmt.Errorf("the signature bundle is not valid: %v", err)
	}
	v, err := verify.NewVerifier(tr, verify.WithSignedCertificateTimestamps(1), verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	if err != nil {
		return err
	}
	id, err := verify.NewShortCertificateIdentity(Issuer, "", Identity(version), "")
	if err != nil {
		return err
	}
	if _, err := v.Verify(&b, verify.NewPolicy(verify.WithArtifact(bytes.NewReader(sums)), verify.WithCertificateIdentity(id))); err != nil {
		return err
	}
	return nil
}
