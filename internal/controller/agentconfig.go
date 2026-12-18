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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	koujouoanqounetv1 "github.com/ushitora-anqou/koujouo/api/v1"
	rpcapi "github.com/ushitora-anqou/koujouo/rpc"
)

var errKeyMissing = errors.New("key is missing")

var errTooManyFiles = errors.New("too many files")

var errTooManyWebhookURLs = errors.New("too many Discord webhook URLs")

// errMissingReference marks a spec reference the controller cannot resolve
// yet: the referenced ConfigMap or Secret does not exist, or the selected key
// is missing. The reconcile reports it on the status and retries after the
// retry interval instead of backing off exponentially, so creating or fixing
// the object reaches the agent within seconds.
var errMissingReference = errors.New("missing reference")

const (
	// defaultLeaveTimeoutSeconds is applied when the spec omits it.
	defaultLeaveTimeoutSeconds = 60

	// defaultBackupIntervalSeconds is applied when the spec omits the
	// backup interval.
	defaultBackupIntervalSeconds = 300

	// defaultAgentStatusTimeout bounds a status call. The agent answers it
	// without taking the lifecycle lock, so it is quick; the bound only
	// matters for an agent that stops responding without closing the
	// connection, which would otherwise wait forever.
	defaultAgentStatusTimeout = 30 * time.Second

	// configFileName and serverWhitelistFileName are the file names the
	// agent expects in Config.files.
	configFileName          = "config.ini"
	serverWhitelistFileName = "server-whitelist.json"
)

// agentFile is one file delivered to the agent, for example config.ini.
type agentFile struct {
	name    string
	content string
}

// backupSettings configures the periodic save upload. A nil pointer
// disables backups.
type backupSettings struct {
	endpointURL     string
	bucket          string
	accessKeyID     string
	secretAccessKey string
	retentionCount  int32
	intervalSeconds int32
}

// agentConfig is the full desired state of one agent, assembled from the
// FactorioServer spec and sent verbatim on every configure call.
type agentConfig struct {
	gameVersion         string
	files               []agentFile
	discordWebhookURLs  []string
	leaveTimeoutSeconds int32
	backup              *backupSettings
	downloadUsername    string
	downloadToken       string
}

// hashableAgentConfig fixes the field order of the JSON the configuration
// hash is computed from. It carries every field of agentConfig: a field left
// out would change the configuration without changing the hash, and the
// agent would keep the stale value. The JSON names are internal to the hash;
// only their stability matters.
type hashableAgentConfig struct {
	GameVersion         string          `json:"gameVersion"`
	Files               []hashableFile  `json:"files"`
	DiscordWebhookURLs  []string        `json:"discordWebhookUrls"`
	LeaveTimeoutSeconds int32           `json:"leaveTimeoutSeconds"`
	Backup              *hashableBackup `json:"backup"`
	DownloadUsername    string          `json:"downloadUsername"`
	DownloadToken       string          `json:"downloadToken"`
}

// hashableFile is one delivered file in the hashed configuration. The order
// of the files is the order of agentConfig.files.
type hashableFile struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

// hashableBackup is the backup section of the hashed configuration.
type hashableBackup struct {
	EndpointURL     string `json:"endpointUrl"`
	Bucket          string `json:"bucket"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	RetentionCount  int32  `json:"retentionCount"`
	IntervalSeconds int32  `json:"intervalSeconds"`
}

// configHash returns the hash of the resolved configuration, which the
// controller keeps in status.observedConfigHash. A change of any value a
// configure call carries, including one of a referenced ConfigMap or Secret,
// changes the hash. The hash keeps the secrets themselves out of the status.
func (c *agentConfig) configHash() (string, error) {
	payload := hashableAgentConfig{
		GameVersion:         c.gameVersion,
		Files:               make([]hashableFile, 0, len(c.files)),
		DiscordWebhookURLs:  c.discordWebhookURLs,
		LeaveTimeoutSeconds: c.leaveTimeoutSeconds,
		Backup:              nil,
		DownloadUsername:    c.downloadUsername,
		DownloadToken:       c.downloadToken,
	}

	for _, file := range c.files {
		payload.Files = append(payload.Files, hashableFile{Name: file.name, Content: file.content})
	}

	if c.backup != nil {
		payload.Backup = &hashableBackup{
			EndpointURL:     c.backup.endpointURL,
			Bucket:          c.backup.bucket,
			AccessKeyID:     c.backup.accessKeyID,
			SecretAccessKey: c.backup.secretAccessKey,
			RetentionCount:  c.backup.retentionCount,
			IntervalSeconds: c.backup.intervalSeconds,
		}
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("could not marshal the configuration for its hash: %w", err)
	}

	sum := sha256.Sum256(encoded)

	return hex.EncodeToString(sum[:]), nil
}

// callAgentConfigure sends the full desired state to the agent and waits
// for the return, which the agent issues after the state is applied (on a
// game version change: after drain, download and restart). The call
// carries the RPC token of the server, which the agent verifies before it
// applies anything. While it waits, it polls the agent and reports each
// phase change through onProgress, so a drain or a download of several
// minutes stays visible on the FactorioServer status.
//
// The wait is not bound to the reconcile context: a drain waits for the
// leave timeout, which the user may set past the reconcile timeout of
// controller-runtime. The call still ends when the agent disconnects or
// when the controller shuts down (ctx cancelled); the reconcile then
// returns and the next one finds the agent already configured.
func (r *FactorioServerReconciler) callAgentConfigure(
	ctx context.Context,
	agent rpcapi.Agent,
	config *agentConfig,
	token string,
	onProgress func(reported *agentStatus),
) error {
	future, release := agent.Configure(context.WithoutCancel(ctx), func(params rpcapi.Agent_configure_Params) error {
		return setAgentConfig(params, config, token)
	})
	defer release()

	done := make(chan error, 1)

	go func() {
		_, err := future.Struct()
		if err != nil {
			done <- fmt.Errorf("agent configure call failed: %w", err)

			return
		}

		done <- nil
	}()

	if onProgress == nil {
		return <-done
	}

	return r.awaitConfigure(ctx, agent, done, onProgress)
}

// defaultConfigureProgressInterval is how often the controller polls the
// agent phase while a configure call is in flight.
const defaultConfigureProgressInterval = 2 * time.Second

// awaitConfigure polls the agent status until the configure call returns.
// A failing poll is not fatal: the configure result decides the outcome.
// Status patches go on without a deadline as well, so a long drain is
// reported all the way to its end; only a controller shutdown ends the
// wait early. Each poll is bounded by defaultAgentStatusTimeout, so an
// agent that stops answering costs one poll, not the whole wait.
func (r *FactorioServerReconciler) awaitConfigure(
	ctx context.Context,
	agent rpcapi.Agent,
	done <-chan error,
	onProgress func(reported *agentStatus),
) error {
	waitCtx := context.WithoutCancel(ctx)

	ticker := time.NewTicker(r.configureProgressInterval())
	defer ticker.Stop()

	last := (*agentStatus)(nil)

	for {
		select {
		case err := <-done:
			return err
		case <-waitCtx.Done():
			// Only a controller shutdown lands here; the configure call is
			// bound to the same context and settles with it.
			return <-done
		case <-ticker.C:
		}

		// callAgentStatus bounds the poll itself, so an agent that stopped
		// answering costs one poll, not the wait.
		reported, err := r.callAgentStatus(waitCtx, agent)
		if err != nil || sameAgentPhase(last, reported) {
			continue
		}

		last = reported
		onProgress(reported)
	}
}

// sameAgentPhase reports whether two agent states differ in what the
// status shows during a configure: phase, game version and player count.
func sameAgentPhase(previous, current *agentStatus) bool {
	return previous != nil && previous.phase == current.phase &&
		previous.gameVersion == current.gameVersion &&
		previous.players == current.players
}

// setAgentConfig writes config and the RPC token into the configure call
// parameters. The token is the value of the agent token Secret; the agent
// verifies it before it applies the configuration.
func setAgentConfig(params rpcapi.Agent_configure_Params, config *agentConfig, token string) error {
	err := params.SetToken(token)
	if err != nil {
		return fmt.Errorf("could not set the RPC token: %w", err)
	}

	out, err := params.NewCfg()
	if err != nil {
		return fmt.Errorf("could not allocate the Config struct: %w", err)
	}

	err = out.SetGameVersion(config.gameVersion)
	if err != nil {
		return fmt.Errorf("could not set the game version: %w", err)
	}

	err = writeAgentFiles(out, config.files)
	if err != nil {
		return err
	}

	err = setDiscordWebhooks(out, config.discordWebhookURLs)
	if err != nil {
		return err
	}

	out.SetLeaveTimeoutSeconds(config.leaveTimeoutSeconds)

	if config.backup != nil {
		err = writeBackupSettings(out, config.backup)
		if err != nil {
			return err
		}
	}

	err = out.SetDownloadUsername(config.downloadUsername)
	if err != nil {
		return fmt.Errorf("could not set the download username: %w", err)
	}

	err = out.SetDownloadToken(config.downloadToken)
	if err != nil {
		return fmt.Errorf("could not set the download token: %w", err)
	}

	return nil
}

// writeAgentFiles writes the delivered files into the Config struct.
func writeAgentFiles(out rpcapi.Config, files []agentFile) error {
	count := len(files)
	if count > math.MaxInt32 {
		return fmt.Errorf("too many files: %d: %w", count, errTooManyFiles)
	}

	list, err := out.NewFiles(int32(count))
	if err != nil {
		return fmt.Errorf("could not allocate the file list: %w", err)
	}

	for i, file := range files {
		dst := list.At(i)

		err = dst.SetName(file.name)
		if err != nil {
			return fmt.Errorf("could not set the name of file %s: %w", file.name, err)
		}

		err = dst.SetContent([]byte(file.content))
		if err != nil {
			return fmt.Errorf("could not set the content of file %s: %w", file.name, err)
		}
	}

	return nil
}

// setDiscordWebhooks writes the first webhook URL into the legacy field
// and every URL into the list field of the Config struct.
func setDiscordWebhooks(out rpcapi.Config, urls []string) error {
	firstWebhookURL := ""
	if len(urls) > 0 {
		firstWebhookURL = urls[0]
	}

	err := out.SetDiscordWebhookURL(firstWebhookURL)
	if err != nil {
		return fmt.Errorf("could not set the Discord webhook URL: %w", err)
	}

	return writeDiscordWebhookURLs(out, urls)
}

// writeDiscordWebhookURLs writes the list of Discord webhook URLs into
// the Config struct.
func writeDiscordWebhookURLs(out rpcapi.Config, urls []string) error {
	count := len(urls)
	if count == 0 {
		return nil
	}

	if count > math.MaxInt32 {
		return fmt.Errorf("too many Discord webhook URLs: %d: %w", count, errTooManyWebhookURLs)
	}

	list, err := out.NewDiscordWebhookURLs(int32(count))
	if err != nil {
		return fmt.Errorf("could not allocate the Discord webhook URL list: %w", err)
	}

	for index, webhookURL := range urls {
		err = list.Set(index, webhookURL)
		if err != nil {
			return fmt.Errorf("could not set Discord webhook URL %d: %w", index+1, err)
		}
	}

	return nil
}

// writeBackupSettings writes the backup settings into the Config struct.
func writeBackupSettings(out rpcapi.Config, backup *backupSettings) error {
	dst, err := out.NewBackup()
	if err != nil {
		return fmt.Errorf("could not allocate the BackupSettings struct: %w", err)
	}

	err = dst.SetEndpointURL(backup.endpointURL)
	if err != nil {
		return fmt.Errorf("could not set the backup endpoint URL: %w", err)
	}

	err = dst.SetBucket(backup.bucket)
	if err != nil {
		return fmt.Errorf("could not set the backup bucket: %w", err)
	}

	err = dst.SetAccessKeyID(backup.accessKeyID)
	if err != nil {
		return fmt.Errorf("could not set the backup access key id: %w", err)
	}

	err = dst.SetSecretAccessKey(backup.secretAccessKey)
	if err != nil {
		return fmt.Errorf("could not set the backup secret access key: %w", err)
	}

	dst.SetRetentionCount(backup.retentionCount)
	dst.SetIntervalSeconds(backup.intervalSeconds)

	return nil
}

// callAgentStatus polls the current state of the agent. The call is bounded
// by defaultAgentStatusTimeout: an agent that keeps the connection open
// without answering would otherwise hold the caller forever.
func (r *FactorioServerReconciler) callAgentStatus(ctx context.Context, agent rpcapi.Agent) (*agentStatus, error) {
	statusCtx, cancel := context.WithTimeout(ctx, defaultAgentStatusTimeout)
	defer cancel()

	future, release := agent.Status(statusCtx, nil)
	defer release()

	result, err := future.Struct()
	if err != nil {
		return nil, fmt.Errorf("agent status call failed: %w", err)
	}

	reported, err := result.St()
	if err != nil {
		return nil, fmt.Errorf("could not read the agent status: %w", err)
	}

	gameVersion, err := reported.GameVersion()
	if err != nil {
		return nil, fmt.Errorf("could not read the reported game version: %w", err)
	}

	agentVersion, err := reported.AgentVersion()
	if err != nil {
		return nil, fmt.Errorf("could not read the reported agent version: %w", err)
	}

	return &agentStatus{
		phase:        reported.Phase(),
		gameVersion:  gameVersion,
		players:      reported.Players(),
		agentVersion: agentVersion,
	}, nil
}

// callAgentStop asks the agent to stop the game gracefully and waits
// for the return, which the agent issues after the save file has been
// written and the game process has exited. The call carries the RPC token
// of the server; the agent verifies it before it stops the game. Like
// callAgentConfigure, the wait outlives the reconcile deadline and
// reports each phase change through onProgress.
func (r *FactorioServerReconciler) callAgentStop(
	ctx context.Context,
	agent rpcapi.Agent,
	token string,
	onProgress func(reported *agentStatus),
) error {
	future, release := agent.Stop(context.WithoutCancel(ctx), func(params rpcapi.Agent_stop_Params) error {
		return params.SetToken(token)
	})
	defer release()

	done := make(chan error, 1)

	go func() {
		_, err := future.Struct()
		if err != nil {
			done <- fmt.Errorf("agent stop call failed: %w", err)

			return
		}

		done <- nil
	}()

	if onProgress == nil {
		return <-done
	}

	return r.awaitConfigure(ctx, agent, done, onProgress)
}

// buildAgentConfig assembles the full desired state of the agent from
// the FactorioServer spec and the resolved game version, resolving the
// referenced ConfigMap and Secret keys.
func (r *FactorioServerReconciler) buildAgentConfig(
	ctx context.Context,
	server *koujouoanqounetv1.FactorioServer,
	gameVersion string,
) (*agentConfig, error) {
	config := &agentConfig{
		gameVersion:         gameVersion,
		files:               nil,
		discordWebhookURLs:  nil,
		leaveTimeoutSeconds: defaultLeaveTimeoutSeconds,
		backup:              nil,
		downloadUsername:    "",
		downloadToken:       "",
	}

	if server.Spec.LeaveTimeoutSeconds != nil {
		config.leaveTimeoutSeconds = *server.Spec.LeaveTimeoutSeconds
	}

	err := r.appendGameConfigFiles(ctx, server, config)
	if err != nil {
		return nil, err
	}

	err = r.appendNotification(ctx, server, config)
	if err != nil {
		return nil, err
	}

	err = r.appendBackup(ctx, server, config)
	if err != nil {
		return nil, err
	}

	err = r.appendDownloadCredentials(ctx, server, config)
	if err != nil {
		return nil, err
	}

	return config, nil
}

// appendGameConfigFiles resolves spec.gameConfig into the delivered files.
func (r *FactorioServerReconciler) appendGameConfigFiles(
	ctx context.Context,
	server *koujouoanqounetv1.FactorioServer,
	config *agentConfig,
) error {
	gameConfig := server.Spec.GameConfig
	if gameConfig == nil {
		return nil
	}

	if gameConfig.Config != nil {
		content, err := r.readConfigMapKey(ctx, server.Namespace, gameConfig.Config)
		if err != nil {
			return err
		}

		config.files = append(config.files, agentFile{name: configFileName, content: content})
	}

	if gameConfig.ServerWhitelist != nil {
		content, err := r.readConfigMapKey(ctx, server.Namespace, gameConfig.ServerWhitelist)
		if err != nil {
			return err
		}

		config.files = append(config.files, agentFile{name: serverWhitelistFileName, content: content})
	}

	return nil
}

// resolveDiscordWebhookURLs returns the Discord webhook URLs of server,
// or nil when notifications are disabled. It reads the referenced
// Secrets through APIReader like every other spec reference, keeping the
// single URL first and then the list, without empty URLs or duplicates.
func (r *FactorioServerReconciler) resolveDiscordWebhookURLs(
	ctx context.Context,
	server *koujouoanqounetv1.FactorioServer,
) ([]string, error) {
	notification := server.Spec.Notification
	if notification == nil {
		return nil, nil
	}

	var urls []string

	if notification.DiscordWebhookURL != nil {
		webhookURL, err := r.readSecretKey(ctx, server.Namespace, notification.DiscordWebhookURL)
		if err != nil {
			return nil, err
		}

		urls = appendWebhookURL(urls, webhookURL)
	}

	for index := range notification.DiscordWebhookURLs {
		webhookURL, err := r.readSecretKey(ctx, server.Namespace, &notification.DiscordWebhookURLs[index])
		if err != nil {
			return nil, err
		}

		urls = appendWebhookURL(urls, webhookURL)
	}

	return urls, nil
}

// appendWebhookURL appends webhookURL to urls unless it is empty or
// already present.
func appendWebhookURL(urls []string, webhookURL string) []string {
	if webhookURL == "" || slices.Contains(urls, webhookURL) {
		return urls
	}

	return append(urls, webhookURL)
}

// appendNotification resolves spec.notification into the config.
func (r *FactorioServerReconciler) appendNotification(
	ctx context.Context,
	server *koujouoanqounetv1.FactorioServer,
	config *agentConfig,
) error {
	webhookURLs, err := r.resolveDiscordWebhookURLs(ctx, server)
	if err != nil {
		return err
	}

	config.discordWebhookURLs = webhookURLs

	return nil
}

// appendBackup resolves spec.backup into the config.
func (r *FactorioServerReconciler) appendBackup(
	ctx context.Context,
	server *koujouoanqounetv1.FactorioServer,
	config *agentConfig,
) error {
	backup := server.Spec.Backup
	if backup == nil || backup.Credentials == nil {
		return nil
	}

	accessKeyID, err := r.readSecretKey(ctx, server.Namespace, backup.Credentials.AccessKeyID)
	if err != nil {
		return err
	}

	secretAccessKey, err := r.readSecretKey(ctx, server.Namespace, backup.Credentials.SecretAccessKey)
	if err != nil {
		return err
	}

	config.backup = &backupSettings{
		endpointURL:     backup.EndpointURL,
		bucket:          backup.Bucket,
		accessKeyID:     accessKeyID,
		secretAccessKey: secretAccessKey,
		retentionCount:  0,
		intervalSeconds: defaultBackupIntervalSeconds,
	}

	if backup.RetentionCount != nil {
		config.backup.retentionCount = *backup.RetentionCount
	}

	if backup.IntervalSeconds != nil {
		config.backup.intervalSeconds = *backup.IntervalSeconds
	}

	return nil
}

// appendDownloadCredentials resolves spec.downloadCredentials into the
// config.
func (r *FactorioServerReconciler) appendDownloadCredentials(
	ctx context.Context,
	server *koujouoanqounetv1.FactorioServer,
	config *agentConfig,
) error {
	credentials := server.Spec.DownloadCredentials
	if credentials == nil {
		return nil
	}

	username, err := r.readSecretKey(ctx, server.Namespace, credentials.Username)
	if err != nil {
		return err
	}

	token, err := r.readSecretKey(ctx, server.Namespace, credentials.Token)
	if err != nil {
		return err
	}

	config.downloadUsername = username
	config.downloadToken = token

	return nil
}

// readConfigMapKey returns the value of the selected ConfigMap key.
func (r *FactorioServerReconciler) readConfigMapKey(
	ctx context.Context,
	namespace string,
	selector *corev1.ConfigMapKeySelector,
) (string, error) {
	configMap := &corev1.ConfigMap{}

	err := r.reader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: selector.Name}, configMap)
	if err != nil {
		return "", referenceError(fmt.Errorf("could not get ConfigMap %s: %w", selector.Name, err))
	}

	value, ok := configMap.Data[selector.Key]
	if !ok {
		return "", referenceError(
			fmt.Errorf("could not read key %q of ConfigMap %s: %w", selector.Key, selector.Name, errKeyMissing),
		)
	}

	return value, nil
}

// readSecretKey returns the value of the selected Secret key.
func (r *FactorioServerReconciler) readSecretKey(
	ctx context.Context,
	namespace string,
	selector *corev1.SecretKeySelector,
) (string, error) {
	secret := &corev1.Secret{}

	err := r.reader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: selector.Name}, secret)
	if err != nil {
		return "", referenceError(fmt.Errorf("could not get Secret %s: %w", selector.Name, err))
	}

	value, ok := secret.Data[selector.Key]
	if !ok {
		return "", referenceError(
			fmt.Errorf("could not read key %q of Secret %s: %w", selector.Key, selector.Name, errKeyMissing),
		)
	}

	return string(value), nil
}

// referenceError marks err as errMissingReference when the referenced object
// or key does not exist. Any other failure (an API server error, a missing
// permission) stays a plain error and keeps the exponential backoff of a
// failed reconcile.
func referenceError(err error) error {
	if apierrors.IsNotFound(err) || errors.Is(err, errKeyMissing) {
		return fmt.Errorf("%w: %w", errMissingReference, err)
	}

	return err
}
