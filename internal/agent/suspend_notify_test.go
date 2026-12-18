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
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"

	rpcapi "github.com/ushitora-anqou/koujouo/rpc"
)

// waitForServerResumed waits for the "Server resumed" notification,
// ignoring the other notifications of the test such as the join event of
// the fake game.
func waitForServerResumed(t *testing.T, requests chan string) {
	t.Helper()

	want := discordMessage("Server resumed")
	deadline := time.After(rpcCallDeadline)

	for {
		select {
		case body := <-requests:
			if body == want {
				return
			}
		case <-deadline:
			t.Fatal(`notification "Server resumed" never arrived`)

			return
		}
	}
}

// assertNoDiscordMessage fails when a notification with content arrives
// within the quiet grace period.
func assertNoDiscordMessage(t *testing.T, requests chan string, content string) {
	t.Helper()

	want := discordMessage(content)
	deadline := time.After(quietGracePeriod)

	for {
		select {
		case body := <-requests:
			if body == want {
				t.Errorf("unexpected notification %q", content)
			}
		case <-deadline:
			return
		}
	}
}

// TestAgentStopRPCMarksSuspendedAndResumesWithOneNotification verifies the
// full suspend/resume flow of the agent: the stop RPC records the
// suspension in the state file without posting a suspension message
// itself, and the next agent that starts the game posts "Server resumed"
// once and clears the marker.
func TestAgentStopRPCMarksSuspendedAndResumesWithOneNotification(t *testing.T) {
	t.Parallel()

	webhook, requests := newCapturingWebhook(t, httpStatusNoContent)

	saveDir := t.TempDir()
	cacheDir := t.TempDir()

	plantFakeFactorio(t, cacheDir, testGameVersion)

	options := roundTripOptions(saveDir, cacheDir, nil)
	options.HTTPClient = testHTTPClient()

	client, first := newRPCAgent(t, logr.Discard(), options)

	t.Cleanup(func() { killGame(first) })

	config := roundTripConfig()
	config.DiscordWebhookURL = webhook.URL

	callConfigure(t, client, config)
	waitForReady(t, first)

	callStop(t, client)
	callStop(t, client)

	assertPersistedSuspended(t, saveDir, true)

	// The controller sends the suspension notification, not the agent.
	assertNoDiscordMessage(t, requests, "Server suspended")

	t.Log("resuming the game with a new agent on the same volumes")

	second, err := New(logr.Discard(), options)
	if err != nil {
		t.Fatalf("could not create the resumed agent: %v", err)
	}

	t.Cleanup(func() { killGame(second) })

	second.Resume(t.Context())
	waitForPhase(t, second, rpcapi.Phase_running)

	waitForServerResumed(t, requests)
	assertNoDiscordMessage(t, requests, "Server resumed")

	assertPersistedSuspended(t, saveDir, false)
}

// TestAgentResumeNotifiesEveryWebhook verifies that the resume notification
// is posted to every configured Discord webhook.
func TestAgentResumeNotifiesEveryWebhook(t *testing.T) {
	t.Parallel()

	first, firstRequests := newCapturingWebhook(t, httpStatusNoContent)
	second, secondRequests := newCapturingWebhook(t, httpStatusNoContent)

	saveDir := t.TempDir()
	cacheDir := t.TempDir()

	plantFakeFactorio(t, cacheDir, testGameVersion)

	config := roundTripConfig()
	config.DiscordWebhookURLs = []string{first.URL, second.URL}

	err := saveState(saveDir, &persistedState{Config: config, Suspended: true})
	if err != nil {
		t.Fatalf("could not write the suspended state: %v", err)
	}

	options := roundTripOptions(saveDir, cacheDir, nil)
	options.HTTPClient = testHTTPClient()

	gameAgent, err := New(logr.Discard(), options)
	if err != nil {
		t.Fatalf("could not create the agent: %v", err)
	}

	t.Cleanup(func() { killGame(gameAgent) })

	gameAgent.Resume(t.Context())
	waitForPhase(t, gameAgent, rpcapi.Phase_running)

	waitForServerResumed(t, firstRequests)
	waitForServerResumed(t, secondRequests)

	assertPersistedSuspended(t, saveDir, false)
}

// TestAgentResumeWithoutSuspensionDoesNotNotify verifies that a pod
// restart from a cached state without the suspended marker (for example
// after a crash) starts the game without posting "Server resumed".
func TestAgentResumeWithoutSuspensionDoesNotNotify(t *testing.T) {
	t.Parallel()

	webhook, requests := newCapturingWebhook(t, httpStatusNoContent)

	saveDir := t.TempDir()
	cacheDir := t.TempDir()

	plantFakeFactorio(t, cacheDir, testGameVersion)

	options := roundTripOptions(saveDir, cacheDir, nil)
	options.HTTPClient = testHTTPClient()

	client, first := newRPCAgent(t, logr.Discard(), options)

	t.Cleanup(func() { killGame(first) })

	config := roundTripConfig()
	config.DiscordWebhookURL = webhook.URL

	callConfigure(t, client, config)
	waitForReady(t, first)

	// The game exits on its own, like a crash. The configure wrote the
	// cached state with the suspended marker down.
	crashed := runningGame(first)
	if crashed == nil {
		t.Fatal("the first agent runs no game")
	}

	_ = crashed.Signal(syscall.SIGKILL)
	<-crashed.Exited()

	t.Log("restarting the agent on the same volumes without a suspension")

	second, err := New(logr.Discard(), options)
	if err != nil {
		t.Fatalf("could not create the restarted agent: %v", err)
	}

	t.Cleanup(func() { killGame(second) })

	second.Resume(t.Context())
	waitForPhase(t, second, rpcapi.Phase_running)

	assertNoDiscordMessage(t, requests, "Server resumed")
}

// TestAgentConfigureAfterSuspensionWithoutCachedConfigNotifiesResumed
// verifies that a suspended agent that has no cached configuration still
// remembers the suspension and posts "Server resumed" when the configure
// call starts the game.
func TestAgentConfigureAfterSuspensionWithoutCachedConfigNotifiesResumed(t *testing.T) {
	t.Parallel()

	webhook, requests := newCapturingWebhook(t, httpStatusNoContent)

	saveDir := t.TempDir()
	cacheDir := t.TempDir()

	plantFakeFactorio(t, cacheDir, testGameVersion)

	err := saveState(saveDir, &persistedState{Suspended: true})
	if err != nil {
		t.Fatalf("could not write the suspended state: %v", err)
	}

	options := roundTripOptions(saveDir, cacheDir, nil)
	options.HTTPClient = testHTTPClient()

	client, gameAgent := newRPCAgent(t, logr.Discard(), options)

	t.Cleanup(func() { killGame(gameAgent) })

	gameAgent.Resume(t.Context())

	config := roundTripConfig()
	config.DiscordWebhookURL = webhook.URL

	callConfigure(t, client, config)
	waitForPhase(t, gameAgent, rpcapi.Phase_running)

	waitForServerResumed(t, requests)
	assertNoDiscordMessage(t, requests, "Server resumed")

	assertPersistedSuspended(t, saveDir, false)
}

// TestAgentFailedStartKeepsSuspendedMarker verifies that a game that
// fails to start leaves the suspended marker in place and posts nothing;
// the following successful configure posts "Server resumed" once.
func TestAgentFailedStartKeepsSuspendedMarker(t *testing.T) {
	t.Parallel()

	webhook, requests := newCapturingWebhook(t, httpStatusNoContent)

	failingDownload := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "the download endpoint is unavailable", http.StatusInternalServerError)
	}))
	t.Cleanup(failingDownload.Close)

	saveDir := t.TempDir()
	cacheDir := t.TempDir()

	options := roundTripOptions(saveDir, cacheDir, nil)
	client := testHTTPClient()
	client.Transport = newRewriteTransport(t, failingDownload.URL)
	options.HTTPClient = client

	gameAgent, err := New(logr.Discard(), options)
	if err != nil {
		t.Fatalf("could not create the agent: %v", err)
	}

	t.Cleanup(func() { killGame(gameAgent) })

	err = gameAgent.suspend(t.Context())
	if err != nil {
		t.Fatalf("suspend() error = %v", err)
	}

	config := roundTripConfig()
	config.DiscordWebhookURL = webhook.URL

	err = gameAgent.configure(t.Context(), config)
	if err == nil {
		t.Fatal("configure() error = nil, want the download to fail")
	}

	// The marker was set before this configure and no game started, so
	// the state file keeps the marker and nothing was posted.
	assertPersistedSuspended(t, saveDir, true)
	assertNoDiscordMessage(t, requests, "Server resumed")

	t.Log("starting the game once the binary is available")

	plantFakeFactorio(t, cacheDir, testGameVersion)

	err = gameAgent.configure(t.Context(), config)
	if err != nil {
		t.Fatalf("configure() after the download recovered error = %v", err)
	}

	waitForPhase(t, gameAgent, rpcapi.Phase_running)

	waitForServerResumed(t, requests)
	assertNoDiscordMessage(t, requests, "Server resumed")
	assertPersistedSuspended(t, saveDir, false)
}

// TestAgentResumeNotificationFailureDoesNotFailTheGame verifies that a
// webhook that rejects the resume notification only logs the failure: the
// game still starts and runs.
func TestAgentResumeNotificationFailureDoesNotFailTheGame(t *testing.T) {
	t.Parallel()

	webhook, requests := newCapturingWebhook(t, http.StatusNotFound)

	saveDir := t.TempDir()
	cacheDir := t.TempDir()

	plantFakeFactorio(t, cacheDir, testGameVersion)

	config := roundTripConfig()
	config.DiscordWebhookURL = webhook.URL

	err := saveState(saveDir, &persistedState{Config: config, Suspended: true})
	if err != nil {
		t.Fatalf("could not write the suspended state: %v", err)
	}

	log, sink := newLogSink()

	options := roundTripOptions(saveDir, cacheDir, nil)
	options.HTTPClient = testHTTPClient()

	gameAgent, err := New(log, options)
	if err != nil {
		t.Fatalf("could not create the agent: %v", err)
	}

	t.Cleanup(func() { killGame(gameAgent) })

	gameAgent.Resume(t.Context())
	waitForPhase(t, gameAgent, rpcapi.Phase_running)

	if pid := gamePid(gameAgent); pid <= 0 {
		t.Fatal("the agent runs no game after the failed notification")
	}

	waitForServerResumed(t, requests)
	sink.waitForLog(t, "Could not notify Discord")
	assertPersistedSuspended(t, saveDir, false)
}

// assertPersistedSuspended verifies the suspended marker of the state
// file in saveDir.
func assertPersistedSuspended(t *testing.T, saveDir string, want bool) {
	t.Helper()

	state, err := loadState(saveDir)
	if err != nil {
		t.Fatalf("could not load the persisted state: %v", err)
	}

	if state == nil {
		t.Fatal("the state file is missing")
	}

	if state.Suspended != want {
		t.Errorf("persisted suspended = %v, want %v", state.Suspended, want)
	}
}
