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

package agent //nolint:testpackage // White-box tests exercise the agent internals.

import (
	"errors"
	"slices"
	"testing"
)

// Fixtures of the game command line tests.
const (
	testBinary        = "/var/lib/koujouo/cache/factorio-2.1.24/bin/x64/factorio"
	testWhitelistPath = "/var/lib/koujouo/server-whitelist.json"
	testRconBind      = "127.0.0.1:55555"

	// The architectures and their builds of the game layout tests.
	testArchAMD64  = "amd64"
	testArchARM64  = "arm64"
	testBuildAMD64 = "linux64"
	testBuildARM64 = "linux-arm64"
)

// baseStartParams returns the run parameters the cases mutate.
func baseStartParams() startParams {
	return startParams{
		binary:        testBinary,
		configPath:    testConfigPath,
		savePath:      testSavePath,
		whitelistPath: "",
		rconPort:      rconDefaultPort,
		rconPassword:  testRconPassword,
		create:        false,
	}
}

// TestFactorioArgsStartServer verifies the serving command line with
// and without a server whitelist.
func TestFactorioArgsStartServer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		whitelistPath string
		want          []string
	}{
		{
			name:          "without a whitelist",
			whitelistPath: "",
			want: []string{
				"-c", testConfigPath,
				"--start-server", testSavePath,
				"--rcon-bind", testRconBind,
				"--rcon-password", testRconPassword,
			},
		},
		{
			name:          "with a whitelist",
			whitelistPath: testWhitelistPath,
			want: []string{
				"-c", testConfigPath,
				"--use-server-whitelist",
				"--server-whitelist", testWhitelistPath,
				"--start-server", testSavePath,
				"--rcon-bind", testRconBind,
				"--rcon-password", testRconPassword,
			},
		},
	}

	for _, test := range tests {
		params := baseStartParams()
		params.whitelistPath = test.whitelistPath

		got := factorioArgs(params)
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: factorioArgs() = %v, want %v", test.name, got, test.want)
		}
	}
}

// TestFactorioArgsCreate verifies that a create run omits the RCON
// arguments.
func TestFactorioArgsCreate(t *testing.T) {
	t.Parallel()

	params := baseStartParams()
	params.create = true

	want := []string{"-c", testConfigPath, "--create", testSavePath}

	got := factorioArgs(params)
	if !slices.Equal(got, want) {
		t.Errorf("factorioArgs() = %v, want %v", got, want)
	}
}

// TestGameBinaryPath verifies the binary path layout of a version, per
// architecture.
func TestGameBinaryPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		layout gameLayout
		want   string
	}{
		{
			name:   testArchAMD64,
			layout: mustGameLayout(t, testArchAMD64),
			want:   "/var/lib/koujouo/cache/factorio-2.1.24/bin/x64/factorio",
		},
		{
			name:   testArchARM64,
			layout: mustGameLayout(t, testArchARM64),
			want:   "/var/lib/koujouo/cache/factorio-2.1.24/bin/arm64/factorio",
		},
	}

	for _, test := range tests {
		got := gameBinaryPath(test.layout, "/var/lib/koujouo/cache", testGameVersion)
		if got != test.want {
			t.Errorf("%s: gameBinaryPath() = %q, want %q", test.name, got, test.want)
		}
	}
}

// mustGameLayout returns the layout of arch or stops the test.
func mustGameLayout(t *testing.T, arch string) gameLayout {
	t.Helper()

	layout, err := gameLayoutFor(arch)
	if err != nil {
		t.Fatalf("gameLayoutFor(%q) error = %v", arch, err)
	}

	return layout
}

// TestGameLayouts verifies that every supported architecture names the
// headless build and the binary path Factorio publishes for it, and that
// an unsupported architecture is an error.
func TestGameLayouts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		arch     string
		download string
		binary   string
	}{
		{arch: testArchAMD64, download: testBuildAMD64, binary: "bin/x64/factorio"},
		{arch: testArchARM64, download: testBuildARM64, binary: "bin/arm64/factorio"},
	}

	for _, test := range tests {
		layout := mustGameLayout(t, test.arch)

		if layout.download != test.download {
			t.Errorf("gameLayoutFor(%q).download = %q, want %q", test.arch, layout.download, test.download)
		}

		if layout.binary != test.binary {
			t.Errorf("gameLayoutFor(%q).binary = %q, want %q", test.arch, layout.binary, test.binary)
		}
	}

	_, err := gameLayoutFor("riscv64")
	if !errors.Is(err, errUnsupportedArch) {
		t.Errorf("gameLayoutFor(\"riscv64\") error = %v, want errUnsupportedArch", err)
	}

	layout, err := currentGameLayout()
	if err != nil {
		t.Fatalf("currentGameLayout() error = %v", err)
	}

	if !slices.Contains([]string{"linux64", "linux-arm64"}, layout.download) {
		t.Errorf("currentGameLayout() = %+v, want the build of a supported architecture", layout)
	}
}
