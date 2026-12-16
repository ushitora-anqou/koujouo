/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	koujouoanqounetv1 "github.com/ushitora-anqou/koujouo/api/v1"
)

// TestFetchLatestStableGameVersion verifies that the resolver uses
// stable.headless and ignores the experimental release.
func TestFetchLatestStableGameVersion(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(
			`{"experimental":{"headless":"2.1.28"},"stable":{"alpha":"2.1.25","headless":"2.1.25"}}`))
	}))
	defer server.Close()

	got, err := fetchLatestStableGameVersion(context.Background(), server.Client(), server.URL)
	if err != nil {
		t.Fatalf("fetchLatestStableGameVersion() error = %v", err)
	}

	if want := "2.1.25"; got != want {
		t.Errorf("fetchLatestStableGameVersion() = %q, want %q", got, want)
	}
}

// TestFetchLatestStableGameVersionErrors verifies that a failed lookup
// returns an error.
func TestFetchLatestStableGameVersionErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		statusCode int
		body       string
	}{
		{name: "unexpected status", statusCode: http.StatusServiceUnavailable, body: `{"stable":{"headless":"2.1.25"}}`},
		{name: "malformed JSON", statusCode: http.StatusOK, body: `{`},
		{name: "empty headless version", statusCode: http.StatusOK, body: `{"stable":{"alpha":"2.1.25"}}`},
		{name: "invalid headless version", statusCode: http.StatusOK, body: `{"stable":{"headless":"latest"}}`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.statusCode)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()

			_, err := fetchLatestStableGameVersion(context.Background(), server.Client(), server.URL)
			if err == nil {
				t.Fatalf("fetchLatestStableGameVersion() error = nil, want an error")
			}
		})
	}
}

// TestValidateGameVersion verifies the semver pattern of resolved versions.
func TestValidateGameVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		version string
		wantErr bool
	}{
		{version: "2.1.25", wantErr: false},
		{version: "", wantErr: true},
		{version: "latest", wantErr: true},
		{version: "2.1", wantErr: true},
		{version: "2.1.25-experimental", wantErr: true},
		{version: "v2.1.25", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.version, func(t *testing.T) {
			t.Parallel()

			err := validateGameVersion(test.version)
			if test.wantErr && err == nil {
				t.Errorf("validateGameVersion(%q) error = nil, want an error", test.version)
			}

			if !test.wantErr && err != nil {
				t.Errorf("validateGameVersion(%q) error = %v", test.version, err)
			}
		})
	}
}

// errTestResolverFailure is the lookup error of the resolver tests.
var errTestResolverFailure = errors.New("factorio.com is unreachable")

// failingGameVersionResolver returns err from every lookup.
type failingGameVersionResolver struct {
	err error
}

// LatestStableGameVersion returns the configured error.
func (r failingGameVersionResolver) LatestStableGameVersion(context.Context) (string, error) {
	return "", r.err
}

// TestResolveGameVersionWrapsResolverErrors verifies that a lookup failure
// is marked errGameVersionUnavailable, which the reconcile reports on the
// status and retries after the retry interval.
func TestResolveGameVersionWrapsResolverErrors(t *testing.T) {
	t.Parallel()

	reconciler := &FactorioServerReconciler{
		GameVersionResolver: failingGameVersionResolver{err: errTestResolverFailure},
	}

	server := &koujouoanqounetv1.FactorioServer{}

	_, err := reconciler.resolveGameVersion(context.Background(), server)
	if !errors.Is(err, errGameVersionUnavailable) {
		t.Fatalf("resolveGameVersion() error = %v, want errGameVersionUnavailable", err)
	}

	if !errors.Is(err, errTestResolverFailure) {
		t.Errorf("resolveGameVersion() error = %v, want the resolver error in the chain", err)
	}
}
