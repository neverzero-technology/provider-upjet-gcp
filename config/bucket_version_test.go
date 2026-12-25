// SPDX-FileCopyrightText: 2024 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: CC0-1.0

package config

import (
	"testing"

	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-provider-google/google/fwprovider"
	"github.com/hashicorp/terraform-provider-google/google/provider"
)

// A controller that writes a version other than the stored one makes every
// server-side apply of the resource need the conversion webhook, which this
// provider serves only while it runs.
func TestNamespacedBucketReconcilesItsStorageVersion(t *testing.T) {
	sdkProvider := provider.Provider()
	pc, err := GetNamespacedProvider(t.Context(), sdkProvider, fwprovider.New(sdkProvider), false)
	if err != nil {
		t.Fatal(err)
	}
	r := pc.Resources["google_storage_bucket"]
	if got, want := r.ControllerReconcileVersion, r.CRDStorageVersion(); got != want { //nolint:staticcheck // still handling the deprecated behavior
		t.Fatalf("the controller reconciles %s but the CRD stores %s", got, want)
	}

	// The configured chain, in both directions: v1beta1 holds an embedded
	// object and a number, Terraform a list and a string.
	v1beta1 := func() map[string]any {
		return map[string]any{"location": "EU", "retention_policy": map[string]any{"is_locked": false, "retention_period": float64(34560000)}}
	}
	terraform := func() map[string]any {
		return map[string]any{"location": "EU", "retention_policy": []any{map[string]any{"is_locked": false, "retention_period": "34560000"}}}
	}
	got, err := r.ApplyTFConversions(v1beta1(), ujconfig.ToTerraform)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(terraform(), got); diff != "" {
		t.Errorf("to Terraform: -want, +got:\n%s", diff)
	}
	if got, err = r.ApplyTFConversions(terraform(), ujconfig.FromTerraform); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(v1beta1(), got); diff != "" {
		t.Errorf("from Terraform: -want, +got:\n%s", diff)
	}
}
