package main

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// Secrets and ConfigMaps are not read through the cache, which would hold those of the whole cluster.
func TestSecretsAndConfigMapsAreNotCached(t *testing.T) {
	var secret, configMap bool
	for _, o := range clientOptions().Cache.DisableFor {
		switch o.(type) {
		case *corev1.Secret:
			secret = true
		case *corev1.ConfigMap:
			configMap = true
		}
	}
	if !secret || !configMap {
		t.Fatalf("read through the cache: Secret %t, ConfigMap %t", !secret, !configMap)
	}
}
