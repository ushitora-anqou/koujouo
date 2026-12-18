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

// Package notify posts messages to a Discord webhook.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Discord webhook posting parameters. The retry follows design.md
// section 1.5: three attempts with exponential backoff on 429 and 5xx.
const (
	notifyAttempts       = 3
	notifyBackoffBase    = 1 * time.Second
	notifyUsername       = "Factorio"
	notifyRequestTimeout = 10 * time.Second
)

// Notifier posts messages to Discord webhooks. A nil Notifier or an
// empty URL list disables notifications.
type Notifier struct {
	client      *http.Client
	webhookURLs []string
	backoff     time.Duration
}

// New returns a Notifier for the webhook URLs, or nil when no URL is
// set. Empty URLs and duplicates are ignored, keeping the order of the
// first occurrence.
func New(webhookURLs []string, client *http.Client) *Notifier {
	unique := make([]string, 0, len(webhookURLs))

	for _, webhookURL := range webhookURLs {
		if webhookURL == "" || slices.Contains(unique, webhookURL) {
			continue
		}

		unique = append(unique, webhookURL)
	}

	if len(unique) == 0 {
		return nil
	}

	return &Notifier{
		client:      client,
		webhookURLs: unique,
		backoff:     notifyBackoffBase,
	}
}

// webhookBody is the JSON body of a Discord webhook post.
type webhookBody struct {
	Content  string `json:"content"`
	Username string `json:"username"`
}

// Send posts content to every webhook concurrently, retrying each on 429
// and 5xx. A failure of one webhook does not stop the others; the
// failures are returned together.
func (n *Notifier) Send(ctx context.Context, content string) error {
	if n == nil {
		return nil
	}

	encoded, err := json.Marshal(webhookBody{Content: content, Username: notifyUsername})
	if err != nil {
		return fmt.Errorf("could not encode the notification body: %w", err)
	}

	if len(n.webhookURLs) == 1 {
		return n.sendTo(ctx, n.webhookURLs[0], encoded)
	}

	errs := make([]error, len(n.webhookURLs))

	var sender sync.WaitGroup

	for index, webhookURL := range n.webhookURLs {
		sender.Go(func() {
			err := n.sendTo(ctx, webhookURL, encoded)
			if err != nil {
				errs[index] = fmt.Errorf("webhook %d: %w", index+1, err)
			}
		})
	}

	sender.Wait()

	return errors.Join(errs...)
}

// sendTo posts the encoded message to one webhook, retrying on 429 and
// 5xx.
func (n *Notifier) sendTo(ctx context.Context, webhookURL string, encoded []byte) error {
	var lastErr error

	for attempt := range notifyAttempts {
		if attempt > 0 {
			err := sleepContext(ctx, n.backoff*time.Duration(1<<(attempt-1)))
			if err != nil {
				return err
			}
		}

		lastErr = n.post(ctx, webhookURL, encoded)
		if lastErr == nil {
			return nil
		}

		if _, ok := errors.AsType[*webhookClientError](lastErr); ok {
			return lastErr
		}
	}

	return lastErr
}

// post sends one webhook request and reports whether it failed with a
// retryable status.
func (n *Notifier) post(ctx context.Context, webhookURL string, encoded []byte) error {
	ctx, cancel := context.WithTimeout(ctx, notifyRequestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("could not build the webhook request: %w", err)
	}

	request.Header.Set("Content-Type", "application/json")

	response, err := n.client.Do(request)
	if err != nil {
		return fmt.Errorf("could not post the webhook message: %w", err)
	}

	defer response.Body.Close() //nolint:errcheck // The body of a finished webhook response needs no drain.

	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return nil
	}

	if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("webhook returned %d: %w", response.StatusCode, errWebhookRetryable)
	}

	// Client errors other than 429 never succeed on retry; fail hard
	// wrapped so Send stops retrying.
	return &webhookClientError{status: response.StatusCode}
}

// errWebhookRetryable marks a webhook response worth retrying.
var errWebhookRetryable = errors.New("the webhook response is retryable")

// webhookClientError marks a webhook response that must not be retried.
type webhookClientError struct {
	status int
}

// Error implements the error interface.
func (e *webhookClientError) Error() string {
	return fmt.Sprintf("webhook returned the client error status %d: %s", e.status, errWebhookClient)
}

// errWebhookClient marks a webhook response that fails the delivery.
var errWebhookClient = errors.New("the webhook rejected the message")

// sleepContext sleeps for duration, or returns early when ctx is done.
func sleepContext(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("could not wait before the retry: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}
