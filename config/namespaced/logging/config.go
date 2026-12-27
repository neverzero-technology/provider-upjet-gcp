// SPDX-FileCopyrightText: 2024 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: CC0-1.0

package logging

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	tpglogging "github.com/hashicorp/terraform-provider-google/google/services/logging"
	"github.com/hashicorp/terraform-provider-google/google/tpgresource"
	transport_tpg "github.com/hashicorp/terraform-provider-google/google/transport"

	"github.com/upbound/provider-gcp/v3/config/namespaced/common"
)

// Configure configures individual resources by adding custom
// ResourceConfigurators.
func Configure(p *config.Provider) {
	p.AddResourceConfigurator("google_logging_folder_bucket_config", func(r *config.Resource) {
		r.References["folder"] = config.Reference{
			TerraformName: "google_folder",
			Extractor:     common.ExtractFolderIDFuncPath,
		}
	})
	p.AddResourceConfigurator("google_logging_project_bucket_config", func(r *config.Resource) {
		r.TerraformResource.Read = notFoundAsAbsent(r.TerraformResource.Read)  //nolint:staticcheck // wrapping upstream's deprecated Read field
		r.TerraformResource.Create = provisionCMEK(r.TerraformResource.Create) //nolint:staticcheck // wrapping upstream's deprecated Create field
	})
}

// notFoundAsAbsent wraps the Terraform read of a project log bucket so that
// an HTTP 404 reports the bucket as absent instead of failing.
//
// The external name is built from project, location and bucket_id, so the
// provider reads the bucket before it has ever created it. Upstream's read
// returns the 404 as an error (plain Terraform never reads before the first
// create), so observe failed every time and a new bucket was never created.
// Only 404 is treated as absent: a 403 for a project that does not exist yet
// or whose Logging API is disabled still fails the observe.
// See: https://github.com/crossplane-contrib/provider-upjet-gcp/issues/1068
func notFoundAsAbsent(read schema.ReadFunc) schema.ReadFunc { //nolint:staticcheck // upstream resource uses deprecated Read field
	return func(d *schema.ResourceData, meta interface{}) error {
		err := read(d, meta)
		if err != nil && transport_tpg.IsGoogleApiErrorWithCode(err, http.StatusNotFound) {
			d.SetId("")
			return nil
		}
		return err
	}
}

// provisionCMEK wraps the Terraform create of a project log bucket so that a
// bucket with CMEK settings first reads the project's Cloud Logging settings.
//
// That read is what makes Google create the service account Cloud Logging uses
// for Cloud KMS in the project. Until something has made it once, creating a
// bucket with a key fails with a 400, "CMEK is not provisioned", whatever has
// been granted on the key. Terraform leaves the read to a data source, which a
// managed resource does not have. Repeating it returns the same account.
//
// It grants nothing: the account needs cryptoKeyEncrypterDecrypter on the key
// from whoever owns the key, so a failed create names the account.
// See: https://cloud.google.com/logging/docs/routing/managed-encryption-storage
func provisionCMEK(create schema.CreateFunc) schema.CreateFunc { //nolint:staticcheck // upstream resource uses deprecated Create field
	return func(d *schema.ResourceData, meta interface{}) error {
		if key, ok := d.GetOk("cmek_settings.0.kms_key_name"); !ok || key == "" {
			return create(d, meta)
		}
		account, err := kmsServiceAccount(d, meta)
		if err != nil {
			return fmt.Errorf("reading the project's Cloud Logging settings, which provisions CMEK: %w", err)
		}
		if err := create(d, meta); err != nil {
			return fmt.Errorf("creating a log bucket whose Cloud KMS key is used by %s: %w", account, err)
		}
		return nil
	}
}

// kmsServiceAccount returns the service account Cloud Logging uses for Cloud
// KMS in the bucket's project, which Google creates if it does not exist yet.
func kmsServiceAccount(d *schema.ResourceData, meta interface{}) (string, error) {
	config, ok := meta.(*transport_tpg.Config)
	if !ok {
		return "", fmt.Errorf("unexpected provider configuration %T", meta)
	}
	userAgent, err := tpgresource.GenerateUserAgentString(d, config.UserAgent)
	if err != nil {
		return "", err
	}
	project := strings.TrimPrefix(d.Get("project").(string), "projects/")
	client := tpglogging.NewClient(config, userAgent)
	if client == nil {
		return "", errors.New("cannot create a Cloud Logging client")
	}
	settings, err := client.Projects.GetSettings("projects/" + project).Do()
	if err != nil {
		return "", err
	}
	return settings.KmsServiceAccountId, nil
}
