// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/spf13/cobra"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/agentops"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/builder"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/cosign"
)

var distroMirrorCmd = &cobra.Command{
	Use:   "mirror <destination>",
	Short: "Mirror the Flux distribution to a destination registry",
	Long: `The distro mirror command copies a complete Flux distribution from the
upstream registries to a destination registry. This is intended for users
running Flux in air-gapped or private-registry environments.

The command performs the following steps:
  1. Pulls the Flux distribution manifests OCI artifact to read the image list.
     The artifact URL can be overridden with the --distribution-artifact flag.
  2. Resolves the requested version against the available distribution releases.
  3. Mirrors every controller image and (optionally) the Flux Operator and
     Flux Operator CLI images and the Flux Operator and Flux Instance Helm
     charts to the destination registry.

Authentication for the destination registry uses the local Docker config file.
The source registry (ghcr.io) can be authenticated with --pull-token or
--pull-token-stdin, otherwise the Docker config is used as well. Enterprise
variant images are pulled from cpar.dev by default; use --enterprise-registry=ghcr
to pull them from ghcr.io instead.`,
	Example: `  # Mirror the latest Flux 2.x distribution to a private registry
  flux-operator distro mirror registry.example.com/flux

  # Mirror a specific Flux version
  flux-operator distro mirror registry.example.com/flux --version 2.9.x

  # Mirror the exact images shipped with a specific Flux Operator release
  flux-operator distro mirror registry.example.com/flux \
    --version 2.8.8 \
    --distribution-artifact oci://ghcr.io/controlplaneio-fluxcd/flux-operator-manifests:v0.59.0

  # Verify signatures and mirror the enterprise distroless variant
  echo "${GITHUB_TOKEN}" | flux-operator distro mirror registry.example.com/flux \
    --variant enterprise-distroless \
    --verify \
    --pull-token-stdin

  # Pull the enterprise variant images from ghcr.io instead of cpar.dev
  flux-operator distro mirror registry.example.com/flux \
    --variant enterprise-distroless \
    --enterprise-registry=ghcr

  # List the source/destination pairs without copying images
  flux-operator distro mirror registry.example.com/flux --dry-run

  # Mirror only a subset of controllers
  flux-operator distro mirror registry.example.com/flux \
    --components source-controller,kustomize-controller,helm-controller

  # Mirror to an immutable registry (push by digest with a unique tag suffix)
  flux-operator distro mirror registry.example.com/flux --immutable

  # Mirror without the Flux Operator images and charts (controllers only)
  flux-operator distro mirror registry.example.com/flux \
    --include-operator-image=false \
    --include-operator-cli-image=false \
    --include-operator-chart=false \
    --include-instance-chart=false
`,
	Args: cobra.ExactArgs(1),
	RunE: distroMirrorCmdRun,
}

type distroMirrorFlags struct {
	version                 string
	distributionArtifact    string
	components              []string
	variant                 string
	enterpriseRegistry      string
	includeOperatorImage    bool
	includeOperatorCLIImage bool
	includeOperatorChart    bool
	includeInstanceChart    bool
	dryRun                  bool
	immutable               bool
	pullToken               string
	pullTokenStdin          bool
	verify                  bool
}

// distroMirrorDefaultArgs are the default flag values for the distro mirror command.
var distroMirrorDefaultArgs = distroMirrorFlags{
	version:                 "2.x",
	distributionArtifact:    distroMirrorManifestsArtifact,
	variant:                 builder.UpstreamAlpine,
	enterpriseRegistry:      distroMirrorEnterpriseRegistryCPAR,
	includeOperatorImage:    true,
	includeOperatorCLIImage: true,
	includeOperatorChart:    true,
	includeInstanceChart:    true,
}

var distroMirrorArgs = distroMirrorDefaultArgs

var (
	mirrorHead           = crane.Head
	mirrorDigest         = crane.Digest
	mirrorCopy           = crane.Copy
	verifyMirrorArtifact = cosign.VerifyArtifact
)

const (
	distroMirrorSrcRegistry       = "ghcr.io"
	distroMirrorManifestsArtifact = "oci://ghcr.io/controlplaneio-fluxcd/flux-operator-manifests:latest"
	distroMirrorOperatorRepo      = "ghcr.io/controlplaneio-fluxcd/flux-operator"
	distroMirrorOperatorCLIRepo   = "ghcr.io/controlplaneio-fluxcd/flux-operator-cli"
	distroMirrorChartRepo         = "ghcr.io/controlplaneio-fluxcd/charts/flux-operator"
	distroMirrorInstanceChartRepo = "ghcr.io/controlplaneio-fluxcd/charts/flux-instance"
	// distroMirrorMinTimeout is the minimum operation timeout. The default
	// rootArgs.timeout (1m) is too short to pull the manifests artifact and
	// copy every controller image, so we floor it.
	distroMirrorMinTimeout = 10 * time.Minute

	// distroMirrorEnterpriseRegistryCPAR is the default registry serving the
	// enterprise variant images from ControlPlane's in-house registry.
	distroMirrorEnterpriseRegistryCPAR = "cpar"
	// distroMirrorEnterpriseRegistryGHCR serves the enterprise variant images
	// from GitHub Container Registry.
	distroMirrorEnterpriseRegistryGHCR = "ghcr"
)

// distroMirrorEnterpriseRegistryPrefixes maps an enterprise registry choice to
// the base repository prefix used for the enterprise variant images.
var distroMirrorEnterpriseRegistryPrefixes = map[string]string{
	distroMirrorEnterpriseRegistryCPAR: "cpar.dev/fluxcd",
	distroMirrorEnterpriseRegistryGHCR: "ghcr.io/controlplaneio-fluxcd",
}

// resolveDistroMirrorVariantRegistry maps a distribution variant to its source
// registry, honoring the enterprise registry selection. Only the enterprise
// variants are affected; the upstream variant always comes from ghcr.io.
func resolveDistroMirrorVariantRegistry(enterpriseRegistry string) (map[string]string, error) {
	enterprisePrefix, ok := distroMirrorEnterpriseRegistryPrefixes[enterpriseRegistry]
	if !ok {
		return nil, fmt.Errorf("unsupported enterprise registry %q, must be one of: %s",
			enterpriseRegistry,
			strings.Join(slices.Sorted(maps.Keys(distroMirrorEnterpriseRegistryPrefixes)), ", "))
	}

	return map[string]string{
		builder.UpstreamAlpine:           "ghcr.io/fluxcd",
		builder.EnterpriseAlpine:         enterprisePrefix + "/alpine",
		builder.EnterpriseDistroless:     enterprisePrefix + "/distroless",
		builder.EnterpriseDistrolessFIPS: enterprisePrefix + "/distroless-fips",
	}, nil
}

func init() {
	distroMirrorCmd.Flags().StringVar(&distroMirrorArgs.version, "version", distroMirrorArgs.version,
		"Flux distribution version, e.g. 2.8.8 or 2.9.x")
	distroMirrorCmd.Flags().StringVar(&distroMirrorArgs.distributionArtifact, "distribution-artifact", distroMirrorArgs.distributionArtifact,
		"OCI artifact URL of the Flux distribution manifests")
	distroMirrorCmd.Flags().StringSliceVar(&distroMirrorArgs.components, "components", nil,
		"comma-separated list of components to mirror (defaults to all controllers, plus source-watcher for Flux 2.7+)")
	distroMirrorCmd.Flags().StringVar(&distroMirrorArgs.variant, "variant", distroMirrorArgs.variant,
		"distribution variant: upstream-alpine, enterprise-alpine, enterprise-distroless, enterprise-distroless-fips")
	distroMirrorCmd.Flags().StringVar(&distroMirrorArgs.enterpriseRegistry, "enterprise-registry", distroMirrorArgs.enterpriseRegistry,
		"registry serving the enterprise variant images: cpar or ghcr")
	distroMirrorCmd.Flags().BoolVar(&distroMirrorArgs.includeOperatorImage, "include-operator-image", distroMirrorArgs.includeOperatorImage,
		"also mirror the Flux Operator container image")
	distroMirrorCmd.Flags().BoolVar(&distroMirrorArgs.includeOperatorCLIImage, "include-operator-cli-image", distroMirrorArgs.includeOperatorCLIImage,
		"also mirror the Flux Operator CLI container image")
	distroMirrorCmd.Flags().BoolVar(&distroMirrorArgs.includeOperatorChart, "include-operator-chart", distroMirrorArgs.includeOperatorChart,
		"also mirror the Flux Operator Helm chart")
	distroMirrorCmd.Flags().BoolVar(&distroMirrorArgs.includeInstanceChart, "include-instance-chart", distroMirrorArgs.includeInstanceChart,
		"also mirror the Flux Instance Helm chart")
	distroMirrorCmd.Flags().BoolVar(&distroMirrorArgs.dryRun, "dry-run", false,
		"list source→destination pairs without writing anything")
	distroMirrorCmd.Flags().BoolVar(&distroMirrorArgs.immutable, "immutable", distroMirrorArgs.immutable,
		"treat destination tags as immutable; never overwrite, copy by digest to a unique tag instead")
	distroMirrorCmd.Flags().StringVar(&distroMirrorArgs.pullToken, "pull-token", "",
		"GHCR token for the source registry (basic-auth password)")
	distroMirrorCmd.Flags().BoolVar(&distroMirrorArgs.pullTokenStdin, "pull-token-stdin", false,
		"read the GHCR token for the source registry from stdin")
	distroMirrorCmd.Flags().BoolVar(&distroMirrorArgs.verify, "verify", false,
		"verify the cosign signature of the images before mirroring")

	distroCmd.AddCommand(distroMirrorCmd)
}

func distroMirrorCmdRun(_ *cobra.Command, args []string) error {
	dstPrefix := strings.TrimSuffix(strings.TrimPrefix(args[0], "oci://"), "/")
	if dstPrefix == "" {
		return errors.New("destination registry is required")
	}

	variantRegistry, err := resolveDistroMirrorVariantRegistry(distroMirrorArgs.enterpriseRegistry)
	if err != nil {
		return err
	}

	srcRegistry, ok := variantRegistry[distroMirrorArgs.variant]
	if !ok {
		return fmt.Errorf("unsupported variant %q, must be one of: %s",
			distroMirrorArgs.variant,
			strings.Join(slices.Sorted(maps.Keys(variantRegistry)), ", "))
	}

	// --pull-token and --pull-token-stdin are mutually exclusive.
	pullToken := distroMirrorArgs.pullToken
	if distroMirrorArgs.pullTokenStdin {
		if pullToken != "" {
			return errors.New("--pull-token and --pull-token-stdin are mutually exclusive")
		}
		var input string
		if _, err := fmt.Scan(&input); err != nil {
			return fmt.Errorf("unable to read pull token from stdin: %w", err)
		}
		pullToken = input
	}

	keychain := buildMirrorKeychain(distroMirrorSrcRegistry, pullToken)
	ctx, cancel := context.WithTimeout(context.Background(), max(rootArgs.timeout, distroMirrorMinTimeout))
	defer cancel()
	craneOpts := []crane.Option{
		crane.WithContext(ctx),
		crane.WithAuthFromKeychain(keychain),
	}

	rootCmd.Println(`◎`, "Pulling distribution manifests from", distroMirrorArgs.distributionArtifact)
	tmpDir, err := builder.MkdirTempAbs("", "flux-mirror")
	if err != nil {
		return fmt.Errorf("failed to create tmp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	if _, err := builder.PullArtifact(ctx, distroMirrorArgs.distributionArtifact, tmpDir, keychain); err != nil {
		return fmt.Errorf("failed to pull distribution manifests: %w", err)
	}

	ver, err := builder.MatchVersion(filepath.Join(tmpDir, "flux"), distroMirrorArgs.version)
	if err != nil {
		return fmt.Errorf("failed to resolve version: %w", err)
	}

	components, err := resolveMirrorComponents(distroMirrorArgs.components, ver)
	if err != nil {
		return err
	}

	opts := builder.MakeDefaultOptions()
	opts.Version = ver
	opts.Variant = distroMirrorArgs.variant
	opts.Registry = srcRegistry
	opts.Components = components

	images, err := builder.ExtractComponentImagesWithDigest(filepath.Join(tmpDir, "flux-images"), opts)
	if err != nil {
		return fmt.Errorf("failed to extract component images: %w", err)
	}

	jobs := buildMirrorJobs(images, dstPrefix,
		distroMirrorArgs.includeOperatorImage,
		distroMirrorArgs.includeOperatorCLIImage,
		distroMirrorArgs.includeOperatorChart,
		distroMirrorArgs.includeInstanceChart)

	if distroMirrorArgs.verify {
		rootCmd.Println(`◎`, "Verifying signatures...")
		jobs, err = verifyMirrorJobs(ctx, jobs, keychain, craneOpts)
		if err != nil {
			return err
		}
	}

	rootCmd.Printf("◎ Mirroring Flux %s (%s) to %s\n", ver, distroMirrorArgs.variant, dstPrefix)

	var copied, skipped, byDigest int
	for _, j := range jobs {
		result, err := runMirrorJob(j, distroMirrorArgs.immutable, distroMirrorArgs.dryRun, craneOpts)
		if err != nil {
			return err
		}
		switch result.action {
		case mirrorCopied:
			rootCmd.Printf("→ %s → %s (copied)\n", result.src, result.dst)
			copied++
		case mirrorOverwritten:
			rootCmd.Printf("→ %s → %s (overwritten)\n", result.src, result.dst)
			copied++
		case mirrorByDigest:
			rootCmd.Printf("→ %s → %s (copied by digest)\n", result.src, result.dst)
			byDigest++
		case mirrorSkipped:
			rootCmd.Printf("≡ %s (skipped: %s)\n", result.dst, result.reason)
			skipped++
		case mirrorDryRun:
			rootCmd.Printf("✎ %s → %s (dry-run)\n", result.src, result.dst)
		}
	}

	if distroMirrorArgs.dryRun {
		rootCmd.Printf("✔ Dry-run complete: %d image(s) would be processed\n", len(jobs))
		return nil
	}
	rootCmd.Printf("✔ Mirror complete: %d copied, %d skipped, %d copied by digest\n",
		copied, skipped, byDigest)
	return nil
}

// resolveMirrorComponents returns the user-supplied components if non-empty,
// otherwise the default controller set augmented with source-watcher when the
// resolved version supports it. The result is validated against AllComponents
// and against the version constraint for source-watcher.
func resolveMirrorComponents(input []string, ver string) ([]string, error) {
	v, err := semver.NewVersion(ver)
	if err != nil {
		return nil, fmt.Errorf("failed to parse version %q: %w", ver, err)
	}

	if len(input) == 0 {
		// All controllers; source-watcher only exists in Flux >= 2.7.
		out := slices.DeleteFunc(slices.Clone(builder.AllComponents), func(c string) bool {
			return c == fluxcdv1.FluxSourceWatcher
		})
		if v.Minor() >= 7 {
			out = append(out, fluxcdv1.FluxSourceWatcher)
		}
		return out, nil
	}

	for _, c := range input {
		if !slices.Contains(builder.AllComponents, c) {
			return nil, fmt.Errorf("invalid component %q", c)
		}
		if c == fluxcdv1.FluxSourceWatcher && v.Minor() < 7 {
			return nil, fmt.Errorf("%s is only supported in Flux versions >= 2.7.0", fluxcdv1.FluxSourceWatcher)
		}
	}
	return input, nil
}

// mirrorJob describes a single image to mirror.
type mirrorJob struct {
	srcRepo string // e.g. ghcr.io/fluxcd/source-controller
	dstRepo string // e.g. registry.example.com/flux/source-controller
	tag     string // e.g. v1.6.2
	digest  string // src digest (sha256:...) — empty when not pre-resolved
}

func (j mirrorJob) src() string         { return j.srcRepo + ":" + j.tag }
func (j mirrorJob) srcByDigest() string { return j.srcRepo + "@" + j.digest }
func (j mirrorJob) dst() string         { return j.dstRepo + ":" + j.tag }

// buildMirrorJobs constructs the ordered list of mirror jobs from the
// extracted component images, optionally including the Flux Operator
// and Flux Operator CLI container images, the Flux Operator Helm chart
// and the Flux Instance Helm chart. The CLI image and both charts are
// released in lockstep with the operator and share its version.
func buildMirrorJobs(images []builder.ComponentImage, dstPrefix string, includeOperatorImage, includeOperatorCLIImage, includeOperatorChart, includeInstanceChart bool) []mirrorJob {
	jobs := make([]mirrorJob, 0, len(images)+4)
	for _, img := range images {
		jobs = append(jobs, mirrorJob{
			srcRepo: img.Repository,
			dstRepo: dstPrefix + "/" + path.Base(img.Repository),
			tag:     img.Tag,
			digest:  img.Digest,
		})
	}

	// Operator and CLI images are published with a "v" prefix (e.g. v0.46.0),
	// Helm charts are published without it (e.g. 0.46.0).
	bareVersion := strings.TrimPrefix(VERSION, "v")

	if includeOperatorImage {
		jobs = append(jobs, mirrorJob{
			srcRepo: distroMirrorOperatorRepo,
			dstRepo: dstPrefix + "/flux-operator",
			tag:     "v" + bareVersion,
		})
	}

	if includeOperatorCLIImage {
		jobs = append(jobs, mirrorJob{
			srcRepo: distroMirrorOperatorCLIRepo,
			dstRepo: dstPrefix + "/flux-operator-cli",
			tag:     "v" + bareVersion,
		})
	}

	if includeOperatorChart {
		jobs = append(jobs, mirrorJob{
			srcRepo: distroMirrorChartRepo,
			dstRepo: dstPrefix + "/charts/flux-operator",
			tag:     bareVersion,
		})
	}

	if includeInstanceChart {
		jobs = append(jobs, mirrorJob{
			srcRepo: distroMirrorInstanceChartRepo,
			dstRepo: dstPrefix + "/charts/flux-instance",
			tag:     bareVersion,
		})
	}

	return jobs
}

// mirrorAction describes the outcome of a mirror job.
type mirrorAction int

const (
	mirrorCopied mirrorAction = iota
	mirrorOverwritten
	mirrorByDigest
	mirrorSkipped
	mirrorDryRun
)

// mirrorResult is the result of executing a single mirror job.
type mirrorResult struct {
	action mirrorAction
	src    string // src ref actually used (may be "<repo>@<digest>")
	dst    string // dst ref actually written (may differ from j.dst() in immutable mode)
	reason string // human-readable reason for skip
}

// mirrorCertIdentityOwner returns the GitHub organization whose workflow
// identity signed the image. Enterprise images are signed by the
// controlplaneio organization regardless of the registry serving them, so
// cpar.dev repositories (which do not carry the GitHub owner in their path)
// and the legacy ghcr.io enterprise repositories must not be resolved with
// agentops.DeriveGitHubOwner.
func mirrorCertIdentityOwner(srcRepo string) string {
	if strings.HasPrefix(srcRepo, "cpar.dev/fluxcd/") ||
		strings.HasPrefix(srcRepo, "ghcr.io/controlplaneio-fluxcd/alpine/") ||
		strings.HasPrefix(srcRepo, "ghcr.io/controlplaneio-fluxcd/distroless/") ||
		strings.HasPrefix(srcRepo, "ghcr.io/controlplaneio-fluxcd/distroless-fips/") {
		return "controlplaneio"
	}
	return agentops.DeriveGitHubOwner(srcRepo)
}

// verifyMirrorJobs resolves any missing source digest, verifies every job by
// digest, and returns jobs carrying the exact digest that passed verification.
func verifyMirrorJobs(ctx context.Context, jobs []mirrorJob, keychain authn.Keychain, craneOpts []crane.Option) ([]mirrorJob, error) {
	verifiedJobs := slices.Clone(jobs)
	for i := range verifiedJobs {
		j := &verifiedJobs[i]
		if j.digest == "" {
			digest, err := mirrorDigest(j.src(), craneOpts...)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve digest for %s: %w", j.src(), err)
			}
			j.digest = digest
		}

		pinnedRef := j.srcByDigest()
		certIdentityRegexp := fmt.Sprintf(`^https://github\.com/%s/.*$`, mirrorCertIdentityOwner(j.srcRepo))
		verifiedRef, err := verifyMirrorArtifact(ctx, pinnedRef,
			certIdentityRegexp,
			cosign.DefaultCertOIDCIssuer,
			"",
			keychain)
		if err != nil {
			return nil, fmt.Errorf("signature verification failed for %s: %w", pinnedRef, err)
		}
		if strings.TrimPrefix(verifiedRef, "oci://") != pinnedRef {
			return nil, fmt.Errorf("signature verification returned unexpected reference %s for %s", verifiedRef, pinnedRef)
		}
		rootCmd.Printf("✔ %s\n", pinnedRef)
	}
	return verifiedJobs, nil
}

// runMirrorJob copies a single image to the destination registry, honoring the
// immutable and dry-run flags. Every actual copy uses a digest-pinned source.
// The function is idempotent: if the destination already holds the source
// digest under the requested tag, the job is skipped.
func runMirrorJob(j mirrorJob, immutable, dryRun bool, craneOpts []crane.Option) (mirrorResult, error) {
	src, dst := j.src(), j.dst()
	if dryRun {
		return mirrorResult{action: mirrorDryRun, src: src, dst: dst}, nil
	}

	desc, err := mirrorHead(dst, craneOpts...)
	if err != nil && !isNotFound(err) {
		return mirrorResult{}, fmt.Errorf("failed to head %s: %w", dst, err)
	}
	dstNotFound := isNotFound(err)

	if j.digest == "" {
		digest, err := mirrorDigest(src, craneOpts...)
		if err != nil {
			return mirrorResult{}, fmt.Errorf("failed to resolve digest for %s: %w", src, err)
		}
		j.digest = digest
	}
	srcByDigest := j.srcByDigest()

	if dstNotFound {
		if err := mirrorCopy(srcByDigest, dst, craneOpts...); err != nil {
			return mirrorResult{}, fmt.Errorf("failed to copy %s to %s: %w", srcByDigest, dst, err)
		}
		return mirrorResult{action: mirrorCopied, src: srcByDigest, dst: dst}, nil
	}

	if desc.Digest.String() == j.digest {
		return mirrorResult{action: mirrorSkipped, src: srcByDigest, dst: dst, reason: "up-to-date"}, nil
	}

	if !immutable {
		if err := mirrorCopy(srcByDigest, dst, craneOpts...); err != nil {
			return mirrorResult{}, fmt.Errorf("failed to copy %s to %s: %w", srcByDigest, dst, err)
		}
		return mirrorResult{action: mirrorOverwritten, src: srcByDigest, dst: dst}, nil
	}

	// Immutable mode: don't touch the existing tag. Skip entirely if the
	// source digest is already stored under any tag at the destination.
	if _, err := mirrorDigest(j.dstRepo+"@"+j.digest, craneOpts...); err == nil {
		return mirrorResult{action: mirrorSkipped, src: srcByDigest, dst: dst, reason: "digest already present"}, nil
	} else if !isNotFound(err) {
		return mirrorResult{}, fmt.Errorf("failed to check digest %s@%s: %w", j.dstRepo, j.digest, err)
	}

	uniqueDst := fmt.Sprintf("%s:%s-%d", j.dstRepo, j.tag, time.Now().Unix())
	if err := mirrorCopy(srcByDigest, uniqueDst, craneOpts...); err != nil {
		return mirrorResult{}, fmt.Errorf("failed to copy %s to %s: %w", srcByDigest, uniqueDst, err)
	}
	return mirrorResult{action: mirrorByDigest, src: srcByDigest, dst: uniqueDst}, nil
}

// isNotFound returns true when err is a transport.Error with HTTP 404.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	if terr, ok := errors.AsType[*transport.Error](err); ok {
		return terr.StatusCode == 404
	}
	return false
}

// buildMirrorKeychain returns a keychain that authenticates the given source
// registry hostname with the supplied token (as a basic-auth password) and
// falls back to the default Docker config keychain for everything else.
func buildMirrorKeychain(srcRegistry, token string) authn.Keychain {
	if token == "" {
		return authn.DefaultKeychain
	}
	src := &mirrorTokenKeychain{
		registry: srcRegistry,
		auth: authn.FromConfig(authn.AuthConfig{
			Username: "flux",
			Password: token,
		}),
	}
	return authn.NewMultiKeychain(src, authn.DefaultKeychain)
}

// mirrorTokenKeychain authenticates a single registry hostname with a static
// authenticator and returns anonymous credentials for everything else. It is
// chained with the default keychain via authn.NewMultiKeychain.
type mirrorTokenKeychain struct {
	registry string
	auth     authn.Authenticator
}

// Resolve implements authn.Keychain.
func (k *mirrorTokenKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	if target.RegistryStr() == k.registry {
		return k.auth, nil
	}
	return authn.Anonymous, nil
}
