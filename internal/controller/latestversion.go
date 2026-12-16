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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	koujouoanqounetv1 "github.com/ushitora-anqou/koujouo/api/v1"
)

const (
	// factorioLatestReleasesURL lists the latest stable and experimental
	// releases of Factorio.
	factorioLatestReleasesURL = "https://factorio.com/api/latest-releases"

	// latestGameVersionTimeout bounds the lookup of the latest release, so
	// an API that stops answering does not hold the reconcile.
	latestGameVersionTimeout = 10 * time.Second

	// latestReleasesMaxBytes bounds the response body read from the API.
	latestReleasesMaxBytes = 1 << 20
)

// Errors of the latest game version lookup.
var (
	// errGameVersionUnavailable marks a latest game version that cannot
	// be resolved. The reconcile reports it on the status and retries after
	// the retry interval instead of backing off exponentially.
	errGameVersionUnavailable = errors.New("the latest game version is unavailable")

	// errInvalidGameVersion marks a version that is not a semver.
	errInvalidGameVersion = errors.New("invalid game version")

	// errUnexpectedLatestReleasesStatus marks an unexpected HTTP status of
	// the latest-releases API.
	errUnexpectedLatestReleasesStatus = errors.New("the latest-releases API answered an unexpected status")
)

// gameVersionPattern is the semver pattern spec.gameVersion accepts.
var gameVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// GameVersionResolver resolves the latest stable Factorio release.
type GameVersionResolver interface {
	// LatestStableGameVersion returns the latest stable release version,
	// for example "2.1.25".
	LatestStableGameVersion(ctx context.Context) (string, error)
}

// factorioGameVersionResolver queries the latest-releases API of
// factorio.com.
type factorioGameVersionResolver struct{}

// LatestStableGameVersion returns stable.headless of the Factorio
// latest-releases API.
func (factorioGameVersionResolver) LatestStableGameVersion(ctx context.Context) (string, error) {
	return fetchLatestStableGameVersion(ctx, http.DefaultClient, factorioLatestReleasesURL)
}

// latestReleases is the subset of the latest-releases API response the
// controller reads.
type latestReleases struct {
	Stable struct {
		Headless string `json:"headless"`
	} `json:"stable"`
}

// fetchLatestStableGameVersion returns the latest stable headless build
// published at endpoint.
func fetchLatestStableGameVersion(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, latestGameVersionTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("could not build the request for %s: %w", endpoint, err)
	}

	request.Header.Set("Accept", "application/json")

	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("could not fetch the latest Factorio releases from %s: %w", endpoint, err)
	}

	defer response.Body.Close() //nolint:errcheck // The body is fully read or the request failed.

	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf(
			"could not fetch the latest Factorio releases from %s: unexpected status %d: %w",
			endpoint, response.StatusCode, errUnexpectedLatestReleasesStatus)
	}

	var releases latestReleases

	decoder := json.NewDecoder(io.LimitReader(response.Body, latestReleasesMaxBytes))

	err = decoder.Decode(&releases)
	if err != nil {
		return "", fmt.Errorf("could not decode the latest Factorio releases from %s: %w", endpoint, err)
	}

	err = validateGameVersion(releases.Stable.Headless)
	if err != nil {
		return "", fmt.Errorf("the latest Factorio release of %s is invalid: %w", endpoint, err)
	}

	return releases.Stable.Headless, nil
}

// validateGameVersion reports whether version is a semver in the form
// spec.gameVersion accepts.
func validateGameVersion(version string) error {
	if !gameVersionPattern.MatchString(version) {
		return fmt.Errorf("%w: %q", errInvalidGameVersion, version)
	}

	return nil
}

// resolveGameVersion returns the game version to run: the explicit
// spec.gameVersion when set, otherwise the latest stable release.
func (r *FactorioServerReconciler) resolveGameVersion(
	ctx context.Context,
	server *koujouoanqounetv1.FactorioServer,
) (string, error) {
	if server.Spec.GameVersion != "" {
		return server.Spec.GameVersion, nil
	}

	version, err := r.gameVersionResolver().LatestStableGameVersion(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errGameVersionUnavailable, err)
	}

	err = validateGameVersion(version)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errGameVersionUnavailable, err)
	}

	return version, nil
}

// gameVersionResolver returns the configured resolver or the default one
// that queries factorio.com.
//
//nolint:ireturn // The fallback picks the configured resolver or the default one.
func (r *FactorioServerReconciler) gameVersionResolver() GameVersionResolver {
	if r.GameVersionResolver != nil {
		return r.GameVersionResolver
	}

	return factorioGameVersionResolver{}
}
