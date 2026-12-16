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

package agent

import (
	"bufio"
	"context"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/go-logr/logr"
)

// gameEvent is one tagged game event of the Factorio console output, for
// example a chat message, a join or a death. Factorio prints them as
// "<date> <time> [TAG] <body>"; older logs use an elapsed-seconds prefix.
type gameEvent struct {
	tag  string
	body string
}

// Names of the game output streams in the agent log.
const (
	streamStdout = "stdout"
	streamStderr = "stderr"
)

// Buffer and queue sizes of the game output reader. The scanner starts
// with a 64 KiB buffer and accepts lines up to 1 MiB, which covers the
// long lines a mod or a stack trace prints. The notification queue
// decouples the reader from the webhook: a full queue drops the
// notification instead of slowing the reader down.
const (
	gameOutputBufferLength  = 64 * 1024
	gameOutputMaxLineLength = 1024 * 1024
	gameOutputQueueLength   = 64
)

// The game prints its events to stdout as tagged lines. The timestamp
// prefix is optional so a line that starts with the tag also parses;
// ANSI color sequences are stripped before matching because the game may
// color the lines.
var (
	reANSI      = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	reGameEvent = regexp.MustCompile(
		`^(?:(?:(?:\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})|\s*\d+\.\d+)\s+)?\[([A-Z][A-Z0-9-]*)\] (.+)$`)
)

// parseGameEvent extracts the game event of one output line. It reports
// ok == false for every other line.
func parseGameEvent(line string) (gameEvent, bool) {
	line = reANSI.ReplaceAllString(line, "")

	match := reGameEvent.FindStringSubmatch(line)
	if match == nil {
		return gameEvent{tag: "", body: ""}, false
	}

	return gameEvent{tag: match[1], body: match[2]}, true
}

// gameOutputNotification is one Discord message the output reader
// queued for the notification sender.
type gameOutputNotification struct {
	tag     string
	message string
}

// copyGameOutput reads the game output line by line, mirrors it to the
// agent log and forwards tagged game events (chat, joins, leaves,
// deaths and the other chat-like game messages) to the notifier. The
// notifier is looked up for every event, so a configuration that
// changes only the webhook applies to the running game. The function
// returns when the stream ends, which happens when the game process
// exits.
//
// Reading never waits for the webhook and never stops before the end of
// the stream: a game that cannot write to a full output pipe stops
// serving. The notifications therefore go through a queue and a sender
// goroutine of its own.
func copyGameOutput(
	ctx context.Context,
	log logr.Logger,
	reader io.Reader,
	stream string,
	notifier func() *notifier,
) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, gameOutputBufferLength), gameOutputMaxLineLength)

	events := make(chan gameOutputNotification, gameOutputQueueLength)

	var sender sync.WaitGroup

	// The sender drains the queue after the end of the stream too, so
	// the caller can wait for it.
	sender.Go(func() {
		sendGameOutputNotifications(context.WithoutCancel(ctx), log, events, notifier)
	})

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		log.Info("Factorio output", "stream", stream, "line", line)

		event, ok := parseGameEvent(line)
		if !ok {
			continue
		}

		select {
		case events <- gameOutputNotification{tag: event.tag, message: event.body}:
		default:
			// A slow or broken webhook must not hold the game output,
			// so the reader drops the notification instead.
			log.Info("Dropped a Discord notification", "tag", event.tag, "queue", gameOutputQueueLength)
		}
	}

	err := scanner.Err()
	if err != nil {
		log.Error(err, "Could not read the Factorio output", "stream", stream)
	}

	close(events)

	// The scanner gives up on a line longer than its buffer; the rest
	// of the stream still has to go somewhere, or the game blocks.
	_, err = io.Copy(io.Discard, reader)
	if err != nil {
		log.Error(err, "Could not discard the rest of the Factorio output", "stream", stream)
	}

	sender.Wait()
}

// sendGameOutputNotifications posts the queued game events until the
// queue is closed.
func sendGameOutputNotifications(
	ctx context.Context,
	log logr.Logger,
	events <-chan gameOutputNotification,
	notifier func() *notifier,
) {
	for event := range events {
		err := notifier().Send(ctx, event.message)
		if err != nil {
			log.Error(err, "Could not notify Discord", "tag", event.tag)
		}
	}
}
