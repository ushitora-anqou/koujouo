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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	koujouoanqounetv1 "github.com/ushitora-anqou/koujouo/api/v1"
)

const (
	testBackupEndpointURL = "https://s3.us-west-00.backblazeb2.com"
	testConfigGameVersion = "2.1.24"
	testWebhookURLOne     = "https://discord.example.com/webhook/one"
	testWebhookURLTwo     = "https://discord.example.com/webhook/two"
)

// TestConfigHashChangesWithRetentionCount verifies that the retention
// count takes part in the configuration hash: without it a changed
// retention count would never reach the agent.
func TestConfigHashChangesWithRetentionCount(t *testing.T) {
	t.Parallel()

	base := agentConfig{
		gameVersion:         testConfigGameVersion,
		files:               nil,
		discordWebhookURLs:  nil,
		leaveTimeoutSeconds: 60,
		backup: &backupSettings{
			endpointURL:     testBackupEndpointURL,
			bucket:          "example-bucket",
			accessKeyID:     "access-key",
			secretAccessKey: "secret-key",
			retentionCount:  7,
			intervalSeconds: 300,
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

// TestConfigHashChangesWithBackupInterval verifies that the backup interval
// takes part in the configuration hash: without it a changed interval would
// never reach the agent.
func TestConfigHashChangesWithBackupInterval(t *testing.T) {
	t.Parallel()

	base := agentConfig{
		gameVersion:         testConfigGameVersion,
		files:               nil,
		discordWebhookURLs:  nil,
		leaveTimeoutSeconds: 60,
		backup: &backupSettings{
			endpointURL:     testBackupEndpointURL,
			bucket:          "example-bucket",
			accessKeyID:     "access-key",
			secretAccessKey: "secret-key",
			retentionCount:  7,
			intervalSeconds: 300,
		},
		downloadUsername: "",
		downloadToken:    "",
	}

	baseHash, err := base.configHash()
	if err != nil {
		t.Fatalf("configHash() error = %v", err)
	}

	changed := base

	changedBackup := *base.backup
	changedBackup.intervalSeconds = 600
	changed.backup = &changedBackup

	changedHash, err := changed.configHash()
	if err != nil {
		t.Fatalf("configHash() error = %v", err)
	}

	if changedHash == baseHash {
		t.Errorf("configHash() = %q for intervalSeconds 300 and 600, want a different value", changedHash)
	}
}

// TestConfigHashChangesWithDiscordWebhookURLs verifies that the Discord
// webhook URLs take part in the configuration hash: without them a
// changed destination would never reach the agent.
func TestConfigHashChangesWithDiscordWebhookURLs(t *testing.T) {
	t.Parallel()

	base := agentConfig{
		gameVersion:         testConfigGameVersion,
		files:               nil,
		discordWebhookURLs:  []string{testWebhookURLOne},
		leaveTimeoutSeconds: 60,
		backup:              nil,
		downloadUsername:    "",
		downloadToken:       "",
	}

	baseHash, err := base.configHash()
	if err != nil {
		t.Fatalf("configHash() error = %v", err)
	}

	changed := base
	changed.discordWebhookURLs = []string{testWebhookURLOne, testWebhookURLTwo}

	changedHash, err := changed.configHash()
	if err != nil {
		t.Fatalf("configHash() error = %v", err)
	}

	if changedHash == baseHash {
		t.Errorf("configHash() = %q for one and two webhook URLs, want a different value", changedHash)
	}
}

// TestResolveDiscordWebhookURLsCombinesSingleAndList verifies the order
// and normalization of the resolved webhook URLs.
func TestResolveDiscordWebhookURLsCombinesSingleAndList(t *testing.T) {
	t.Parallel()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "webhooks", Namespace: "ns"},
		Data: map[string][]byte{
			"single": []byte(testWebhookURLOne),
			"same":   []byte(testWebhookURLOne),
			"second": []byte(testWebhookURLTwo),
			"empty":  []byte(""),
		},
	}

	scheme := runtime.NewScheme()

	err := corev1.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("could not register the core scheme: %v", err)
	}

	reconciler := &FactorioServerReconciler{
		APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build(),
	}
	selector := func(key string) *corev1.SecretKeySelector {
		return &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "webhooks"},
			Key:                  key,
		}
	}
	server := &koujouoanqounetv1.FactorioServer{
		ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns"},
		Spec: koujouoanqounetv1.FactorioServerSpec{
			SavePersistentVolumeClaimName: "saves",
			Notification: &koujouoanqounetv1.NotificationSpec{
				DiscordWebhookURL: selector("single"),
				DiscordWebhookURLs: []corev1.SecretKeySelector{
					*selector("same"), *selector("second"), *selector("empty"),
				},
			},
		},
	}

	urls, err := reconciler.resolveDiscordWebhookURLs(t.Context(), server)
	if err != nil {
		t.Fatalf("resolveDiscordWebhookURLs() error = %v", err)
	}

	want := []string{testWebhookURLOne, testWebhookURLTwo}
	if !slices.Equal(urls, want) {
		t.Errorf("resolveDiscordWebhookURLs() = %v, want %v", urls, want)
	}
}

// TestAppendBackupDefaultsTheInterval verifies that a FactorioServer without
// a backup interval gets the default of 5 minutes.
func TestAppendBackupDefaultsTheInterval(t *testing.T) {
	t.Parallel()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s3", Namespace: "ns"},
		Data: map[string][]byte{
			"accessKeyId":     []byte("key-id"),
			"secretAccessKey": []byte("secret-key"),
		},
	}

	scheme := runtime.NewScheme()

	err := corev1.AddToScheme(scheme)
	if err != nil {
		t.Fatalf("could not register the core scheme: %v", err)
	}

	reconciler := &FactorioServerReconciler{
		APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build(),
	}

	config := &agentConfig{
		gameVersion:         "",
		files:               nil,
		discordWebhookURLs:  nil,
		leaveTimeoutSeconds: defaultLeaveTimeoutSeconds,
		backup:              nil,
		downloadUsername:    "",
		downloadToken:       "",
	}

	err = reconciler.appendBackup(t.Context(), backupTestServer("s3"), config)
	if err != nil {
		t.Fatalf("appendBackup() error = %v", err)
	}

	if config.backup == nil {
		t.Fatal("appendBackup() left backups disabled")
	}

	if config.backup.intervalSeconds != defaultBackupIntervalSeconds {
		t.Errorf("intervalSeconds = %d, want %d", config.backup.intervalSeconds, defaultBackupIntervalSeconds)
	}
}

// backupTestServer returns a FactorioServer whose backup credentials come
// from the named Secret and whose interval is unset.
func backupTestServer(secretName string) *koujouoanqounetv1.FactorioServer {
	return &koujouoanqounetv1.FactorioServer{
		ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns"},
		Spec: koujouoanqounetv1.FactorioServerSpec{
			GameVersion:                   "",
			SavePersistentVolumeClaimName: "saves",
			Suspend:                       false,
			LeaveTimeoutSeconds:           nil,
			Agent:                         nil,
			GameConfig:                    nil,
			Notification:                  nil,
			Backup: &koujouoanqounetv1.BackupSpec{
				EndpointURL: testBackupEndpointURL,
				Bucket:      "bucket",
				Credentials: &koujouoanqounetv1.S3Credentials{
					AccessKeyID: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
						Key:                  "accessKeyId",
					},
					SecretAccessKey: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
						Key:                  "secretAccessKey",
					},
				},
				RetentionCount:  nil,
				IntervalSeconds: nil,
			},
			DownloadCredentials: nil,
		},
	}
}
