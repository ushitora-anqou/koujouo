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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/go-logr/logr"
)

// Backup parameters. Uploads run at the configured interval (5 minutes
// by default) and once after every graceful stop; backups beyond the
// retention count are deleted after each successful upload. A backup
// whose save file did not change since the last successful upload is
// skipped.
const (
	backupKeyPrefix      = "factorio-map-"
	backupKeyTimeFormat  = "20060102-150405"
	backupStateFileName  = "backup-state.json"
	defaultBackupPeriod  = 5 * time.Minute
	backupRegionFallback = "us-west-00"
	saveFileSuffix       = ".zip"
	tempSaveSuffix       = ".tmp.zip"

	// deleteBatchSize is the maximum number of keys one DeleteObjects
	// request carries, the limit of the S3 API.
	deleteBatchSize = 1000

	// backupTimeout bounds one upload. A save is tens of megabytes and
	// can exceed 100 MB, which a minute does not cover on a slow S3
	// compatible store; a failed upload waits for the next period.
	backupTimeout = 5 * time.Minute
)

// errDeleteFailed wraps the summary of a partially failed delete call.
var errDeleteFailed = errors.New("could not delete the backups")

// errNoSave marks a saves directory without a finished save file.
var errNoSave = errors.New("no finished save file")

// uploader uploads the save file to an S3-compatible bucket and prunes
// the backups beyond the retention count.
type uploader struct {
	client      *s3.Client
	endpointURL string
	bucket      string

	// retentionCount is how many of the newest backups stay in the
	// bucket. Zero keeps every backup.
	retentionCount int32
}

// saveFingerprint identifies the content state of one save file.
type saveFingerprint struct {
	Name             string `json:"name"`
	ModifiedUnixNano int64  `json:"modifiedUnixNano"`
	Size             int64  `json:"size"`
}

// backupState is persisted on the save volume, so the decision to skip
// an unchanged save survives a pod restart or an agent upgrade.
type backupState struct {
	EndpointURL string           `json:"endpointUrl,omitempty"`
	Bucket      string           `json:"bucket,omitempty"`
	Save        *saveFingerprint `json:"save,omitempty"`
}

// matches reports whether state recorded a successful upload of the save
// file with fingerprint to the destination of u.
func (s *backupState) matches(u *uploader, fingerprint saveFingerprint) bool {
	return s != nil && s.Save != nil &&
		s.EndpointURL == u.endpointURL && s.Bucket == u.bucket &&
		*s.Save == fingerprint
}

// fingerprintOf returns the fingerprint of an opened save file.
func fingerprintOf(info os.FileInfo) saveFingerprint {
	return saveFingerprint{
		Name:             info.Name(),
		ModifiedUnixNano: info.ModTime().UnixNano(),
		Size:             info.Size(),
	}
}

// newUploader builds the S3 client for the backup settings. Path-style
// addressing and the static credentials cover Backblaze B2 and other
// S3-compatible stores.
func newUploader(ctx context.Context, settings *BackupSettings) (*uploader, error) {
	config, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(settings.AccessKeyID, settings.SecretAccessKey, ""),
		),
		awsconfig.WithRegion(regionFromEndpointURL(settings.EndpointURL)),
	)
	if err != nil {
		return nil, fmt.Errorf("could not load the S3 client configuration: %w", err)
	}

	client := s3.NewFromConfig(config, func(options *s3.Options) {
		options.BaseEndpoint = aws.String(settings.EndpointURL)
		options.UsePathStyle = true
	})

	return &uploader{
		client:         client,
		endpointURL:    settings.EndpointURL,
		bucket:         settings.Bucket,
		retentionCount: settings.RetentionCount,
	}, nil
}

// upload stores path under key.
func (u *uploader) upload(ctx context.Context, log logr.Logger, path, key string) error {
	file, err := os.Open(path) //nolint:gosec // The path is built by the agent itself.
	if err != nil {
		return fmt.Errorf("could not open the save file %s: %w", path, err)
	}

	defer file.Close() //nolint:errcheck // Read-only, nothing to flush.

	return u.uploadFile(ctx, log, file, path, key)
}

// uploadFile stores an open save file under key.
func (u *uploader) uploadFile(ctx context.Context, log logr.Logger, file *os.File, path, key string) error {
	input := &s3.PutObjectInput{ //nolint:exhaustruct_v5 // Only the object destination and body matter.
		Bucket: aws.String(u.bucket),
		Key:    aws.String(key),
		Body:   file,
	}

	_, err := u.client.PutObject(ctx, input)
	if err != nil {
		return fmt.Errorf("could not upload %s to %s: %w", key, u.bucket, err)
	}

	log.Info("Uploaded the save file", "path", path, "bucket", u.bucket, "key", key)

	return nil
}

// backupKey returns the object key of a save upload at t, for example
// factorio-map-20261123-131000.zip.
func backupKey(t time.Time) string {
	return backupKeyPrefix + t.UTC().Format(backupKeyTimeFormat) + ".zip"
}

// isBackupKey reports whether key is one of the object keys this agent
// wrote, so a prune never deletes a foreign object that shares the
// prefix. The key layout is fixed width, which makes the lexical order
// of the keys the order of the uploads.
func isBackupKey(key string) bool {
	rest, hasPrefix := strings.CutPrefix(key, backupKeyPrefix)
	if !hasPrefix {
		return false
	}

	stamp, hasSuffix := strings.CutSuffix(rest, ".zip")
	if !hasSuffix {
		return false
	}

	_, err := time.Parse(backupKeyTimeFormat, stamp)

	return err == nil
}

// prune deletes the backups beyond the retention count, keeping the
// newest ones. current is the key just uploaded: it is never deleted,
// so an empty or stale listing can never remove the newest save.
func (u *uploader) prune(ctx context.Context, log logr.Logger, current string) error {
	if u.retentionCount <= 0 {
		return nil
	}

	keys, err := u.listBackupKeys(ctx)
	if err != nil {
		return err
	}

	slices.Sort(keys)

	keep := 0

	stale := make([]string, 0, len(keys))

	for _, key := range slices.Backward(keys) {
		if keep < int(u.retentionCount) || key == current {
			keep++

			continue
		}

		stale = append(stale, key)
	}

	if len(stale) == 0 {
		log.Info("Kept every backup", "count", keep, "retentionCount", u.retentionCount)

		return nil
	}

	err = u.deleteKeys(ctx, stale)
	if err != nil {
		return err
	}

	log.Info("Deleted the old backups", "deleted", len(stale), "kept", keep, "retentionCount", u.retentionCount)

	return nil
}

// listBackupKeys returns every object key below the backup prefix.
func (u *uploader) listBackupKeys(ctx context.Context) ([]string, error) {
	input := &s3.ListObjectsV2Input{ //nolint:exhaustruct_v5 // Only the bucket and prefix matter.
		Bucket: aws.String(u.bucket),
		Prefix: aws.String(backupKeyPrefix),
	}

	paginator := s3.NewListObjectsV2Paginator(u.client, input)

	keys := []string{}

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("could not list the backups of %s: %w", u.bucket, err)
		}

		for _, object := range page.Contents {
			if object.Key != nil && isBackupKey(*object.Key) {
				keys = append(keys, *object.Key)
			}
		}
	}

	return keys, nil
}

// deleteKeys deletes keys in batches of deleteBatchSize.
func (u *uploader) deleteKeys(ctx context.Context, keys []string) error {
	for start := 0; start < len(keys); start += deleteBatchSize {
		end := min(start+deleteBatchSize, len(keys))

		objects := make([]types.ObjectIdentifier, 0, end-start)

		for _, key := range keys[start:end] {
			objects = append(objects, types.ObjectIdentifier{ //nolint:exhaustruct_v5 // A delete needs the key only.
				Key: aws.String(key),
			})
		}

		input := &s3.DeleteObjectsInput{ //nolint:exhaustruct_v5 // Only the bucket and the keys matter.
			Bucket: aws.String(u.bucket),
			Delete: &types.Delete{Objects: objects, Quiet: aws.Bool(true)},
		}

		output, err := u.client.DeleteObjects(ctx, input)
		if err != nil {
			return fmt.Errorf("could not delete %d backups of %s: %w", len(objects), u.bucket, err)
		}

		if len(output.Errors) > 0 {
			return fmt.Errorf("could not delete %d of %d backups of %s: %w",
				len(output.Errors), len(objects), u.bucket, deleteError(output.Errors))
		}
	}

	return nil
}

// deleteError summarizes the errors of one DeleteObjects response in a
// static error, so callers can compare it.
func deleteError(errors []types.Error) error {
	key, message := "?", "no message"

	if errors[0].Key != nil {
		key = *errors[0].Key
	}

	if errors[0].Message != nil {
		message = *errors[0].Message
	}

	return fmt.Errorf("%w: key %s: %s", errDeleteFailed, key, message)
}

// regionFromEndpointURL derives the SigV4 region from an S3 endpoint
// host such as s3.us-west-00.backblazeb2.com. S3-compatible stores
// accept any region, so unparseable hosts fall back to a placeholder.
func regionFromEndpointURL(endpointURL string) string {
	parsed, err := url.Parse(endpointURL)
	if err != nil {
		return backupRegionFallback
	}

	host := parsed.Hostname()
	labels := strings.Split(host, ".")

	if len(labels) >= 3 && labels[0] == "s3" {
		return labels[1]
	}

	return backupRegionFallback
}

// backupLoop uploads the save file once and then every backup interval,
// until the context ends.
func (a *Agent) backupLoop(ctx context.Context) {
	a.backupOnce(ctx)

	for {
		_, period := a.currentBackup()

		timer := time.NewTimer(period)

		select {
		case <-ctx.Done():
			timer.Stop()

			return
		case <-a.backupChanged:
			timer.Stop()
		case <-timer.C:
			a.backupOnce(ctx)
		}
	}
}

// backupOnce uploads the newest save file when it changed since the last
// successful upload, and then prunes the backups beyond the retention
// count. It does nothing while backups are disabled.
func (a *Agent) backupOnce(ctx context.Context) {
	a.backupMu.Lock()
	defer a.backupMu.Unlock()

	upload := a.currentUploader()
	if upload == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, backupTimeout)
	defer cancel()

	path, err := latestSave(a.savesDir())
	if err != nil {
		a.log.Error(err, "Could not find the save file for the backup")

		return
	}

	file, err := os.Open(path) //nolint:gosec // The path is built by the agent itself.
	if err != nil {
		a.log.Error(err, "Could not open the save file for the backup", "path", path)

		return
	}

	defer file.Close() //nolint:errcheck // Read-only, nothing to flush.

	info, err := file.Stat()
	if err != nil {
		a.log.Error(err, "Could not stat the save file for the backup", "path", path)

		return
	}

	fingerprint := fingerprintOf(info)

	state, err := loadBackupState(a.saveDir)
	if err != nil {
		a.log.Error(err, "Could not load the backup state")
	}

	if state.matches(upload, fingerprint) {
		a.log.Info("Skipped the backup because the save file is unchanged", "path", path)

		return
	}

	a.uploadBackup(ctx, upload, file, path, fingerprint)
}

// uploadBackup uploads the opened save file, records its fingerprint and
// prunes the backups beyond the retention count.
func (a *Agent) uploadBackup(
	ctx context.Context,
	upload *uploader,
	file *os.File,
	path string,
	fingerprint saveFingerprint,
) {
	key := backupKey(a.now())

	err := upload.uploadFile(ctx, a.log, file, path, key)
	if err != nil {
		a.log.Error(err, "Could not upload the save file")

		return
	}

	err = saveBackupState(a.saveDir, &backupState{
		EndpointURL: upload.endpointURL,
		Bucket:      upload.bucket,
		Save:        &fingerprint,
	})
	if err != nil {
		a.log.Error(err, "Could not save the backup state")
	}

	// A failed prune keeps the upload: the next upload retries it.
	err = upload.prune(ctx, a.log, key)
	if err != nil {
		a.log.Error(err, "Could not delete the old backups")
	}
}

// loadBackupState reads the backup state from dir. It returns nil when no
// state file exists.
func loadBackupState(dir string) (*backupState, error) {
	stateFile := filepath.Join(dir, backupStateFileName)

	encoded, err := os.ReadFile(stateFile) //nolint:gosec // The path is built by the agent itself.
	if os.IsNotExist(err) {
		return nil, nil //nolint:nilnil // No state means the next backup uploads.
	}

	if err != nil {
		return nil, fmt.Errorf("could not read the backup state: %w", err)
	}

	state := &backupState{} //nolint:exhaustruct_v5 // Filled by unmarshal.

	err = json.Unmarshal(encoded, state)
	if err != nil {
		return nil, fmt.Errorf("could not decode the backup state: %w", err)
	}

	return state, nil
}

// saveBackupState writes the backup state into dir atomically.
func saveBackupState(dir string, state *backupState) error {
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("could not encode the backup state: %w", err)
	}

	err = writeFileSync(filepath.Join(dir, backupStateFileName), encoded)
	if err != nil {
		return fmt.Errorf("could not write the backup state: %w", err)
	}

	return nil
}

// latestSave returns the newest finished save file of the saves
// directory. Factorio rotates its autosaves next to the save the server
// was started with, so the newest finished file holds the latest world
// state; an unfinished temporary save is never uploaded.
func latestSave(savesDir string) (string, error) {
	entries, err := os.ReadDir(savesDir)
	if err != nil {
		return "", fmt.Errorf("could not list the saves directory %s: %w", savesDir, err)
	}

	newest := ""

	var newestTime time.Time

	for _, entry := range entries {
		if entry.IsDir() || !isFinishedSave(entry.Name()) {
			continue
		}

		info, infoErr := entry.Info()
		if infoErr != nil {
			return "", fmt.Errorf("could not inspect the save file %s: %w", entry.Name(), infoErr)
		}

		if newest == "" || info.ModTime().After(newestTime) {
			newest = filepath.Join(savesDir, entry.Name())
			newestTime = info.ModTime()
		}
	}

	if newest == "" {
		return "", fmt.Errorf("could not find a save file in %s: %w", savesDir, errNoSave)
	}

	return newest, nil
}

// isFinishedSave reports whether name is a complete save file.
func isFinishedSave(name string) bool {
	return strings.HasSuffix(name, saveFileSuffix) && !strings.HasSuffix(name, tempSaveSuffix)
}
