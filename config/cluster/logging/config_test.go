// SPDX-FileCopyrightText: 2024 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: CC0-1.0

package logging

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	tpglogging "github.com/hashicorp/terraform-provider-google/google/services/logging"
	transport_tpg "github.com/hashicorp/terraform-provider-google/google/transport"
	"google.golang.org/api/googleapi"
)

func TestNotFoundAsAbsent(t *testing.T) {
	const id = "projects/my-project/locations/us-east1/buckets/regional"
	type want struct {
		err error
		id  string
	}
	cases := map[string]struct {
		reason  string
		origErr error
		want    want
	}{
		"NotFound": {
			reason:  "A 404 for a bucket that does not exist yet should clear the ID and return nil so the bucket is created",
			origErr: &googleapi.Error{Code: http.StatusNotFound, Message: "Bucket regional in location us-east1 does not exist"},
			want:    want{err: nil, id: ""},
		},
		"WrappedNotFound": {
			reason:  "A wrapped 404 should also be treated as absent",
			origErr: fmt.Errorf("reading bucket: %w", &googleapi.Error{Code: http.StatusNotFound}),
			want:    want{err: nil, id: ""},
		},
		"Forbidden": {
			reason:  "A 403 should be returned as-is without clearing the ID",
			origErr: &googleapi.Error{Code: http.StatusForbidden},
			want:    want{err: cmpopts.AnyError, id: id},
		},
		"OtherError": {
			reason:  "Errors that are not Google API errors should be returned as-is",
			origErr: errors.New("some other error"),
			want:    want{err: cmpopts.AnyError, id: id},
		},
		"NoError": {
			reason:  "A successful read should pass through without modification",
			origErr: nil,
			want:    want{err: nil, id: id},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := (&schema.Resource{Schema: map[string]*schema.Schema{}}).TestResourceData()
			d.SetId(id)

			read := notFoundAsAbsent(func(*schema.ResourceData, interface{}) error {
				return tc.origErr
			})
			err := read(d, nil)

			if diff := cmp.Diff(tc.want.err, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("%s\nnotFoundAsAbsent(...): -want error, +got error:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.id, d.Id()); diff != "" {
				t.Errorf("%s\nnotFoundAsAbsent(...): -want ID, +got ID:\n%s", tc.reason, diff)
			}
		})
	}
}

// TestProvisionCMEK runs Terraform's own create of a project log bucket
// against a fake Cloud Logging that, like Google's, refuses a bucket with a
// key until the project's settings have been read.
func TestProvisionCMEK(t *testing.T) {
	const (
		key     = "projects/keys/locations/europe-west2/keyRings/ring/cryptoKeys/storage"
		account = "service-123456789012@gcp-sa-logging.iam.gserviceaccount.com"
		get     = "GET /v2/projects/my-project/settings"
		post    = "POST /v2/projects/my-project/locations/europe-west2/buckets:createAsync"
	)
	type want struct {
		calls []string
		// err is text the error holds; empty wants no error.
		err []string
	}
	cases := map[string]struct {
		reason         string
		key            string
		settingsStatus int
		keyGranted     bool
		want           want
	}{
		"ReadsSettingsBeforeCreate": {
			reason:     "A bucket with a key should be created only after the settings were read",
			key:        key,
			keyGranted: true,
			want:       want{calls: []string{get, post}},
		},
		"WithoutKey": {
			reason:     "A bucket without a key needs no settings, nor the permission to read them",
			keyGranted: true,
			want:       want{calls: []string{post}},
		},
		"SettingsForbidden": {
			reason:         "A refused settings read should fail the create before Google is asked for the bucket",
			key:            key,
			settingsStatus: http.StatusForbidden,
			want:           want{calls: []string{get}, err: []string{"provisions CMEK", "403"}},
		},
		"KeyNotGranted": {
			reason: "A create refused for the key should name the account that needs it",
			key:    key,
			want:   want{calls: []string{get, post}, err: []string{account, "400"}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var calls []string
			provisioned, created := false, false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				call := r.Method + " " + r.URL.Path
				switch call {
				case get:
					calls = append(calls, call)
					if tc.settingsStatus != 0 {
						w.WriteHeader(tc.settingsStatus)
						return
					}
					provisioned = true
					_, _ = fmt.Fprintf(w, `{"name":"projects/my-project/settings","kmsServiceAccountId":%q}`, account)
				case post:
					calls = append(calls, call)
					if tc.key != "" && (!provisioned || !tc.keyGranted) {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = fmt.Fprint(w, `{"error":{"code":400,"message":"CMEK is not usable"}}`)
						return
					}
					created = true
					_, _ = fmt.Fprint(w, `{"name":"projects/my-project/locations/europe-west2/operations/op","done":true,"response":{}}`)
				default:
					// Terraform looks for an existing bucket before it creates
					// one, and reads what it created.
					if !created {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_, _ = fmt.Fprint(w, `{"name":"projects/my-project/locations/europe-west2/buckets/app"}`)
				}
			}))
			defer server.Close()

			resource := tpglogging.ResourceLoggingProjectBucketConfig()
			d := bucketData(t, resource, tc.key)
			config := &transport_tpg.Config{
				Client:          server.Client(),
				Context:         context.Background(),
				CustomEndpoints: map[string]string{tpglogging.Product.CustomEndpointField: server.URL + "/v2/"},
			}

			err := provisionCMEK(resource.Create)(d, config) //nolint:staticcheck // upstream resource uses deprecated Create field

			if len(tc.want.err) == 0 && err != nil {
				t.Errorf("%s\nprovisionCMEK(...): unexpected error: %v", tc.reason, err)
			}
			for _, text := range tc.want.err {
				if err == nil || !strings.Contains(err.Error(), text) {
					t.Errorf("%s\nprovisionCMEK(...): want an error with %q, got: %v", tc.reason, text, err)
				}
			}
			if diff := cmp.Diff(tc.want.calls, calls); diff != "" {
				t.Errorf("%s\nprovisionCMEK(...): -want calls, +got calls:\n%s", tc.reason, diff)
			}
		})
	}
}

// bucketData is the resource data of a new bucket as the provider passes it to
// Terraform's create, raw configuration included. An empty key sets no CMEK.
func bucketData(t *testing.T, r *schema.Resource, key string) *schema.ResourceData {
	t.Helper()
	raw := map[string]interface{}{"project": "my-project", "location": "europe-west2", "bucket_id": "app"}
	values := map[string]cty.Value{}
	for k, v := range raw {
		values[k] = cty.StringVal(v.(string))
	}
	if key != "" {
		raw["cmek_settings"] = []interface{}{map[string]interface{}{"kms_key_name": key}}
		values["cmek_settings"] = cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{"kms_key_name": cty.StringVal(key)})})
	}
	config, err := r.CoreConfigSchema().CoerceValue(cty.ObjectVal(values))
	if err != nil {
		t.Fatal(err)
	}
	m := schema.InternalMap(r.Schema)
	diff, err := m.Diff(context.Background(), nil, terraform.NewResourceConfigRaw(raw), nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	diff.RawConfig = config
	d, err := m.Data(nil, diff)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
