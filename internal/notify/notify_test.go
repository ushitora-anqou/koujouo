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

package notify //nolint:testpackage // White-box tests adjust the retry backoff.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const (
	httpStatusNoContent     = http.StatusNoContent
	httpStatusInternalError = http.StatusInternalServerError
	httpStatusNotFound      = http.StatusNotFound
	testBackoff             = time.Millisecond
)

// webhookRequest is one captured webhook post.
type webhookRequest struct {
	body        string
	contentType string
}

// testHTTPClient returns a client without redirects or timeouts that
// would slow the tests down.
func testHTTPClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second}
}

// webhookStatusOf returns the status of the call-th request, repeating
// the last one.
func webhookStatusOf(statuses []int, call int) int {
	status := statuses[len(statuses)-1]
	if call < len(statuses) {
		status = statuses[call]
	}

	return status
}

// newCapturingWebhook serves a Discord-like webhook that answers with
// the given statuses, one per request (the last one repeats), and
// captures the request bodies.
func newCapturingWebhook(t *testing.T, statuses ...int) (*httptest.Server, chan string) {
	t.Helper()

	requests := make(chan string, 16)

	call := 0

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("could not read the webhook request body: %v", err)
		}

		requests <- string(body)

		writer.WriteHeader(webhookStatusOf(statuses, call))

		call++
	}))

	t.Cleanup(server.Close)

	return server, requests
}

// newCapturingWebhookDetailed also captures the content type of the
// requests.
func newCapturingWebhookDetailed(t *testing.T, statuses ...int) (*httptest.Server, chan webhookRequest) {
	t.Helper()

	requests := make(chan webhookRequest, 16)

	call := 0

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("could not read the webhook request body: %v", err)
		}

		requests <- webhookRequest{body: string(body), contentType: request.Header.Get("Content-Type")}

		writer.WriteHeader(webhookStatusOf(statuses, call))

		call++
	}))

	t.Cleanup(server.Close)

	return server, requests
}

// TestNotifierSendPostsBody verifies the request a Discord webhook
// receives: the JSON body with the Factorio username and the JSON
// content type.
func TestNotifierSendPostsBody(t *testing.T) {
	t.Parallel()

	server, requests := newCapturingWebhookDetailed(t, httpStatusNoContent)
	defer closeAndDrain(t, requests)

	notify := New(server.URL, testHTTPClient())
	notify.backoff = testBackoff

	err := notify.Send(t.Context(), "anqou joined the game")
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}

	select {
	case request := <-requests:
		wantBody := `{"content":"anqou joined the game","username":"Factorio"}`
		if request.body != wantBody {
			t.Errorf("request body = %q, want %q", request.body, wantBody)
		}

		if request.contentType != "application/json" {
			t.Errorf("request content type = %q, want %q", request.contentType, "application/json")
		}
	default:
		t.Fatal("the webhook received no request")
	}
}

// TestNotifierSendRetries verifies the retry on a 5xx response.
func TestNotifierSendRetries(t *testing.T) {
	t.Parallel()

	server, requests := newCapturingWebhook(t,
		httpStatusInternalError, httpStatusInternalError, httpStatusNoContent)
	defer closeAndDrain(t, requests)

	notify := New(server.URL, testHTTPClient())
	notify.backoff = testBackoff

	err := notify.Send(t.Context(), "anqou left the game")
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}

	for range 3 {
		assertNotification(t, requests, `{"content":"anqou left the game","username":"Factorio"}`)
	}
}

// TestNotifierSendGivesUp verifies that a webhook answering 4xx (other
// than 429) fails without retries.
func TestNotifierSendGivesUp(t *testing.T) {
	t.Parallel()

	server, requests := newCapturingWebhook(t, httpStatusNotFound)
	defer closeAndDrain(t, requests)

	notify := New(server.URL, testHTTPClient())
	notify.backoff = testBackoff

	err := notify.Send(t.Context(), "hello")
	if err == nil {
		t.Fatal("Send() error = nil, want an error")
	}

	assertNotification(t, requests, `{"content":"hello","username":"Factorio"}`)

	select {
	case extra := <-requests:
		t.Errorf("unexpected retried request %q", extra)
	default:
	}
}

// TestNilNotifierSend verifies that a disabled notifier is a no-op.
func TestNilNotifierSend(t *testing.T) {
	t.Parallel()

	var notify *Notifier

	err := notify.Send(t.Context(), "hello")
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
}

// assertNotification waits for one notification and compares it.
func assertNotification(t *testing.T, requests chan string, want string) {
	t.Helper()

	select {
	case got := <-requests:
		if got != want {
			t.Errorf("notification body = %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("notification %q never arrived", want)
	}
}

// closeAndDrain drains leftover captured requests when the test ends,
// so a blocked server handler cannot outlive it.
func closeAndDrain[T any](t *testing.T, requests chan T) {
	t.Helper()

	t.Cleanup(func() {
		for {
			select {
			case <-requests:
			default:
				return
			}
		}
	})
}
