// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package k8s

import (
	"context"
	"fmt"

	authzv1 "k8s.io/api/authorization/v1"
)

// CanActOnResource checks if the client identity has permission to perform the
// given verb on a resource by creating a SelfSubjectAccessReview.
func (k *Client) CanActOnResource(ctx context.Context, verb, group, resource, namespace, name string) (bool, error) {
	ssar := &authzv1.SelfSubjectAccessReview{
		Spec: authzv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authzv1.ResourceAttributes{
				Verb:      verb,
				Group:     group,
				Resource:  resource,
				Namespace: namespace,
				Name:      name,
			},
		},
	}

	if err := k.Client.Create(ctx, ssar); err != nil {
		return false, fmt.Errorf("failed to create SelfSubjectAccessReview: %w", err)
	}

	return ssar.Status.Allowed, nil
}
