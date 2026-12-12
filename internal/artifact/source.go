// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package artifact

import fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"

// DownloadableKinds lists the Flux source kinds with downloadable artifacts.
var DownloadableKinds = []string{
	fluxcdv1.FluxBucketKind,
	fluxcdv1.FluxGitRepositoryKind,
	fluxcdv1.FluxOCIRepositoryKind,
	fluxcdv1.FluxHelmChartKind,
	fluxcdv1.FluxExternalArtifactKind,
}

// Origin returns the upstream source and revision recorded in OCI image metadata.
func Origin(metadata map[string]string) (string, string) {
	return metadata["org.opencontainers.image.source"], metadata["org.opencontainers.image.revision"]
}
