// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package main

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	. "github.com/onsi/gomega"

	"github.com/controlplaneio-fluxcd/flux-operator/internal/builder"
)

func TestDistroMirror_FlagValidation(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		expectError string
	}{
		{
			name:        "missing destination arg",
			args:        []string{"distro", "mirror"},
			expectError: "accepts 1 arg",
		},
		{
			name:        "unknown variant",
			args:        []string{"distro", "mirror", "localhost:5050", "--variant", "bogus"},
			expectError: "unsupported variant",
		},
		{
			name:        "unknown enterprise registry",
			args:        []string{"distro", "mirror", "localhost:5050", "--enterprise-registry", "dockerhub"},
			expectError: "unsupported enterprise registry",
		},
		{
			name:        "pull-token and pull-token-stdin are mutually exclusive",
			args:        []string{"distro", "mirror", "localhost:5050", "--pull-token", "abc", "--pull-token-stdin"},
			expectError: "mutually exclusive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			_, err := executeCommand(tt.args)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tt.expectError))
		})
	}
}

func TestDistroMirror_VariantRegistryMap(t *testing.T) {
	g := NewWithT(t)

	variants := []string{
		builder.UpstreamAlpine,
		builder.EnterpriseAlpine,
		builder.EnterpriseDistroless,
		builder.EnterpriseDistrolessFIPS,
	}

	// The command defaults to cpar and allows opting back into ghcr.
	g.Expect(distroMirrorCmd.Flags().Lookup("enterprise-registry").DefValue).To(Equal("cpar"))

	// cpar is the default enterprise registry.
	cpar, err := resolveDistroMirrorVariantRegistry(distroMirrorEnterpriseRegistryCPAR)
	g.Expect(err).ToNot(HaveOccurred())

	// Every advertised variant must have a source registry mapping.
	for _, v := range variants {
		_, ok := cpar[v]
		g.Expect(ok).To(BeTrue(), "variant %q has no source registry mapping", v)
	}

	// The upstream variant is unaffected by the enterprise registry choice.
	g.Expect(cpar[builder.UpstreamAlpine]).To(Equal("ghcr.io/fluxcd"))
	g.Expect(cpar[builder.EnterpriseAlpine]).To(Equal("cpar.dev/fluxcd/alpine"))
	g.Expect(cpar[builder.EnterpriseDistroless]).To(Equal("cpar.dev/fluxcd/distroless"))
	g.Expect(cpar[builder.EnterpriseDistrolessFIPS]).To(Equal("cpar.dev/fluxcd/distroless-fips"))

	// ghcr can be opted back into for the enterprise variants.
	ghcr, err := resolveDistroMirrorVariantRegistry(distroMirrorEnterpriseRegistryGHCR)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ghcr[builder.UpstreamAlpine]).To(Equal("ghcr.io/fluxcd"))
	g.Expect(ghcr[builder.EnterpriseAlpine]).To(Equal("ghcr.io/controlplaneio-fluxcd/alpine"))
	g.Expect(ghcr[builder.EnterpriseDistroless]).To(Equal("ghcr.io/controlplaneio-fluxcd/distroless"))
	g.Expect(ghcr[builder.EnterpriseDistrolessFIPS]).To(Equal("ghcr.io/controlplaneio-fluxcd/distroless-fips"))

	// Unknown enterprise registries are rejected.
	_, err = resolveDistroMirrorVariantRegistry("dockerhub")
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("unsupported enterprise registry"))
}

func TestDistroMirror_ResolveComponents(t *testing.T) {
	tests := []struct {
		name        string
		input       []string
		version     string
		expect      []string
		expectError string
	}{
		{
			name:    "default for 2.6.x has no source-watcher",
			version: "v2.6.4",
			expect: []string{
				"source-controller",
				"kustomize-controller",
				"helm-controller",
				"notification-controller",
				"image-reflector-controller",
				"image-automation-controller",
			},
		},
		{
			name:    "default for 2.7.x includes source-watcher",
			version: "v2.7.0",
			expect: []string{
				"source-controller",
				"kustomize-controller",
				"helm-controller",
				"notification-controller",
				"image-reflector-controller",
				"image-automation-controller",
				"source-watcher",
			},
		},
		{
			name:    "explicit subset is preserved",
			input:   []string{"source-controller", "helm-controller"},
			version: "v2.8.5",
			expect:  []string{"source-controller", "helm-controller"},
		},
		{
			name:        "invalid component is rejected",
			input:       []string{"bogus-controller"},
			version:     "v2.8.5",
			expectError: "invalid component",
		},
		{
			name:        "source-watcher rejected on 2.6.x",
			input:       []string{"source-watcher"},
			version:     "v2.6.4",
			expectError: "source-watcher is only supported",
		},
		{
			name:        "invalid version is rejected",
			input:       nil,
			version:     "not-a-version",
			expectError: "failed to parse version",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			out, err := resolveMirrorComponents(tt.input, tt.version)
			if tt.expectError != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tt.expectError))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(out).To(Equal(tt.expect))
		})
	}
}

func TestDistroMirror_BuildJobs(t *testing.T) {
	g := NewWithT(t)

	images := []builder.ComponentImage{
		{
			Name:       "source-controller",
			Repository: "ghcr.io/fluxcd/source-controller",
			Tag:        "v1.6.2",
			Digest:     "sha256:aaaa",
		},
		{
			Name:       "kustomize-controller",
			Repository: "ghcr.io/fluxcd/kustomize-controller",
			Tag:        "v1.6.1",
			Digest:     "sha256:bbbb",
		},
	}

	// Save and override VERSION so the operator/chart job tags are deterministic.
	origVersion := VERSION
	VERSION = "0.46.0"
	defer func() { VERSION = origVersion }()

	jobs := buildMirrorJobs(images, "registry.example.com/flux", true, true, true, true)
	g.Expect(jobs).To(HaveLen(6)) // 2 controllers + operator + cli + operator chart + instance chart

	// Controllers
	g.Expect(jobs[0].srcRepo).To(Equal("ghcr.io/fluxcd/source-controller"))
	g.Expect(jobs[0].dstRepo).To(Equal("registry.example.com/flux/source-controller"))
	g.Expect(jobs[0].tag).To(Equal("v1.6.2"))
	g.Expect(jobs[0].digest).To(Equal("sha256:aaaa"))
	g.Expect(jobs[0].src()).To(Equal("ghcr.io/fluxcd/source-controller:v1.6.2"))
	g.Expect(jobs[0].dst()).To(Equal("registry.example.com/flux/source-controller:v1.6.2"))

	g.Expect(jobs[1].src()).To(Equal("ghcr.io/fluxcd/kustomize-controller:v1.6.1"))
	g.Expect(jobs[1].dst()).To(Equal("registry.example.com/flux/kustomize-controller:v1.6.1"))

	// Operator
	g.Expect(jobs[2].src()).To(Equal("ghcr.io/controlplaneio-fluxcd/flux-operator:v0.46.0"))
	g.Expect(jobs[2].dst()).To(Equal("registry.example.com/flux/flux-operator:v0.46.0"))
	g.Expect(jobs[2].digest).To(BeEmpty())

	// Operator CLI (same "v"-prefixed tag as the operator image)
	g.Expect(jobs[3].src()).To(Equal("ghcr.io/controlplaneio-fluxcd/flux-operator-cli:v0.46.0"))
	g.Expect(jobs[3].dst()).To(Equal("registry.example.com/flux/flux-operator-cli:v0.46.0"))
	g.Expect(jobs[3].tag).To(Equal("v0.46.0"))
	g.Expect(jobs[3].digest).To(BeEmpty())

	// Operator chart (published without the "v" prefix)
	g.Expect(jobs[4].src()).To(Equal("ghcr.io/controlplaneio-fluxcd/charts/flux-operator:0.46.0"))
	g.Expect(jobs[4].dst()).To(Equal("registry.example.com/flux/charts/flux-operator:0.46.0"))
	g.Expect(jobs[4].tag).To(Equal("0.46.0"))
	g.Expect(jobs[4].digest).To(BeEmpty())

	// Instance chart (same version as the operator chart)
	g.Expect(jobs[5].src()).To(Equal("ghcr.io/controlplaneio-fluxcd/charts/flux-instance:0.46.0"))
	g.Expect(jobs[5].dst()).To(Equal("registry.example.com/flux/charts/flux-instance:0.46.0"))
	g.Expect(jobs[5].tag).To(Equal("0.46.0"))
	g.Expect(jobs[5].digest).To(BeEmpty())

	// Without charts
	jobs = buildMirrorJobs(images, "registry.example.com/flux", true, true, false, false)
	g.Expect(jobs).To(HaveLen(4)) // 2 controllers + operator + cli
	for _, j := range jobs {
		g.Expect(j.dst()).ToNot(ContainSubstring("/charts/"))
	}

	// Without operator images (charts only)
	jobs = buildMirrorJobs(images, "registry.example.com/flux", false, false, true, true)
	g.Expect(jobs).To(HaveLen(4)) // 2 controllers + 2 charts
	for _, j := range jobs {
		g.Expect(j.dst()).ToNot(Equal("registry.example.com/flux/flux-operator:v0.46.0"))
		g.Expect(j.dst()).ToNot(Equal("registry.example.com/flux/flux-operator-cli:v0.46.0"))
	}
	g.Expect(jobs[2].dst()).To(Equal("registry.example.com/flux/charts/flux-operator:0.46.0"))
	g.Expect(jobs[3].dst()).To(Equal("registry.example.com/flux/charts/flux-instance:0.46.0"))

	// CLI image only
	jobs = buildMirrorJobs(images, "registry.example.com/flux", false, true, false, false)
	g.Expect(jobs).To(HaveLen(3)) // 2 controllers + cli
	g.Expect(jobs[2].dst()).To(Equal("registry.example.com/flux/flux-operator-cli:v0.46.0"))

	// Instance chart only
	jobs = buildMirrorJobs(images, "registry.example.com/flux", false, false, false, true)
	g.Expect(jobs).To(HaveLen(3)) // 2 controllers + instance chart
	g.Expect(jobs[2].dst()).To(Equal("registry.example.com/flux/charts/flux-instance:0.46.0"))

	// Controllers only
	jobs = buildMirrorJobs(images, "registry.example.com/flux", false, false, false, false)
	g.Expect(jobs).To(HaveLen(2)) // 2 controllers, no operator images, no charts
}

func TestDistroMirror_BuildJobsHandlesNestedSourceRegistry(t *testing.T) {
	g := NewWithT(t)

	// Enterprise variants live under <registry-prefix>/<variant>/<component>
	// (e.g. cpar.dev/fluxcd/distroless/source-controller). path.Base() must
	// extract just the component name.
	images := []builder.ComponentImage{
		{
			Name:       "source-controller",
			Repository: "ghcr.io/controlplaneio-fluxcd/distroless/source-controller",
			Tag:        "v1.6.2",
			Digest:     "sha256:cccc",
		},
	}

	origVersion := VERSION
	VERSION = "0.46.0"
	defer func() { VERSION = origVersion }()

	jobs := buildMirrorJobs(images, "registry.example.com/flux", true, false, false, false)
	g.Expect(jobs).To(HaveLen(2)) // 1 controller + operator
	g.Expect(jobs[0].dst()).To(Equal("registry.example.com/flux/source-controller:v1.6.2"))
}

func TestDistroMirror_OperatorTagStripsVPrefix(t *testing.T) {
	g := NewWithT(t)

	origVersion := VERSION
	defer func() { VERSION = origVersion }()

	// Both with and without "v" prefix should produce the same tag.
	for _, v := range []string{"0.46.0", "v0.46.0"} {
		VERSION = v
		jobs := buildMirrorJobs(nil, "r.example.com", true, true, false, false)
		g.Expect(jobs).To(HaveLen(2)) // operator + cli
		g.Expect(jobs[0].src()).To(Equal("ghcr.io/controlplaneio-fluxcd/flux-operator:v0.46.0"))
		g.Expect(jobs[0].dst()).To(Equal("r.example.com/flux-operator:v0.46.0"))
		g.Expect(jobs[1].src()).To(Equal("ghcr.io/controlplaneio-fluxcd/flux-operator-cli:v0.46.0"))
		g.Expect(jobs[1].dst()).To(Equal("r.example.com/flux-operator-cli:v0.46.0"))
	}
}

func TestDistroMirror_DryRunSkipsRegistry(t *testing.T) {
	g := NewWithT(t)

	job := mirrorJob{
		srcRepo: "ghcr.io/fluxcd/source-controller",
		dstRepo: "registry.example.com/flux/source-controller",
		tag:     "v1.6.2",
	}
	res, err := runMirrorJob(job, false, true, nil)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(res.action).To(Equal(mirrorDryRun))
	g.Expect(res.src).To(Equal(job.src()))
	g.Expect(res.dst).To(Equal(job.dst()))
}

func TestDistroMirror_IsNotFound(t *testing.T) {
	g := NewWithT(t)

	g.Expect(isNotFound(nil)).To(BeFalse())
	g.Expect(isNotFound(errors.New("boom"))).To(BeFalse())

	g.Expect(isNotFound(&transport.Error{StatusCode: 404})).To(BeTrue())
	g.Expect(isNotFound(&transport.Error{StatusCode: 500})).To(BeFalse())

	// Wrapped error is also recognized.
	g.Expect(isNotFound(errors.Join(errors.New("ctx"), &transport.Error{StatusCode: 404}))).To(BeTrue())
}

func TestDistroMirror_BuildKeychain(t *testing.T) {
	g := NewWithT(t)

	// No token → DefaultKeychain.
	g.Expect(buildMirrorKeychain("ghcr.io", "")).To(Equal(authn.DefaultKeychain))

	// With token → multi-keychain that resolves the source registry to the
	// static authenticator and other registries to anonymous (chained with
	// DefaultKeychain).
	kc := buildMirrorKeychain("ghcr.io", "secret")
	g.Expect(kc).ToNot(BeNil())

	srcRef, err := name.NewRepository("ghcr.io/fluxcd/source-controller")
	g.Expect(err).ToNot(HaveOccurred())
	auth, err := kc.Resolve(srcRef)
	g.Expect(err).ToNot(HaveOccurred())
	cfg, err := auth.Authorization()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(cfg.Username).To(Equal("flux"))
	g.Expect(cfg.Password).To(Equal("secret"))

	// A non-source registry resolves to anonymous (or whatever DefaultKeychain returns for it).
	otherRef, err := name.NewRepository("other.example.com/foo/bar")
	g.Expect(err).ToNot(HaveOccurred())
	otherAuth, err := kc.Resolve(otherRef)
	g.Expect(err).ToNot(HaveOccurred())
	otherCfg, err := otherAuth.Authorization()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(otherCfg.Password).ToNot(Equal("secret"))
}

func TestDistroMirror_RunJobCopiesDigestPinnedSource(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	job := mirrorJob{
		srcRepo: "ghcr.io/fluxcd/source-controller",
		dstRepo: "registry.example.com/flux/source-controller",
		tag:     "v1.6.2",
		digest:  digest,
	}

	originalHead := mirrorHead
	originalDigest := mirrorDigest
	originalCopy := mirrorCopy
	defer func() {
		mirrorHead = originalHead
		mirrorDigest = originalDigest
		mirrorCopy = originalCopy
	}()

	tests := []struct {
		name       string
		descriptor *v1.Descriptor
		headErr    error
		action     mirrorAction
	}{
		{
			name:    "first copy",
			headErr: &transport.Error{StatusCode: 404},
			action:  mirrorCopied,
		},
		{
			name: "mutable overwrite",
			descriptor: &v1.Descriptor{Digest: v1.Hash{
				Algorithm: "sha256",
				Hex:       "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			}},
			action: mirrorOverwritten,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			mirrorHead = func(string, ...crane.Option) (*v1.Descriptor, error) {
				return tt.descriptor, tt.headErr
			}
			mirrorDigest = func(string, ...crane.Option) (string, error) {
				return "", errors.New("pre-resolved digest must be reused")
			}
			var copiedSrc, copiedDst string
			mirrorCopy = func(src, dst string, _ ...crane.Option) error {
				copiedSrc, copiedDst = src, dst
				return nil
			}

			result, err := runMirrorJob(job, false, false, nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.action).To(Equal(tt.action))
			g.Expect(copiedSrc).To(Equal(job.srcByDigest()))
			g.Expect(copiedDst).To(Equal(job.dst()))
		})
	}
}

func TestDistroMirror_CertIdentityOwner(t *testing.T) {
	g := NewWithT(t)

	g.Expect(mirrorCertIdentityOwner("ghcr.io/fluxcd/source-controller")).To(Equal("fluxcd"))

	// Enterprise images are signed by the controlplaneio organization on both registries.
	g.Expect(mirrorCertIdentityOwner("ghcr.io/controlplaneio-fluxcd/alpine/source-controller")).To(Equal("controlplaneio"))
	g.Expect(mirrorCertIdentityOwner("ghcr.io/controlplaneio-fluxcd/distroless/source-controller")).To(Equal("controlplaneio"))
	g.Expect(mirrorCertIdentityOwner("ghcr.io/controlplaneio-fluxcd/distroless-fips/source-controller")).To(Equal("controlplaneio"))
	g.Expect(mirrorCertIdentityOwner("cpar.dev/fluxcd/distroless/source-controller")).To(Equal("controlplaneio"))

	// Operator images are not enterprise variants and keep their signing identity.
	g.Expect(mirrorCertIdentityOwner("ghcr.io/controlplaneio-fluxcd/flux-operator")).To(Equal("controlplaneio-fluxcd"))
}

func TestDistroMirror_VerifyJobsPinsEverySource(t *testing.T) {
	g := NewWithT(t)
	const (
		digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	jobs := []mirrorJob{
		{srcRepo: "ghcr.io/fluxcd/source-controller", tag: "v1", digest: digestA},
		{srcRepo: "ghcr.io/controlplaneio-fluxcd/flux-operator", tag: "v1"},
	}

	originalDigest := mirrorDigest
	originalVerify := verifyMirrorArtifact
	defer func() {
		mirrorDigest = originalDigest
		verifyMirrorArtifact = originalVerify
	}()

	mirrorDigest = func(ref string, _ ...crane.Option) (string, error) {
		g.Expect(ref).To(Equal(jobs[1].src()))
		return digestB, nil
	}
	var verifiedRefs []string
	verifyMirrorArtifact = func(_ context.Context, ref, _, _, _ string, _ authn.Keychain) (string, error) {
		verifiedRefs = append(verifiedRefs, ref)
		return ref, nil
	}

	verifiedJobs, err := verifyMirrorJobs(context.Background(), jobs, authn.DefaultKeychain, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(verifiedJobs[0].digest).To(Equal(digestA))
	g.Expect(verifiedJobs[1].digest).To(Equal(digestB))
	g.Expect(verifiedRefs).To(Equal([]string{
		jobs[0].srcRepo + "@" + digestA,
		jobs[1].srcRepo + "@" + digestB,
	}))
}
