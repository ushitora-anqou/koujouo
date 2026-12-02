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

import "testing"

// TestConfigHashChangesWithRetentionCount verifies that the retention
// count takes part in the configuration hash: without it a changed
// retention count would never reach the agent.
func TestConfigHashChangesWithRetentionCount(t *testing.T) {
	t.Parallel()

	base := agentConfig{
		gameVersion:         "2.1.24",
		files:               nil,
		discordWebhookURL:   "",
		leaveTimeoutSeconds: 60,
		backup: &backupSettings{
			endpointURL:     "https://s3.us-west-00.backblazeb2.com",
			bucket:          "example-bucket",
			accessKeyID:     "access-key",
			secretAccessKey: "secret-key",
			retentionCount:  7,
		},
		downloadUsername: "",
		downloadToken:    "",
	}

	same := base

	baseHash, err := base.configHash()
	if err != nil {
		t.Fatalf("configHash() error = %v", err)
	}

	sameHash, err := same.configHash()
	if err != nil {
		t.Fatalf("configHash() error = %v", err)
	}

	if baseHash != sameHash {
		t.Errorf("configHash() = %q and %q for the same configuration, want one value", baseHash, sameHash)
	}

	changed := base

	changedBackup := *base.backup
	changedBackup.retentionCount = 8
	changed.backup = &changedBackup

	changedHash, err := changed.configHash()
	if err != nil {
		t.Fatalf("configHash() error = %v", err)
	}

	if changedHash == baseHash {
		t.Errorf("configHash() = %q for retentionCount 7 and 8, want a different value", changedHash)
	}
}
