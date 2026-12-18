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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
)

const (
	legacyWebhookURL    = "https://discord.example.com/api/webhooks/legacy"
	configWebhookURLOne = "https://discord.example.com/api/webhooks/1"
	configWebhookURLTwo = "https://discord.example.com/api/webhooks/2"
)

// TestRewriteWriteData verifies the write-data rewrite of the delivered
// config.ini.
func TestRewriteWriteData(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "replaces the existing write-data",
			content: "[path]\nread-data=__PATH__executable__/../../data\nwrite-data=/old\n",
			want:    "[path]\nread-data=__PATH__executable__/../../data\nwrite-data=/var/lib/koujouo\n",
		},
		{
			name:    "appends the key to an existing path section",
			content: "[path]\nread-data=__PATH__executable__/../../data\n",
			want:    "[path]\nread-data=__PATH__executable__/../../data\nwrite-data=/var/lib/koujouo\n",
		},
		{
			name:    "appends the section when missing",
			content: "[other]\nkey=value\n",
			want:    "[other]\nkey=value\n[path]\nwrite-data=/var/lib/koujouo\n",
		},
		{
			name:    "keeps the indentation of the replaced line",
			content: "[path]\n  write-data=/old\n",
			want:    "[path]\n  write-data=/var/lib/koujouo\n",
		},
		{
			name:    "inserts into a path section followed by another section",
			content: "[path]\nread-data=x\n[other]\nkey=v\n",
			want:    "[path]\nread-data=x\nwrite-data=/var/lib/koujouo\n[other]\nkey=v\n",
		},
	}

	for _, test := range tests {
		got := rewriteWriteData(test.content, "/var/lib/koujouo")
		if got != test.want {
			t.Errorf("%s: rewriteWriteData() = %q, want %q", test.name, got, test.want)
		}
	}
}

// TestRewriteWriteDataOtherSections verifies that write-data keys
// outside the [path] section stay untouched.
func TestRewriteWriteDataOtherSections(t *testing.T) {
	t.Parallel()

	content := "[section]\nwrite-data=/keep\n[path]\nwrite-data=/old\n"

	got := rewriteWriteData(content, "/new")

	if !strings.Contains(got, "[section]\nwrite-data=/keep\n") {
		t.Errorf("rewriteWriteData() = %q, want the foreign write-data kept", got)
	}

	if !strings.Contains(got, "write-data=/new\n") {
		t.Errorf("rewriteWriteData() = %q, want the path write-data replaced", got)
	}
}

// TestWriteConfigFilesWritesADefaultConfigIni verifies that a
// configuration without a delivered config.ini still points the game
// write-data at the save directory, so the autosaves land on the save
// volume.
func TestWriteConfigFilesWritesADefaultConfigIni(t *testing.T) {
	t.Parallel()

	saveDir := t.TempDir()

	gameAgent, err := New(logr.Discard(), Options{SaveDir: saveDir, CacheDir: t.TempDir()})
	if err != nil {
		t.Fatalf("could not create the agent: %v", err)
	}

	err = gameAgent.writeConfigFilesLocked(&Config{GameVersion: testGameVersion})
	if err != nil {
		t.Fatalf("writeConfigFilesLocked() error = %v", err)
	}

	written := readFile(t, filepath.Join(saveDir, configFileIniName))

	want := "write-data=" + saveDir + "\n"
	if !strings.Contains(written, want) {
		t.Errorf("written config.ini = %q, want it to hold %q", written, want)
	}
}

// TestWriteConfigFilesKeepsADeliveredConfigIni verifies that the
// default config.ini never replaces the one the controller delivered.
func TestWriteConfigFilesKeepsADeliveredConfigIni(t *testing.T) {
	t.Parallel()

	saveDir := t.TempDir()

	gameAgent, err := New(logr.Discard(), Options{SaveDir: saveDir, CacheDir: t.TempDir()})
	if err != nil {
		t.Fatalf("could not create the agent: %v", err)
	}

	delivered := "[path]\nwrite-data=/old\n[other]\nautosave-interval=5\n"

	config := &Config{
		GameVersion: testGameVersion,
		Files:       []ConfigFile{{Name: configFileIniName, Content: delivered}},
	}

	err = gameAgent.writeConfigFilesLocked(config)
	if err != nil {
		t.Fatalf("writeConfigFilesLocked() error = %v", err)
	}

	written := readFile(t, filepath.Join(saveDir, configFileIniName))

	if !strings.Contains(written, "autosave-interval=5\n") {
		t.Errorf("written config.ini = %q, want the delivered settings kept", written)
	}

	want := "write-data=" + saveDir + "\n"
	if !strings.Contains(written, want) {
		t.Errorf("written config.ini = %q, want it to hold %q", written, want)
	}
}

// TestStateRoundTrip verifies the persisted state file round trip.
func TestStateRoundTrip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	state := &persistedState{
		Config: &Config{
			GameVersion:       testGameVersion,
			Files:             []ConfigFile{{Name: configFileIniName, Content: "[path]\nwrite-data=/var/lib/koujouo\n"}},
			DiscordWebhookURL: "https://discord.example.com/api/webhooks/legacy/test",
			DiscordWebhookURLs: []string{
				"https://discord.example.com/api/webhooks/1/test",
				"https://discord.example.com/api/webhooks/2/test",
			},
			Backup: &BackupSettings{
				EndpointURL:     testBackupEndpointURL,
				Bucket:          "example",
				AccessKeyID:     "key-id",
				IntervalSeconds: 600,
			},
			LeaveTimeoutSeconds: 120,
		},
		RconPort:     55555,
		RconPassword: testRconPassword,
	}

	err := saveState(dir, state)
	if err != nil {
		t.Fatalf("saveState() error = %v", err)
	}

	loaded, err := loadState(dir)
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}

	if !configsEqual(loaded.Config, state.Config) {
		t.Errorf("loadState().Config = %+v, want %+v", loaded.Config, state.Config)
	}

	if loaded.RconPort != state.RconPort || loaded.RconPassword != state.RconPassword {
		t.Errorf("loadState() rcon = (%d, %q), want (%d, %q)",
			loaded.RconPort, loaded.RconPassword, state.RconPort, state.RconPassword)
	}
}

// TestLoadStateReadsLegacyDiscordWebhookURL verifies that a state file
// written before discordWebhookURLs still restores its single webhook.
func TestLoadStateReadsLegacyDiscordWebhookURL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	encoded := `{"config":{"gameVersion":"` + testGameVersion + `","discordWebhookUrl":"` + legacyWebhookURL + `"}}`

	err := os.WriteFile(filepath.Join(dir, stateFileName), []byte(encoded), privateFileMode)
	if err != nil {
		t.Fatalf("could not write the legacy state: %v", err)
	}

	state, err := loadState(dir)
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}

	if state == nil || state.Config == nil {
		t.Fatal("loadState() left the configuration empty")
	}

	if got := state.Config.notificationURLs(); !slices.Equal(got, []string{legacyWebhookURL}) {
		t.Errorf("notificationURLs() = %v, want %v", got, []string{legacyWebhookURL})
	}
}

// TestConfigNotificationURLs verifies that the notification destinations
// combine the legacy single field and the list in order.
func TestConfigNotificationURLs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		config Config
		want   []string
	}{
		{
			name:   "neither field",
			config: Config{GameVersion: testGameVersion},
			want:   []string{},
		},
		{
			name: "legacy single",
			config: Config{
				GameVersion:       testGameVersion,
				DiscordWebhookURL: legacyWebhookURL,
			},
			want: []string{legacyWebhookURL},
		},
		{
			name: "list only",
			config: Config{
				GameVersion:        testGameVersion,
				DiscordWebhookURLs: []string{configWebhookURLOne, configWebhookURLTwo},
			},
			want: []string{configWebhookURLOne, configWebhookURLTwo},
		},
		{
			name: "single and list",
			config: Config{
				GameVersion:        testGameVersion,
				DiscordWebhookURL:  legacyWebhookURL,
				DiscordWebhookURLs: []string{configWebhookURLOne},
			},
			want: []string{legacyWebhookURL, configWebhookURLOne},
		},
	}

	for _, test := range tests {
		got := test.config.notificationURLs()
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: notificationURLs() = %v, want %v", test.name, got, test.want)
		}
	}
}

// TestLoadStateMissing verifies that a missing state file loads as nil.
func TestLoadStateMissing(t *testing.T) {
	t.Parallel()

	loaded, err := loadState(t.TempDir())
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}

	if loaded != nil {
		t.Errorf("loadState() = %+v, want nil", loaded)
	}
}

// TestConfigsEqual verifies the configuration comparison behind the
// configure idempotency.
func TestConfigsEqual(t *testing.T) {
	t.Parallel()

	base := &Config{GameVersion: testGameVersion, LeaveTimeoutSeconds: 60}

	same := &Config{GameVersion: testGameVersion, LeaveTimeoutSeconds: 60}

	otherVersion := &Config{
		GameVersion:         testNewGameVersion,
		LeaveTimeoutSeconds: 60,
	}

	otherFiles := &Config{
		GameVersion:         testGameVersion,
		LeaveTimeoutSeconds: 60,
		Files:               []ConfigFile{{Name: configFileIniName, Content: "x"}},
	}

	otherWebhooks := &Config{
		GameVersion:         testGameVersion,
		LeaveTimeoutSeconds: 60,
		DiscordWebhookURLs:  []string{configWebhookURLOne},
	}

	if !configsEqual(base, same) {
		t.Error("configsEqual(base, same) = false, want true")
	}

	if configsEqual(base, otherVersion) {
		t.Error("configsEqual(base, otherVersion) = true, want false")
	}

	if configsEqual(base, otherFiles) {
		t.Error("configsEqual(base, otherFiles) = true, want false")
	}

	if configsEqual(base, otherWebhooks) {
		t.Error("configsEqual(base, otherWebhooks) = true, want false")
	}
}
