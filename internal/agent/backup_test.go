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
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

// Fixtures of the backup tests.
const (
	// backupBucket and the keys are the static credentials of the fake
	// S3 endpoint.
	backupBucket     = "example-bucket"
	backupAccessKey  = "test-access-key"
	backupSecretKey  = "test-secret-key"
	testSaveContent  = "save-bytes"
	oldSaveContent   = "an older world"
	finishedSaveName = "_autosave1.zip"

	// testBackupEndpointURL is the S3 endpoint of the fixture backup
	// settings.
	testBackupEndpointURL = "https://s3.us-west-00.backblazeb2.com"

	// temporarySaveName is an unfinished save, never uploaded.
	temporarySaveName = "_autosave2.tmp.zip"

	// notASaveName is a file next to the saves, never uploaded.
	notASaveName = "map.zip.ready.39"

	// backupWaitDeadline bounds the wait for the background uploads.
	backupWaitDeadline = 5 * time.Second

	// backupTestPeriod keeps the hourly ticker of the backup loop fast,
	// so the loop test does not wait for the production period.
	backupTestPeriod = 10 * time.Millisecond

	// uploadCountAtStart and uploadCountAfterStop are the uploads of a
	// game life cycle.
	uploadCountAtStart   = 1
	uploadCountAfterStop = 2
	autoSaveAge          = 2 * time.Hour
	worldSaveAge         = time.Hour
	futureSaveAge        = time.Minute
	sigV4Prefix          = "AWS4-HMAC-SHA256"
)

// testBackupMoment returns the fixed upload moment of the object key
// tests.
func testBackupMoment() time.Time {
	return time.Date(2026, time.November, 23, 13, 10, 0, 0, time.UTC)
}

// TestBackupKey verifies the object key layout of a save upload.
func TestBackupKey(t *testing.T) {
	t.Parallel()

	got := backupKey(testBackupMoment())
	if want := "factorio-map-20261123-131000.zip"; got != want {
		t.Errorf("backupKey() = %q, want %q", got, want)
	}
}

// TestRegionFromEndpointURL verifies the SigV4 region derivation.
func TestRegionFromEndpointURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		endpointURL string
		want        string
	}{
		{endpointURL: testBackupEndpointURL, want: "us-west-00"},
		{endpointURL: "https://s3.eu-central-00.backblazeb2.com", want: "eu-central-00"},
		{endpointURL: "http://127.0.0.1:9000", want: backupRegionFallback},
		{endpointURL: "https://example.com", want: backupRegionFallback},
	}

	for _, test := range tests {
		if got := regionFromEndpointURL(test.endpointURL); got != test.want {
			t.Errorf("regionFromEndpointURL(%q) = %q, want %q", test.endpointURL, got, test.want)
		}
	}
}

// capturedUpload is one S3 PutObject request.
type capturedUpload struct {
	method        string
	path          string
	authorization string
	body          string
}

// uploadCapture records the requests of the fake S3 endpoint.
type uploadCapture struct {
	mutex    sync.Mutex
	requests []capturedUpload
}

// record stores one captured request.
func (c *uploadCapture) record(request capturedUpload) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	c.requests = append(c.requests, request)
}

// count returns how many requests arrived so far.
func (c *uploadCapture) count() int {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	return len(c.requests)
}

// waitForCount returns the captured requests once count arrived.
func (c *uploadCapture) waitForCount(t *testing.T, count int) []capturedUpload {
	t.Helper()

	deadline := time.Now().Add(backupWaitDeadline)

	for {
		c.mutex.Lock()
		requests := append([]capturedUpload{}, c.requests...)
		c.mutex.Unlock()

		if len(requests) >= count {
			return requests
		}

		if time.Now().After(deadline) {
			t.Fatalf("uploads = %d, want at least %d", len(requests), count)

			return nil
		}

		time.Sleep(5 * time.Millisecond)
	}
}

// newUploadCaptureServer serves an S3 endpoint that records its
// requests.
func newUploadCaptureServer(t *testing.T) (*httptest.Server, *uploadCapture) {
	t.Helper()

	capture := &uploadCapture{}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		content, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("could not read the upload body: %v", err)
		}

		capture.record(capturedUpload{
			method:        request.Method,
			path:          request.URL.Path,
			authorization: request.Header.Get("Authorization"),
			body:          string(content),
		})

		writer.WriteHeader(http.StatusOK)
	}))

	t.Cleanup(server.Close)

	return server, capture
}

// backupSettings returns the backup settings pointing at the fake S3
// endpoint.
func backupSettings(endpointURL string) *BackupSettings {
	return &BackupSettings{
		EndpointURL:     endpointURL,
		Bucket:          backupBucket,
		AccessKeyID:     backupAccessKey,
		SecretAccessKey: backupSecretKey,
	}
}

// assertUploadRequest verifies one captured PutObject request.
func assertUploadRequest(t *testing.T, captured capturedUpload) {
	t.Helper()

	if captured.method != http.MethodPut {
		t.Errorf("upload method = %q, want %q", captured.method, http.MethodPut)
	}

	const pathPrefix = "/" + backupBucket + "/" + backupKeyPrefix

	if !strings.HasPrefix(captured.path, pathPrefix) || !strings.HasSuffix(captured.path, ".zip") {
		t.Errorf("upload path = %q, want a path-style key below %s", captured.path, pathPrefix)
	}

	if !strings.HasPrefix(captured.authorization, sigV4Prefix) {
		t.Errorf("upload authorization = %q, want a SigV4 header", captured.authorization)
	}
}

// TestUploaderUpload verifies the S3 PutObject request: path-style
// addressing, the bucket and key in the path, the SigV4 authorization
// header and the save file as the body.
func TestUploaderUpload(t *testing.T) {
	t.Parallel()

	server, capture := newUploadCaptureServer(t)

	savePath := writeSaveFile(t, t.TempDir(), saveFileName, testSaveContent, time.Now())

	upload, err := newUploader(t.Context(), backupSettings(server.URL))
	if err != nil {
		t.Fatalf("newUploader() error = %v", err)
	}

	key := backupKey(testBackupMoment())

	err = upload.upload(t.Context(), logr.Discard(), savePath, key)
	if err != nil {
		t.Fatalf("upload() error = %v", err)
	}

	captured := capture.waitForCount(t, 1)[0]

	assertUploadRequest(t, captured)

	if want := "/" + backupBucket + "/" + key; captured.path != want {
		t.Errorf("upload path = %q, want %q", captured.path, want)
	}

	if captured.body != testSaveContent {
		t.Errorf("upload body = %q, want %q", captured.body, testSaveContent)
	}
}

// newFailingUploadServer serves an S3 endpoint that answers every request
// with a 500, like an object store that is down or misconfigured. It
// counts the attempts the AWS SDK made.
func newFailingUploadServer(t *testing.T) (*httptest.Server, func() int) {
	t.Helper()

	var (
		mutex    sync.Mutex
		attempts int
	)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		mutex.Lock()
		attempts++
		mutex.Unlock()

		http.Error(writer, "the object store is unavailable", http.StatusInternalServerError)
	}))

	t.Cleanup(server.Close)

	return server, func() int {
		mutex.Lock()
		defer mutex.Unlock()

		return attempts
	}
}

// backupTestDeadline bounds the calls the failure tests wait for, so a
// backup that never returns fails fast.
const backupTestDeadline = 5 * time.Second

// withinDeadline fails the test when call does not return within
// backupTestDeadline.
func withinDeadline(t *testing.T, what string, call func()) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		defer close(done)

		call()
	}()

	select {
	case <-done:
	case <-time.After(backupTestDeadline):
		t.Fatalf("%s did not return within %s", what, backupTestDeadline)
	}
}

// TestAgentBackupOnceSurvivesAFailingUpload verifies the failure path of
// an upload: a save file the S3 endpoint rejects is logged and dropped
// instead of panicking or ending the game lifecycle.
func TestAgentBackupOnceSurvivesAFailingUpload(t *testing.T) {
	t.Parallel()

	server, attempts := newFailingUploadServer(t)

	gameAgent := newBackupTestAgent(t, server.URL)

	writeSaveFile(t, gameAgent.savesDir(), saveFileName, testSaveContent, time.Now())

	withinDeadline(t, "backupOnce", func() { gameAgent.backupOnce(t.Context()) })

	if got := attempts(); got == 0 {
		t.Error("the failing endpoint received no upload attempt")
	}
}

// TestAgentBackupLoopStopsDespiteAFailingUpload verifies that the hourly
// backup loop keeps running through failing uploads and still ends with
// its context, so a broken object store never blocks the shutdown.
func TestAgentBackupLoopStopsDespiteAFailingUpload(t *testing.T) {
	t.Parallel()

	server, attempts := newFailingUploadServer(t)

	gameAgent := newBackupTestAgent(t, server.URL)

	writeSaveFile(t, gameAgent.savesDir(), saveFileName, testSaveContent, time.Now())

	ctx, cancel := context.WithCancel(t.Context())

	loopDone := make(chan struct{})

	go func() {
		defer close(loopDone)

		gameAgent.backupLoop(ctx)
	}()

	// The loop uploads once at the start and then on every tick.
	deadline := time.Now().Add(backupTestDeadline)

	for attempts() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the backup loop made no upload attempt")
		}

		time.Sleep(5 * time.Millisecond)
	}

	cancel()

	select {
	case <-loopDone:
	case <-time.After(backupTestDeadline):
		t.Fatal("backupLoop did not return after its context ended")
	}
}

// TestAgentBackupOnceWithoutASave verifies that a saves directory without
// a finished save file is logged and skipped: nothing is uploaded and the
// call returns.
func TestAgentBackupOnceWithoutASave(t *testing.T) {
	t.Parallel()

	server, capture := newUploadCaptureServer(t)

	gameAgent := newBackupTestAgent(t, server.URL)

	withinDeadline(t, "backupOnce", func() { gameAgent.backupOnce(t.Context()) })

	path, err := latestSave(gameAgent.savesDir())
	if !errors.Is(err, errNoSave) {
		t.Errorf("latestSave() error = %v, want %v", err, errNoSave)
	}

	if path != "" {
		t.Errorf("latestSave() = %q, want no path without a save file", path)
	}

	if uploads := capture.count(); uploads != 0 {
		t.Errorf("uploads = %d, want none without a save file", uploads)
	}
}

// newBackupTestAgent returns an agent on temporary volumes whose backups
// go to endpointURL.
func newBackupTestAgent(t *testing.T, endpointURL string) *Agent {
	t.Helper()

	return newUploaderTestAgent(t, t.TempDir(), endpointURL)
}

// newUploaderTestAgent returns an agent on saveDir whose backups go to
// endpointURL.
func newUploaderTestAgent(t *testing.T, saveDir, endpointURL string) *Agent {
	t.Helper()

	gameAgent, err := New(logr.Discard(), Options{
		SaveDir:      saveDir,
		CacheDir:     t.TempDir(),
		BackupPeriod: backupTestPeriod,
	})
	if err != nil {
		t.Fatalf("could not create the agent: %v", err)
	}

	upload, err := newUploader(t.Context(), backupSettings(endpointURL))
	if err != nil {
		t.Fatalf("newUploader() error = %v", err)
	}

	gameAgent.setUploader(upload, backupTestPeriod)

	return gameAgent
}

// writeSaveFile writes a file below dir with the given modification
// time and returns its path.
func writeSaveFile(t *testing.T, dir, name, content string, modified time.Time) string {
	t.Helper()

	err := os.MkdirAll(dir, directoryFileMode)
	if err != nil {
		t.Fatalf("could not create the directory %s: %v", dir, err)
	}

	path := filepath.Join(dir, name)

	err = os.WriteFile(path, []byte(content), privateFileMode)
	if err != nil {
		t.Fatalf("could not write %s: %v", path, err)
	}

	err = os.Chtimes(path, modified, modified)
	if err != nil {
		t.Fatalf("could not set the modification time of %s: %v", path, err)
	}

	return path
}

// TestLatestSave verifies that the newest finished save file is picked:
// the autosaves sit next to the save the server was started with, and
// an unfinished temporary save is never taken.
func TestLatestSave(t *testing.T) {
	t.Parallel()

	savesDir := t.TempDir()

	_, err := latestSave(savesDir)
	if !errors.Is(err, errNoSave) {
		t.Errorf("latestSave(empty directory) error = %v, want %v", err, errNoSave)
	}

	now := time.Now()

	writeSaveFile(t, savesDir, finishedSaveName, oldSaveContent, now.Add(-autoSaveAge))
	writeSaveFile(t, savesDir, saveFileName, testSaveContent, now.Add(-worldSaveAge))
	writeSaveFile(t, savesDir, temporarySaveName, "half written", now.Add(futureSaveAge))
	writeSaveFile(t, savesDir, notASaveName, "not a save", now.Add(futureSaveAge))

	mkdirErr := os.Mkdir(filepath.Join(savesDir, "factorio-save.zip"), directoryFileMode)
	if mkdirErr != nil {
		t.Fatalf("could not create the directory entry: %v", mkdirErr)
	}

	path, err := latestSave(savesDir)
	if err != nil {
		t.Fatalf("latestSave() error = %v", err)
	}

	if want := filepath.Join(savesDir, saveFileName); path != want {
		t.Errorf("latestSave() = %q, want %q", path, want)
	}

	// A newer autosave becomes the latest world state.
	writeSaveFile(t, savesDir, finishedSaveName, oldSaveContent, now.Add(futureSaveAge))

	path, err = latestSave(savesDir)
	if err != nil {
		t.Fatalf("latestSave() error = %v", err)
	}

	if want := filepath.Join(savesDir, finishedSaveName); path != want {
		t.Errorf("latestSave() with a newer autosave = %q, want %q", path, want)
	}
}

// TestIsBackupKey verifies the object key layout the prune may delete:
// only the agent's own fixed-width keys match.
func TestIsBackupKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		key  string
		want bool
	}{
		{key: "factorio-map-20261123-131000.zip", want: true},
		{key: "factorio-map-20261123-131000.tmp.zip", want: false},
		{key: "factorio-map-not-a-date.zip", want: false},
		{key: "factorio-map-20261123-131000.tar", want: false},
		{key: "factorio-save-20261123-000000.zip", want: false},
		{key: "20261123-131000.zip", want: false},
		{key: "", want: false},
	}

	for _, test := range tests {
		if got := isBackupKey(test.key); got != test.want {
			t.Errorf("isBackupKey(%q) = %v, want %v", test.key, got, test.want)
		}
	}
}

// TestAgentBacksUpTheNewestSave verifies the upload schedule of the
// design: one upload when the game starts and one after the graceful
// stop, both carrying the newest save file.
func TestAgentBacksUpTheNewestSave(t *testing.T) {
	t.Parallel()

	server, capture := newUploadCaptureServer(t)

	saveDir := t.TempDir()

	cacheDir := t.TempDir()

	plantFakeFactorio(t, cacheDir, testGameVersion)

	now := time.Now()

	writeSaveFile(t, filepath.Join(saveDir, "saves"), finishedSaveName, oldSaveContent, now.Add(-autoSaveAge))
	writeSaveFile(t, filepath.Join(saveDir, "saves"), saveFileName, testSaveContent, now.Add(-worldSaveAge))

	config := roundTripConfig()
	config.Backup = backupSettings(server.URL)

	client, gameAgent := newRPCAgent(t, logr.Discard(), roundTripOptions(saveDir, cacheDir, nil))

	t.Cleanup(func() { killGame(gameAgent) })

	callConfigure(t, client, config)

	waitForReady(t, gameAgent)

	// The upload that starts with the game.
	assertUploadRequest(t, capture.waitForCount(t, uploadCountAtStart)[0])

	callStop(t, client)

	// The upload after the graceful stop.
	uploads := capture.waitForCount(t, uploadCountAfterStop)

	for _, upload := range uploads {
		assertUploadRequest(t, upload)

		if upload.body != testSaveContent {
			t.Errorf("upload body = %q, want the newest save %q", upload.body, testSaveContent)
		}
	}
}

// backupStore is an in-memory S3 endpoint with the operations the backup
// uses: PutObject, ListObjectsV2 and DeleteObjects.
type backupStore struct {
	mutex    sync.Mutex
	objects  map[string]string
	uploads  int
	deletes  int
	pageSize int

	// failDelete answers every DeleteObjects request with an
	// AccessDenied, like a credential without s3:DeleteObject.
	failDelete bool
}

// newBackupStoreServer serves store as an S3 endpoint.
func newBackupStoreServer(t *testing.T, store *backupStore) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodPut:
			store.put(t, request)
		case http.MethodGet:
			store.list(t, writer, request)
		case http.MethodPost:
			store.delete(t, writer, request)
		default:
			http.Error(writer, "unsupported method "+request.Method, http.StatusMethodNotAllowed)
		}
	}))

	t.Cleanup(server.Close)

	return server
}

// put stores the body of a PutObject request.
func (s *backupStore) put(t *testing.T, request *http.Request) {
	t.Helper()

	content, err := io.ReadAll(request.Body)
	if err != nil {
		t.Errorf("could not read the upload body: %v", err)
	}

	key := strings.TrimPrefix(request.URL.Path, "/"+backupBucket+"/")

	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.objects[key] = string(content)
	s.uploads++
}

// keys returns the stored keys in lexical order.
func (s *backupStore) keys() []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	keys := make([]string, 0, len(s.objects))

	for key := range s.objects {
		keys = append(keys, key)
	}

	slices.Sort(keys)

	return keys
}

// counts returns the number of uploads and delete requests so far.
func (s *backupStore) counts() (int, int) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	return s.uploads, s.deletes
}

// list answers a ListObjectsV2 request with at most pageSize keys.
func (s *backupStore) list(t *testing.T, writer http.ResponseWriter, request *http.Request) {
	t.Helper()

	s.mutex.Lock()
	defer s.mutex.Unlock()

	prefix := request.URL.Query().Get("prefix")

	keys := make([]string, 0, len(s.objects))

	for key := range s.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}

	slices.Sort(keys)

	start := 0

	if token := request.URL.Query().Get("continuation-token"); token != "" {
		parsed, err := strconv.Atoi(token)
		if err != nil {
			t.Errorf("invalid continuation token %q: %v", token, err)
		}

		start = parsed
	}

	end := min(start+s.pageSize, len(keys))

	result := listBucketResult{
		Prefix:      prefix,
		IsTruncated: end < len(keys),
		NextToken:   strconv.Itoa(end),
		Contents:    make([]listContent, 0, end-start),
	}

	for _, key := range keys[start:end] {
		result.Contents = append(result.Contents, listContent{Key: key})
	}

	writeXML(t, writer, result)
}

// delete answers a DeleteObjects request.
func (s *backupStore) delete(t *testing.T, writer http.ResponseWriter, request *http.Request) {
	t.Helper()

	content, err := io.ReadAll(request.Body)
	if err != nil {
		t.Errorf("could not read the delete body: %v", err)
	}

	body := deleteRequest{}

	err = xml.Unmarshal(content, &body)
	if err != nil {
		t.Errorf("could not parse the delete body: %v", err)
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.deletes++

	if s.failDelete {
		writer.WriteHeader(http.StatusForbidden)
		writeXML(t, writer, s3Error{Code: "AccessDenied", Message: "Access Denied"})

		return
	}

	for _, object := range body.Objects {
		delete(s.objects, object.Key)
	}

	writeXML(t, writer, deleteResult{})
}

// deleteRequest is the XML body of a DeleteObjects request.
type deleteRequest struct {
	XMLName xml.Name           `xml:"Delete"`
	Objects []deleteRequestKey `xml:"Object"`
}

// deleteRequestKey is one Object entry of a DeleteObjects request.
type deleteRequestKey struct {
	Key string `xml:"Key"`
}

// listBucketResult is the XML of a ListObjectsV2 response.
type listBucketResult struct {
	XMLName     xml.Name      `xml:"ListBucketResult"`
	Prefix      string        `xml:"Prefix"`
	IsTruncated bool          `xml:"IsTruncated"`
	NextToken   string        `xml:"NextContinuationToken,omitempty"`
	Contents    []listContent `xml:"Contents"`
}

// listContent is one Contents entry of a ListObjectsV2 response.
type listContent struct {
	Key string `xml:"Key"`
}

// deleteResult is the XML of a DeleteObjects response.
type deleteResult struct {
	XMLName xml.Name `xml:"DeleteResult"`
}

// s3Error is the XML of an S3 error response.
type s3Error struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
}

// writeXML encodes value into the response.
func writeXML(t *testing.T, writer http.ResponseWriter, value any) {
	t.Helper()

	encoded, err := xml.Marshal(value)
	if err != nil {
		t.Errorf("could not encode the XML response: %v", err)
		http.Error(writer, err.Error(), http.StatusInternalServerError)

		return
	}

	writeXMLBytes(t, writer, []byte(xml.Header+string(encoded)))
}

// writeXMLBytes writes an encoded XML body into the response.
func writeXMLBytes(t *testing.T, writer http.ResponseWriter, body []byte) {
	t.Helper()

	writer.Header().Set("Content-Type", "application/xml")

	_, err := writer.Write(body)
	if err != nil {
		t.Errorf("could not write the XML response: %v", err)
	}
}

// newPruneTestUploader returns an uploader of the fake store with the
// given retention count.
func newPruneTestUploader(t *testing.T, endpointURL string, retentionCount int32) *uploader {
	t.Helper()

	settings := backupSettings(endpointURL)
	settings.RetentionCount = retentionCount

	upload, err := newUploader(t.Context(), settings)
	if err != nil {
		t.Fatalf("newUploader() error = %v", err)
	}

	return upload
}

// TestBackupPruneKeepsTheNewestBackups verifies the retention: the
// newest retentionCount backups stay, the older ones are deleted.
func TestBackupPruneKeepsTheNewestBackups(t *testing.T) {
	t.Parallel()

	store := &backupStore{
		mutex:      sync.Mutex{},
		objects:    map[string]string{},
		uploads:    0,
		deletes:    0,
		pageSize:   10,
		failDelete: false,
	}

	server := newBackupStoreServer(t, store)

	moment := testBackupMoment()

	for hours := 5; hours >= 1; hours-- {
		store.objects[backupKey(moment.Add(-time.Duration(hours)*time.Hour))] = testSaveContent
	}

	current := backupKey(moment)

	store.objects[current] = testSaveContent

	upload := newPruneTestUploader(t, server.URL, 3)

	err := upload.prune(t.Context(), logr.Discard(), current)
	if err != nil {
		t.Fatalf("prune() error = %v", err)
	}

	want := []string{
		backupKey(moment.Add(-2 * time.Hour)),
		backupKey(moment.Add(-time.Hour)),
		current,
	}

	if got := store.keys(); !slices.Equal(got, want) {
		t.Errorf("remaining keys = %q, want %q", got, want)
	}
}

// TestBackupPruneDeletesNothingWithoutRetention verifies that an unset
// retention count keeps every backup.
func TestBackupPruneDeletesNothingWithoutRetention(t *testing.T) {
	t.Parallel()

	store := &backupStore{
		mutex:      sync.Mutex{},
		objects:    map[string]string{},
		uploads:    0,
		deletes:    0,
		pageSize:   10,
		failDelete: false,
	}

	server := newBackupStoreServer(t, store)

	moment := testBackupMoment()

	for hours := 3; hours >= 1; hours-- {
		store.objects[backupKey(moment.Add(-time.Duration(hours)*time.Hour))] = testSaveContent
	}

	upload := newPruneTestUploader(t, server.URL, 0)

	err := upload.prune(t.Context(), logr.Discard(), backupKey(moment))
	if err != nil {
		t.Fatalf("prune() error = %v", err)
	}

	if got := len(store.keys()); got != 3 {
		t.Errorf("remaining keys = %d, want 3 without a retention count", got)
	}

	if _, deletes := store.counts(); deletes != 0 {
		t.Errorf("delete requests = %d, want none", deletes)
	}
}

// TestBackupPruneIgnoresForeignKeys verifies that a prune never deletes
// an object that does not carry the agent's key layout, even when it
// shares the prefix.
func TestBackupPruneIgnoresForeignKeys(t *testing.T) {
	t.Parallel()

	store := &backupStore{
		mutex:      sync.Mutex{},
		objects:    map[string]string{},
		uploads:    0,
		deletes:    0,
		pageSize:   10,
		failDelete: false,
	}

	server := newBackupStoreServer(t, store)

	store.objects["factorio-map-not-a-date.zip"] = testSaveContent
	store.objects["factorio-save-20261123-131000.zip"] = testSaveContent
	store.objects["readme.txt"] = testSaveContent

	current := backupKey(testBackupMoment())
	store.objects[current] = testSaveContent

	upload := newPruneTestUploader(t, server.URL, 1)

	err := upload.prune(t.Context(), logr.Discard(), current)
	if err != nil {
		t.Fatalf("prune() error = %v", err)
	}

	for _, key := range []string{"factorio-map-not-a-date.zip", "factorio-save-20261123-131000.zip", "readme.txt"} {
		if _, ok := store.objects[key]; !ok {
			t.Errorf("prune deleted the foreign object %q", key)
		}
	}

	if _, ok := store.objects[current]; !ok {
		t.Errorf("prune deleted the current backup %q", current)
	}
}

// TestBackupPrunePaginates verifies that a prune sees every page of the
// listing, not just the first one.
func TestBackupPrunePaginates(t *testing.T) {
	t.Parallel()

	store := &backupStore{
		mutex:      sync.Mutex{},
		objects:    map[string]string{},
		uploads:    0,
		deletes:    0,
		pageSize:   2,
		failDelete: false,
	}

	server := newBackupStoreServer(t, store)

	moment := testBackupMoment()

	for hours := 6; hours >= 1; hours-- {
		store.objects[backupKey(moment.Add(-time.Duration(hours)*time.Hour))] = testSaveContent
	}

	current := backupKey(moment)

	store.objects[current] = testSaveContent

	upload := newPruneTestUploader(t, server.URL, 3)

	err := upload.prune(t.Context(), logr.Discard(), current)
	if err != nil {
		t.Fatalf("prune() error = %v", err)
	}

	if got := len(store.keys()); got != 3 {
		t.Errorf("remaining keys = %d, want 3 across the pages", got)
	}
}

// TestAgentBackupOnceSurvivesAFailingPrune verifies that a refused
// delete keeps the upload and is retried by the next backup, so a
// credential without s3:DeleteObject never stops the backups.
func TestAgentBackupOnceSurvivesAFailingPrune(t *testing.T) {
	t.Parallel()

	store := &backupStore{
		mutex:      sync.Mutex{},
		objects:    map[string]string{},
		uploads:    0,
		deletes:    0,
		pageSize:   10,
		failDelete: true,
	}

	server := newBackupStoreServer(t, store)

	// Two older backups, so the retention count of one has something to
	// delete even while the delete request is refused.
	moment := testBackupMoment()

	store.objects[backupKey(moment.Add(-2*time.Hour))] = testSaveContent
	store.objects[backupKey(moment.Add(-time.Hour))] = testSaveContent

	gameAgent := newBackupTestAgent(t, server.URL)

	gameAgent.setUploader(newPruneTestUploader(t, server.URL, 1), backupTestPeriod)

	writeSaveFile(t, gameAgent.savesDir(), saveFileName, testSaveContent, time.Now())

	withinDeadline(t, "the first backupOnce", func() { gameAgent.backupOnce(t.Context()) })

	uploads, deletes := store.counts()

	if uploads != 1 {
		t.Errorf("uploads = %d, want 1 despite the refused delete", uploads)
	}

	if deletes != 1 {
		t.Errorf("delete requests = %d, want 1", deletes)
	}

	// A changed save makes the next backup upload and retry the delete.
	writeSaveFile(t, gameAgent.savesDir(), saveFileName, "a newer world", time.Now().Add(time.Minute))

	withinDeadline(t, "the second backupOnce", func() { gameAgent.backupOnce(t.Context()) })

	if _, retried := store.counts(); retried != 2 {
		t.Errorf("delete requests after the second backup = %d, want 2", retried)
	}
}

// TestBackupInterval verifies the interval resolution: the configured
// interval, the default of 5 minutes and the test override.
func TestBackupInterval(t *testing.T) {
	t.Parallel()

	gameAgent, err := New(logr.Discard(), Options{
		SaveDir:  t.TempDir(),
		CacheDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("could not create the agent: %v", err)
	}

	if got := gameAgent.backupInterval(nil); got != defaultBackupPeriod {
		t.Errorf("backupInterval(nil) = %s, want %s", got, defaultBackupPeriod)
	}

	if got := gameAgent.backupInterval(&BackupSettings{IntervalSeconds: 600}); got != 10*time.Minute {
		t.Errorf("backupInterval(600) = %s, want 10m", got)
	}

	override, err := New(logr.Discard(), Options{
		SaveDir:      t.TempDir(),
		CacheDir:     t.TempDir(),
		BackupPeriod: backupTestPeriod,
	})
	if err != nil {
		t.Fatalf("could not create the agent: %v", err)
	}

	if got := override.backupInterval(&BackupSettings{IntervalSeconds: 600}); got != backupTestPeriod {
		t.Errorf("backupInterval with an override = %s, want %s", got, backupTestPeriod)
	}
}

// TestAgentSkipsTheBackupOfAnUnchangedSave verifies that a save file that
// did not change since the last successful upload is skipped, also after
// a restart of the agent, and that a change of the save triggers the next
// upload.
func TestAgentSkipsTheBackupOfAnUnchangedSave(t *testing.T) {
	t.Parallel()

	server, capture := newUploadCaptureServer(t)

	gameAgent := newBackupTestAgent(t, server.URL)

	writeSaveFile(t, gameAgent.savesDir(), saveFileName, testSaveContent, time.Now())

	withinDeadline(t, "the first backupOnce", func() { gameAgent.backupOnce(t.Context()) })

	if got := capture.count(); got != 1 {
		t.Fatalf("uploads = %d, want 1 for the first backup", got)
	}

	withinDeadline(t, "the unchanged backupOnce", func() { gameAgent.backupOnce(t.Context()) })

	if got := capture.count(); got != 1 {
		t.Errorf("uploads = %d, want 1: an unchanged save must be skipped", got)
	}

	// A new agent on the same save volume still knows the fingerprint.
	restarted := newUploaderTestAgent(t, gameAgent.saveDir, server.URL)

	withinDeadline(t, "the backupOnce after a restart", func() { restarted.backupOnce(t.Context()) })

	if got := capture.count(); got != 1 {
		t.Errorf("uploads = %d after a restart, want 1: the fingerprint must survive", got)
	}

	// Same size and mtime, different content size: a rewritten save counts
	// as changed.
	info, err := os.Stat(filepath.Join(gameAgent.savesDir(), saveFileName))
	if err != nil {
		t.Fatalf("could not stat the save file: %v", err)
	}

	writeSaveFile(t, gameAgent.savesDir(), saveFileName, "a newer world", info.ModTime())

	withinDeadline(t, "the backupOnce after a size change", func() { gameAgent.backupOnce(t.Context()) })

	if got := capture.count(); got != 2 {
		t.Errorf("uploads = %d after a size change, want 2", got)
	}

	// A newer mtime with the same content also counts as changed.
	writeSaveFile(t, gameAgent.savesDir(), saveFileName, "a newer world", time.Now().Add(time.Minute))

	withinDeadline(t, "the backupOnce after an mtime change", func() { gameAgent.backupOnce(t.Context()) })

	if got := capture.count(); got != 3 {
		t.Errorf("uploads = %d after an mtime change, want 3", got)
	}
}

// TestAgentBacksUpAfterTheBackupDestinationChanges verifies that a state
// recorded for another bucket never skips the upload of the new one.
func TestAgentBacksUpAfterTheBackupDestinationChanges(t *testing.T) {
	t.Parallel()

	server, capture := newUploadCaptureServer(t)

	gameAgent := newBackupTestAgent(t, server.URL)

	writeSaveFile(t, gameAgent.savesDir(), saveFileName, testSaveContent, time.Now())

	withinDeadline(t, "the first backupOnce", func() { gameAgent.backupOnce(t.Context()) })

	if got := capture.count(); got != 1 {
		t.Fatalf("uploads = %d, want 1 for the first backup", got)
	}

	settings := backupSettings(server.URL)
	settings.Bucket = "another-bucket"

	otherUploader, err := newUploader(t.Context(), settings)
	if err != nil {
		t.Fatalf("newUploader() error = %v", err)
	}

	gameAgent.setUploader(otherUploader, backupTestPeriod)

	withinDeadline(t, "the backupOnce for another bucket", func() { gameAgent.backupOnce(t.Context()) })

	if got := capture.count(); got != 2 {
		t.Errorf("uploads = %d for another bucket, want 2", got)
	}
}

// TestAgentBackupDoesNotRecordAFailedUpload verifies that a failed upload
// leaves no fingerprint, so the next backup retries the same save.
func TestAgentBackupDoesNotRecordAFailedUpload(t *testing.T) {
	t.Parallel()

	failingServer, attempts := newFailingUploadServer(t)

	gameAgent := newBackupTestAgent(t, failingServer.URL)

	writeSaveFile(t, gameAgent.savesDir(), saveFileName, testSaveContent, time.Now())

	withinDeadline(t, "the failing backupOnce", func() { gameAgent.backupOnce(t.Context()) })

	if got := attempts(); got == 0 {
		t.Error("the failing endpoint received no upload attempt")
	}

	state, err := loadBackupState(gameAgent.saveDir)
	if err != nil {
		t.Fatalf("loadBackupState() error = %v", err)
	}

	if state != nil {
		t.Errorf("backup state = %+v, want none after a failed upload", state)
	}

	server, capture := newUploadCaptureServer(t)

	upload, err := newUploader(t.Context(), backupSettings(server.URL))
	if err != nil {
		t.Fatalf("newUploader() error = %v", err)
	}

	gameAgent.setUploader(upload, backupTestPeriod)

	withinDeadline(t, "the backupOnce after the failure", func() { gameAgent.backupOnce(t.Context()) })

	if got := capture.count(); got != 1 {
		t.Errorf("uploads = %d after the failed attempt, want 1", got)
	}
}

// TestBackupStateRoundTrip verifies the persisted backup state: a missing
// file loads as nil and an unreadable one is an error.
func TestBackupStateRoundTrip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	state, err := loadBackupState(dir)
	if err != nil {
		t.Fatalf("loadBackupState() error = %v", err)
	}

	if state != nil {
		t.Errorf("loadBackupState() = %+v, want nil without a state file", state)
	}

	want := &backupState{
		EndpointURL: testBackupEndpointURL,
		Bucket:      backupBucket,
		Save: &saveFingerprint{
			Name:             saveFileName,
			ModifiedUnixNano: 123456789,
			Size:             42,
		},
	}

	err = saveBackupState(dir, want)
	if err != nil {
		t.Fatalf("saveBackupState() error = %v", err)
	}

	loaded, err := loadBackupState(dir)
	if err != nil {
		t.Fatalf("loadBackupState() error = %v", err)
	}

	if loaded == nil || loaded.EndpointURL != want.EndpointURL || loaded.Bucket != want.Bucket ||
		loaded.Save == nil || *loaded.Save != *want.Save {
		t.Errorf("loadBackupState() = %+v, want %+v", loaded, want)
	}
}

// TestBackupStateCorrupt verifies that an unreadable state file is an
// error, so the caller logs it and uploads the save again.
func TestBackupStateCorrupt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.WriteFile(filepath.Join(dir, backupStateFileName), []byte("{"), privateFileMode)
	if err != nil {
		t.Fatalf("could not write the corrupt state: %v", err)
	}

	_, err = loadBackupState(dir)
	if err == nil {
		t.Error("loadBackupState() of a corrupt state succeeded, want an error")
	}
}
