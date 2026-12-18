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
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-logr/logr"

	"github.com/ushitora-anqou/koujouo/internal/notify"
	"github.com/ushitora-anqou/koujouo/internal/version"
	rpcapi "github.com/ushitora-anqou/koujouo/rpc"
)

// Agent defaults.
const (
	playersPollInterval = 10 * time.Second
	maxPlayers          = int(^uint16(0))
	rconPasswordBytes   = 16
	privateFileMode     = 0o600
	directoryFileMode   = 0o750
	downloadTimeout     = 30 * time.Minute
)

// Resume retry parameters. A resume applies the cached configuration
// without a configure call from the controller, which the controller
// never repeats: a transient download or start failure would leave the
// agent failed until the user changes the spec, so the resume retries.
const (
	resumeRetryAttempts = 3
	resumeRetryBackoff  = 2 * time.Second
)

// notifyResumedMessage is the Discord message posted when the game starts
// again after a suspension.
const notifyResumedMessage = "Server resumed"

// Agent errors.
var (
	// errDirsRequired is returned when the agent is created without its
	// directory options.
	errDirsRequired = errors.New("the save directory and the cache directory are required")

	// errTerminating is returned by a configure call that arrives after
	// the agent received its termination signal.
	errTerminating = errors.New("the agent is terminating")

	// errUnexpectedGameExit is reported when a game the agent still runs
	// exits with no error of its own, which the agent did not ask for
	// either.
	errUnexpectedGameExit = errors.New("factorio exited unexpectedly")

	// errUnauthenticated is returned by a state-changing RPC call that
	// carries another token than the one the controller created for this
	// agent. It never mentions the token itself.
	errUnauthenticated = errors.New("the RPC token is invalid")
)

// Options configures an Agent. The zero values of the optional fields
// fall back to the production defaults; tests override them to keep the
// loops fast and deterministic.
type Options struct {
	// SaveDir is the game write-data directory on the save volume.
	SaveDir string

	// CacheDir is the directory for the downloaded game binaries and
	// the received agent upgrades, on the ephemeral volume.
	CacheDir string

	// TokenFile is the file holding the RPC token the controller created
	// for this agent. The agent reads it when it authenticates its RPC
	// clients; the controller mounts the token Secret on the pod. It has
	// precedence over Token.
	TokenFile string

	// Token is the RPC token the agent expects without a token file. The
	// production agent takes the token from TokenFile; the unit tests set
	// this field instead, and an empty token accepts any call.
	Token string

	// HTTPClient issues the game download and the webhook posts.
	// Defaults to a plain client.
	HTTPClient *http.Client

	// ExecBinary replaces this process; it exists so tests can observe
	// the upgrade exec. Defaults to syscall.Exec.
	ExecBinary func(path string, argv []string, env []string) error

	// DialRcon connects to the RCON endpoint of the game. Defaults to
	// the gorcon dialer.
	DialRcon rconDialer

	// PlayersPollInterval is how often the online players are polled.
	PlayersPollInterval time.Duration

	// DrainPollInterval is how often the players are polled during a
	// drain and how long to wait between the query retries.
	DrainPollInterval time.Duration

	// BackupPeriod overrides the upload interval of the backup settings.
	// Zero uses the configured intervalSeconds; the tests set it to keep
	// the backup loop fast.
	BackupPeriod time.Duration

	// SaveWaitTimeout bounds how long the game may take to write the
	// save file after SIGINT.
	SaveWaitTimeout time.Duration

	// Now returns the current time; used for the backup object keys.
	Now func() time.Time
}

// Agent manages the Factorio process of one pod and implements the
// Agent capability the controller talks to.
type Agent struct {
	log      logr.Logger
	saveDir  string
	cacheDir string

	// tokenFile holds the RPC token the controller created for this agent,
	// in the file of the mounted token Secret. The agent reads the file on
	// every call that carries a token, so a rotated or recreated Secret
	// reaches it without a restart.
	tokenFile string

	// token is the expected RPC token when tokenFile is empty. An empty
	// token accepts every call: the unit tests and a development agent
	// pass no token, while the production agent always gets a tokenFile.
	token string

	httpClient *http.Client
	execBinary func(path string, argv []string, env []string) error
	dialRcon   rconDialer
	now        func() time.Time

	playersPollInterval  time.Duration
	drainPollInterval    time.Duration
	backupPeriodOverride time.Duration
	saveWaitTimeout      time.Duration

	// mu serializes the lifecycle operations (configure, stop, upgrade
	// exec) and guards the fields below it. It is held for the whole
	// duration of an operation, which includes a drain.
	mu sync.Mutex

	phase        rpcapi.Phase
	config       *Config
	players      uint16
	game         gameHandle
	rconPort     int
	rconPassword string
	loopsCancel  context.CancelFunc

	// suspended records that the server was suspended through the stop RPC
	// and has not started its game again yet. It guards the one-time
	// "Server resumed" notification and is persisted in the state file.
	suspended bool

	// terminating is set before Shutdown waits for the lifecycle lock,
	// so a configure that is still in flight stops before it starts the
	// game again. It is atomic because Shutdown sets it while the
	// lifecycle lock is still held elsewhere.
	terminating atomic.Bool

	// fatal carries the error that must end the agent process. It is
	// buffered and written at most once, so reporting never blocks the
	// game watcher; the entry point waits on it to exit non-zero and let
	// the kubelet restart the Pod.
	fatal chan error

	// statusMu guards the status snapshot, so a status call never
	// waits for a lifecycle operation and can report a drain in
	// progress.
	statusMu sync.Mutex
	status   statusSnapshot

	// liveMu guards the settings that apply without a game restart,
	// which the output readers and the backup loop read concurrently
	// with a lifecycle operation.
	liveMu   sync.Mutex
	notifier *notify.Notifier
	backup   *uploader

	// backupPeriod is the interval of the periodic backup uploads,
	// guarded by liveMu.
	backupPeriod time.Duration

	// backupMu serializes the backup checks and uploads of the periodic
	// loop and the backup after a graceful stop.
	backupMu sync.Mutex

	// backupChanged is raised when the backup interval changes, so the
	// backup loop reschedules its timer.
	backupChanged chan struct{}
}

// statusSnapshot is the state a status call reports.
type statusSnapshot struct {
	phase       rpcapi.Phase
	gameVersion string
	players     uint16
}

// New creates an Agent and prepares its directories.
func New(log logr.Logger, options Options) (*Agent, error) {
	if options.SaveDir == "" || options.CacheDir == "" {
		return nil, errDirsRequired
	}

	if log.GetSink() == nil {
		log = logr.Discard()
	}

	options.withDefaults()

	err := os.MkdirAll(filepath.Join(options.SaveDir, "saves"), directoryFileMode)
	if err != nil {
		return nil, fmt.Errorf("could not create the saves directory: %w", err)
	}

	err = os.MkdirAll(options.CacheDir, directoryFileMode)
	if err != nil {
		return nil, fmt.Errorf("could not create the cache directory: %w", err)
	}

	gameAgent := &Agent{ //nolint:exhaustruct_v5 // Zero-valued state fields are the intended defaults.
		log:                  log,
		saveDir:              options.SaveDir,
		cacheDir:             options.CacheDir,
		tokenFile:            options.TokenFile,
		token:                options.Token,
		httpClient:           options.HTTPClient,
		execBinary:           options.ExecBinary,
		dialRcon:             options.DialRcon,
		now:                  options.Now,
		playersPollInterval:  options.PlayersPollInterval,
		drainPollInterval:    options.DrainPollInterval,
		backupPeriodOverride: options.BackupPeriod,
		saveWaitTimeout:      options.SaveWaitTimeout,
		fatal:                make(chan error, 1),
		backupChanged:        make(chan struct{}, 1),
		status: statusSnapshot{ //nolint:exhaustruct_v5 // Reports no game before the first configure.
			phase: rpcapi.Phase_pending,
		},
	}

	gameAgent.backupPeriod = gameAgent.backupInterval(nil)

	return gameAgent, nil
}

// withDefaults fills the unset optional fields of the options.
func (o *Options) withDefaults() {
	if o.HTTPClient == nil {
		client := http.Client{Timeout: downloadTimeout} //nolint:exhaustruct_v5 // Only the overall timeout matters.
		o.HTTPClient = &client
	}

	if o.ExecBinary == nil {
		o.ExecBinary = execSyscall
	}

	if o.DialRcon == nil {
		o.DialRcon = dialRcon
	}

	if o.PlayersPollInterval <= 0 {
		o.PlayersPollInterval = playersPollInterval
	}

	if o.DrainPollInterval <= 0 {
		o.DrainPollInterval = drainPollInterval
	}

	if o.SaveWaitTimeout <= 0 {
		o.SaveWaitTimeout = defaultSaveWaitTimeout
	}

	if o.Now == nil {
		o.Now = time.Now
	}
}

// Resume restores the game after a process start: an agent that was
// execve(2)d into during an upgrade re-attaches to the running game,
// otherwise the cached configuration resumes the game in the
// background while the RPC server already answers.
func (a *Agent) Resume(ctx context.Context) {
	pid, stdoutFd, stderrFd, ok := parsePidEnv(os.Getenv)
	if ok {
		err := a.resumeUpgraded(ctx, pid, stdoutFd, stderrFd)
		if err == nil {
			return
		}

		a.log.Error(err, "Could not resume from an upgrade, falling back to the cached configuration")
	}

	a.resumeFromState(ctx)
}

// Configure applies the full desired state. It is idempotent: an
// unchanged configuration of a running game returns immediately, a
// change of the settings that need no restart applies at once, and
// every other change drains and saves the running game first, then
// downloads the binary of the new version when needed and starts the
// game before returning.
func (a *Agent) Configure(ctx context.Context, call rpcapi.Agent_configure) error {
	token, err := call.Args().Token()
	if err != nil {
		return fmt.Errorf("could not read the configure token: %w", err)
	}

	err = a.requireToken(token)
	if err != nil {
		return fmt.Errorf("could not authenticate the configure call: %w", err)
	}

	// A Cap'n Proto server services one call at a time until the
	// handler calls Go. Applying the configuration drains, downloads
	// and starts, so the status calls must be serviced meanwhile.
	call.Go()

	config, err := readRPCConfig(call.Args())
	if err != nil {
		return fmt.Errorf("could not read the configure arguments: %w", err)
	}

	err = a.configure(ctx, config)
	if err != nil {
		return fmt.Errorf("could not apply the configuration: %w", err)
	}

	_, err = call.AllocResults()
	if err != nil {
		return fmt.Errorf("could not allocate the configure results: %w", err)
	}

	return nil
}

// Status reports the current agent and game state. It never waits for
// a lifecycle operation, so the controller can watch a drain progress.
func (a *Agent) Status(_ context.Context, call rpcapi.Agent_status) error {
	snapshot := a.snapshot()

	results, err := call.AllocResults()
	if err != nil {
		return fmt.Errorf("could not allocate the status results: %w", err)
	}

	status, err := results.NewSt()
	if err != nil {
		return fmt.Errorf("could not allocate the AgentStatus struct: %w", err)
	}

	status.SetPhase(snapshot.phase)

	err = status.SetGameVersion(snapshot.gameVersion)
	if err != nil {
		return fmt.Errorf("could not set the game version: %w", err)
	}

	status.SetPlayers(snapshot.players)

	err = status.SetAgentVersion(version.Agent)
	if err != nil {
		return fmt.Errorf("could not set the agent version: %w", err)
	}

	return nil
}

// Stop gracefully stops the game and returns once the save file has
// been written and the game process has exited.
func (a *Agent) Stop(ctx context.Context, call rpcapi.Agent_stop) error {
	token, err := call.Args().Token()
	if err != nil {
		return fmt.Errorf("could not read the stop token: %w", err)
	}

	err = a.requireToken(token)
	if err != nil {
		return fmt.Errorf("could not authenticate the stop call: %w", err)
	}

	// Let the server service the status calls while the drain and the
	// save are in progress; see Configure.
	call.Go()

	err = a.suspend(ctx)
	if err != nil {
		return fmt.Errorf("could not stop the game: %w", err)
	}

	_, err = call.AllocResults()
	if err != nil {
		return fmt.Errorf("could not allocate the stop results: %w", err)
	}

	return nil
}

// Shutdown gracefully stops the game for good: it backs the SIGTERM
// handler, and a configure call that arrives afterwards does not start
// the game again.
//
// The terminating flag is raised before the lifecycle lock is taken, so a
// configure that is still downloading the game stops before it starts
// the game again. The wait for the lock is bounded by ctx: the pod grace
// period would otherwise expire while a configure holds the lock.
func (a *Agent) Shutdown(ctx context.Context) error {
	a.terminating.Store(true)

	locked := make(chan struct{})

	go func() {
		a.mu.Lock()
		close(locked)
	}()

	select {
	case <-locked:
		defer a.mu.Unlock()
	case <-ctx.Done():
		// The lock may still be taken after the deadline passed: release
		// that abandoned acquisition, so it does not keep the lock for good.
		go func() {
			<-locked
			a.mu.Unlock()
		}()

		return fmt.Errorf("could not acquire the lifecycle lock before the deadline: %w", ctx.Err())
	}

	return a.stopLocked(ctx)
}

// Upgrade returns the ByteStream capability the controller pushes the
// new agent binary through.
func (a *Agent) Upgrade(_ context.Context, call rpcapi.Agent_upgrade) error {
	token, err := call.Args().Token()
	if err != nil {
		return fmt.Errorf("could not read the upgrade token: %w", err)
	}

	err = a.requireToken(token)
	if err != nil {
		return fmt.Errorf("could not authenticate the upgrade call: %w", err)
	}

	receiver, err := newBinReceiver(a)
	if err != nil {
		return fmt.Errorf("could not receive the agent binary: %w", err)
	}

	results, err := call.AllocResults()
	if err != nil {
		return fmt.Errorf("could not allocate the upgrade results: %w", err)
	}

	stream := rpcapi.ByteStream_ServerToClient(receiver)

	err = results.SetBin(stream)
	if err != nil {
		return fmt.Errorf("could not set the upgrade stream: %w", err)
	}

	return nil
}

// Fatal returns the channel that carries the error which must end the
// agent process. A game that exits on its own sends exactly one error;
// the entry point then returns it, so the agent exits non-zero and the
// kubelet restarts the Pod under its restartPolicy.
func (a *Agent) Fatal() <-chan error {
	return a.fatal
}

// reportFatal publishes the error that ends the agent process. It never
// blocks and keeps only the first error, because the agent exits on it
// and a game of the next Pod reports its own crashes.
func (a *Agent) reportFatal(err error) {
	select {
	case a.fatal <- err:
	default:
	}
}

// resumeUpgraded adopts the game of the previous agent process.
func (a *Agent) resumeUpgraded(ctx context.Context, pid int, stdoutFd, stderrFd uintptr) error {
	game, err := reattachGameProcess(pid, stdoutFd, stderrFd)
	if err != nil {
		return fmt.Errorf("could not adopt the game of the previous agent: %w", err)
	}

	state, err := loadState(a.saveDir)
	if err != nil {
		return fmt.Errorf("could not load the state left by the previous agent: %w", err)
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.game = game
	a.players = 0

	resumed := state != nil && state.Suspended

	if state != nil && state.Config != nil {
		a.applyRuntimeSettingsLocked(ctx, state)
	}

	a.startOutputReadersLocked(ctx, game)
	a.watchGame(game)
	a.startLoopsLocked(ctx)
	a.setPhaseLocked(rpcapi.Phase_running)

	if resumed {
		a.suspended = false

		err = a.persistStateLocked()
		if err != nil {
			a.log.Error(err, "Could not persist the agent state")
		}

		a.notifyResumed(ctx)
	}

	a.log.Info("Resumed the game after an agent upgrade", "pid", pid, "gameVersion", a.gameVersionLocked())

	return nil
}

// resumeFromState restarts the game from the cached configuration in
// the background.
func (a *Agent) resumeFromState(ctx context.Context) {
	state, err := loadState(a.saveDir)
	if err != nil {
		a.log.Error(err, "Could not load the cached state")

		a.mu.Lock()
		a.setPhaseLocked(rpcapi.Phase_failed)
		a.mu.Unlock()

		return
	}

	if state == nil {
		a.log.Info("No cached configuration found, waiting for the controller")

		return
	}

	a.mu.Lock()
	a.suspended = state.Suspended
	a.mu.Unlock()

	if state.Config == nil {
		a.log.Info("No cached configuration found, waiting for the controller")

		return
	}

	go a.resumeConfiguration(context.WithoutCancel(ctx), state.Config)
}

// resumeConfiguration applies a cached configuration under the
// lifecycle lock.
func (a *Agent) resumeConfiguration(ctx context.Context, config *Config) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.terminating.Load() {
		return
	}

	a.log.Info("Resuming the game from the cached configuration", "gameVersion", config.GameVersion)

	err := a.applyConfigWithRetryLocked(ctx, config)
	if err != nil {
		a.log.Error(err, "Could not resume the game from the cached configuration")
	}
}

// applyConfigWithRetryLocked applies a configuration, retrying a
// transient failure with an exponential backoff. Only the resume uses it:
// a configure call comes back from the controller, which retries on its
// own. It must be called with the lifecycle lock held.
func (a *Agent) applyConfigWithRetryLocked(ctx context.Context, config *Config) error {
	var err error

	for attempt := range resumeRetryAttempts {
		if a.terminating.Load() {
			return fmt.Errorf("could not start the game: %w", errTerminating)
		}

		err = a.applyConfigLocked(ctx, config)
		if err == nil {
			return nil
		}

		a.log.Error(err, "Could not apply the cached configuration", "attempt", attempt+1)

		if attempt == resumeRetryAttempts-1 {
			break
		}

		sleepErr := sleepContext(ctx, resumeRetryBackoff*time.Duration(1<<attempt))
		if sleepErr != nil {
			return sleepErr
		}
	}

	return err
}

// applyRuntimeSettingsLocked adopts the configuration and the RCON
// parameters of a persisted state without touching the game.
func (a *Agent) applyRuntimeSettingsLocked(ctx context.Context, state *persistedState) {
	a.config = state.Config

	if state.RconPort != 0 {
		a.rconPort = state.RconPort
	}

	a.rconPassword = state.RconPassword
	a.applyLiveSettingsLocked(ctx, state.Config)
}

// applyLiveSettingsLocked switches to the settings of config that need
// no game restart. It must be called with the lifecycle lock held.
func (a *Agent) applyLiveSettingsLocked(ctx context.Context, config *Config) {
	a.setNotifier(notify.New(config.notificationURLs(), a.httpClient))
	a.setUploader(a.uploaderFor(ctx, config.Backup), a.backupInterval(config.Backup))
}

// backupInterval returns the interval of the periodic backup uploads: the
// test override when set, the configured intervalSeconds when positive,
// otherwise the default.
func (a *Agent) backupInterval(settings *BackupSettings) time.Duration {
	if a.backupPeriodOverride > 0 {
		return a.backupPeriodOverride
	}

	if settings != nil && settings.IntervalSeconds > 0 {
		return time.Duration(settings.IntervalSeconds) * time.Second
	}

	return defaultBackupPeriod
}

// uploaderFor builds the S3 uploader of the backup settings, or nil
// when the settings are absent or incomplete.
func (a *Agent) uploaderFor(ctx context.Context, settings *BackupSettings) *uploader {
	if settings == nil || settings.EndpointURL == "" || settings.Bucket == "" {
		return nil
	}

	upload, err := newUploader(ctx, settings)
	if err != nil {
		a.log.Error(err, "Could not build the S3 client", "bucket", settings.Bucket)

		return nil
	}

	return upload
}

// configure implements the configure logic with the lifecycle lock
// held.
func (a *Agent) configure(ctx context.Context, config *Config) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.game != nil && a.config != nil {
		if configsEqual(a.config, config) {
			a.log.Info("Configuration unchanged, nothing to do")

			return nil
		}

		if !a.config.needsRestart(config) {
			return a.applyLiveConfigurationLocked(ctx, config)
		}
	}

	if a.game != nil {
		err := a.stopLocked(ctx)
		if err != nil {
			return fmt.Errorf("could not stop the running game before reconfiguring: %w", err)
		}
	}

	return a.applyConfigLocked(ctx, config)
}

// applyLiveConfigurationLocked applies a configuration that differs
// from the running one only in settings that need no restart. It must
// be called with the lifecycle lock held.
func (a *Agent) applyLiveConfigurationLocked(ctx context.Context, config *Config) error {
	a.config = config
	a.applyLiveSettingsLocked(ctx, config)

	err := a.persistStateLocked()
	if err != nil {
		a.log.Error(err, "Could not persist the agent state")
	}

	a.log.Info("Applied the configuration without restarting the game")

	return nil
}

// applyConfigLocked writes the delivered files, ensures the game
// binary, starts the game and restarts the background loops. It must be
// called with the lifecycle lock held.
func (a *Agent) applyConfigLocked(ctx context.Context, config *Config) error {
	if a.terminating.Load() {
		return fmt.Errorf("could not start the game: %w", errTerminating)
	}

	a.config = config
	a.applyLiveSettingsLocked(ctx, config)

	err := a.writeConfigFilesLocked(config)
	if err != nil {
		return a.failLocked(err)
	}

	binary, err := a.ensureBinaryLocked(ctx, config)
	if err != nil {
		return a.failLocked(err)
	}

	a.stopLoopsLocked()

	err = a.startGameLocked(ctx, binary, config)
	if err != nil {
		return a.failLocked(err)
	}

	a.startLoopsLocked(ctx)

	resumed := a.suspended
	a.suspended = false

	err = a.persistStateLocked()
	if err != nil {
		a.log.Error(err, "Could not persist the agent state")
	}

	a.setPhaseLocked(rpcapi.Phase_running)

	if resumed {
		a.notifyResumed(ctx)
	}

	return nil
}

// ensureBinaryLocked returns the path of the game binary of the
// configured version, downloading it when it is not cached yet. It must
// be called with the lifecycle lock held.
func (a *Agent) ensureBinaryLocked(ctx context.Context, config *Config) (string, error) {
	layout, err := currentGameLayout()
	if err != nil {
		return "", fmt.Errorf("could not ensure the game binary: %w", err)
	}

	binary := gameBinaryPath(layout, a.cacheDir, config.GameVersion)

	_, statErr := os.Stat(binary)
	if statErr == nil {
		return binary, nil
	}

	a.setPhaseLocked(rpcapi.Phase_downloading)

	binary, err = ensureBinary(ctx, a.log, a.httpClient,
		a.cacheDir, config.GameVersion, config.DownloadUsername, config.DownloadToken)
	if err != nil {
		return "", fmt.Errorf("could not ensure the game binary: %w", err)
	}

	return binary, nil
}

// failLocked records a failed application of a configuration. It must be
// called with the lifecycle lock held.
func (a *Agent) failLocked(err error) error {
	a.setPhaseLocked(rpcapi.Phase_failed)
	a.log.Error(err, "Could not apply the configuration")

	return err
}

// writeConfigFilesLocked writes the delivered files into the save
// directory. The config.ini write-data path is rewritten to the save
// directory; unknown file names are ignored. A configuration that
// delivers no config.ini gets a minimal one, because the game is always
// started with -c <saveDir>/config.ini: without it the game writes its
// data outside the save volume and loses the autosaves. It must be
// called with the lifecycle lock held.
func (a *Agent) writeConfigFilesLocked(config *Config) error {
	deliversConfigIni := slices.ContainsFunc(config.Files, func(file ConfigFile) bool {
		return file.Name == configFileIniName
	})

	if !deliversConfigIni {
		err := a.writeConfigFileLocked(ConfigFile{Name: configFileIniName, Content: writeDataSectionHeader + "\n"})
		if err != nil {
			return fmt.Errorf("could not write the default config.ini: %w", err)
		}
	}

	for _, file := range config.Files {
		err := a.writeConfigFileLocked(file)
		if err != nil {
			return fmt.Errorf("could not write the delivered file %s: %w", file.Name, err)
		}
	}

	return nil
}

// writeConfigFileLocked writes one delivered file into the save
// directory.
func (a *Agent) writeConfigFileLocked(file ConfigFile) error {
	switch file.Name {
	case configFileIniName:
		content := rewriteWriteData(file.Content, a.saveDir)

		return writeFileSync(filepath.Join(a.saveDir, configFileIniName), []byte(content))
	case serverWhitelistName:
		return writeFileSync(filepath.Join(a.saveDir, serverWhitelistName), []byte(file.Content))
	default:
		a.log.Info("Ignored an unknown delivered file", "name", file.Name)

		return nil
	}
}

// startGameLocked starts the game process, creating the save file when
// it does not exist yet. It must be called with the lifecycle lock held.
func (a *Agent) startGameLocked(ctx context.Context, binary string, config *Config) error {
	savePath := a.savePath()

	err := a.ensureSaveLocked(ctx, binary, config, savePath)
	if err != nil {
		return err
	}

	err = a.ensureRconSettingsLocked()
	if err != nil {
		return err
	}

	game, err := startGameProcess(a.saveDir, startParams{
		binary:        binary,
		configPath:    filepath.Join(a.saveDir, configFileIniName),
		savePath:      savePath,
		whitelistPath: a.whitelistPathLocked(config),
		rconPort:      a.rconPort,
		rconPassword:  a.rconPassword,
		create:        false,
	})
	if err != nil {
		return fmt.Errorf("could not start the game: %w", err)
	}

	a.game = game
	a.setPlayersLocked(0)

	a.startOutputReadersLocked(ctx, game)
	a.watchGame(game)

	a.log.Info("Started Factorio", "gameVersion", config.GameVersion, "pid", game.Pid())

	return nil
}

// ensureSaveLocked creates the save file when it does not exist yet. It
// must be called with the lifecycle lock held.
func (a *Agent) ensureSaveLocked(ctx context.Context, binary string, config *Config, savePath string) error {
	_, statErr := os.Stat(savePath)
	if statErr == nil {
		return nil
	}

	if !os.IsNotExist(statErr) {
		return fmt.Errorf("could not stat the save file %s: %w", savePath, statErr)
	}

	return a.createSaveLocked(ctx, binary, config, savePath)
}

// ensureRconSettingsLocked fills the RCON port and password once. It
// must be called with the lifecycle lock held.
func (a *Agent) ensureRconSettingsLocked() error {
	if a.rconPort == 0 {
		a.rconPort = rconDefaultPort
	}

	if a.rconPassword != "" {
		return nil
	}

	password, err := randomPassword()
	if err != nil {
		return fmt.Errorf("could not generate the RCON password: %w", err)
	}

	a.rconPassword = password

	return nil
}

// createSaveLocked runs the game once with --create to write a fresh
// save file. It must be called with the lifecycle lock held.
func (a *Agent) createSaveLocked(ctx context.Context, binary string, config *Config, savePath string) error {
	a.log.Info("No save found, creating one", "path", savePath)

	params := startParams{
		binary:        binary,
		configPath:    filepath.Join(a.saveDir, configFileIniName),
		savePath:      savePath,
		whitelistPath: a.whitelistPathLocked(config),
		rconPort:      0,
		rconPassword:  "",
		create:        true,
	}

	args := factorioArgs(params)

	// The create run is bounded by the call that asked for it.
	command := exec.CommandContext(ctx, binary, args...) //nolint:gosec // Agent-built path.
	command.Dir = a.saveDir

	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("could not create the save %s: %w: %s", savePath, err, output)
	}

	// The create run has no output readers, so its output is logged here.
	a.log.Info("Created the save file", "path", savePath, "output", strings.TrimSpace(string(output)))

	return nil
}

// whitelistPathLocked returns the path of the server whitelist file, or
// an empty string when the configuration delivers none. It must be
// called with the lifecycle lock held.
func (a *Agent) whitelistPathLocked(config *Config) string {
	if !config.hasServerWhitelist() {
		return ""
	}

	return filepath.Join(a.saveDir, serverWhitelistName)
}

// watchGame ends the agent when the game exits on its own. The graceful
// stop closes the exit channel as well, but it clears a.game first, so
// the guard below keeps a requested stop out of the fatal path: only a
// game the agent still runs counts as a crash. The execve(2) of an
// upgrade replaces this process while the watcher waits, so the previous
// agent reports nothing about the game the next agent re-attaches to.
func (a *Agent) watchGame(game gameHandle) {
	go func() {
		<-game.Exited()

		err := game.Err()

		a.mu.Lock()
		defer a.mu.Unlock()

		// A game that was replaced or stopped in the meantime is not
		// the one the agent runs anymore.
		if a.game != game {
			return
		}

		a.stopLoopsLocked()

		a.game = nil
		a.setPlayersLocked(0)

		a.log.Error(err, "Factorio exited unexpectedly")

		a.setPhaseLocked(rpcapi.Phase_failed)

		fatalErr := errUnexpectedGameExit
		if err != nil {
			fatalErr = fmt.Errorf("%w: %w", errUnexpectedGameExit, err)
		}

		a.reportFatal(fatalErr)
	}()
}

// startOutputReadersLocked mirrors the game output to the agent log and
// forwards the player events to the notifier. The readers follow the
// game process, not the lifetime of the call that started them. It must
// be called with the lifecycle lock held.
func (a *Agent) startOutputReadersLocked(ctx context.Context, game gameHandle) {
	ctx = context.WithoutCancel(ctx)

	go copyGameOutput(ctx, a.log, game.Stdout(), streamStdout, a.currentNotifier)
	go copyGameOutput(ctx, a.log, game.Stderr(), streamStderr, a.currentNotifier)
}

// startLoopsLocked starts the players poll and the backup loop of the
// running game. The loops follow the game process, not the lifetime of
// the call that started them. It must be called with the lifecycle lock
// held.
func (a *Agent) startLoopsLocked(ctx context.Context) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	a.loopsCancel = cancel

	go a.playersPollLoop(ctx)
	go a.backupLoop(ctx)
}

// stopLoopsLocked stops the players poll and the backup loop. It must be
// called with the lifecycle lock held.
func (a *Agent) stopLoopsLocked() {
	if a.loopsCancel != nil {
		a.loopsCancel()
		a.loopsCancel = nil
	}
}

// playersPollLoop polls the online players while the game runs.
func (a *Agent) playersPollLoop(ctx context.Context) {
	ticker := time.NewTicker(a.playersPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.updatePlayers(ctx)
		}
	}
}

// updatePlayers stores the last successful player count, following
// design.md section 8.4: a failed poll keeps the previous value.
func (a *Agent) updatePlayers(ctx context.Context) {
	a.mu.Lock()
	game, port, password := a.game, a.rconPort, a.rconPassword
	a.mu.Unlock()

	if game == nil || port == 0 || password == "" {
		return
	}

	conn, err := a.dialRcon(rconAddress(port), password)
	if err != nil {
		return // Keep the last value.
	}

	defer conn.Close() //nolint:errcheck // The poll connection needs no drain.

	pollCtx, cancel := context.WithTimeout(ctx, rconDeadline)
	defer cancel()

	players, err := conn.PlayersOnline(pollCtx)
	if err != nil {
		return // Keep the last value.
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	// The game the count belongs to may have been stopped meanwhile.
	if a.game != game || ctx.Err() != nil {
		return
	}

	a.setPlayersLocked(clampPlayers(players))
}

// setPlayersLocked stores the online player count and publishes it. It
// must be called with the lifecycle lock held.
func (a *Agent) setPlayersLocked(players uint16) {
	a.players = players
	a.publishLocked()
}

// setNotifier switches the notifier the output readers use.
func (a *Agent) setNotifier(notifier *notify.Notifier) {
	a.liveMu.Lock()
	defer a.liveMu.Unlock()

	a.notifier = notifier
}

// currentNotifier returns the notifier to use for a new event.
func (a *Agent) currentNotifier() *notify.Notifier {
	a.liveMu.Lock()
	defer a.liveMu.Unlock()

	return a.notifier
}

// setUploader switches the uploader and the interval the backups use. A
// changed interval wakes the backup loop, so it reschedules its timer.
func (a *Agent) setUploader(upload *uploader, period time.Duration) {
	a.liveMu.Lock()
	changed := a.backupPeriod != period
	a.backup = upload
	a.backupPeriod = period
	a.liveMu.Unlock()

	if !changed {
		return
	}

	select {
	case a.backupChanged <- struct{}{}:
	default:
	}
}

// currentUploader returns the uploader to use for a new backup, or nil
// when backups are disabled.
func (a *Agent) currentUploader() *uploader {
	upload, _ := a.currentBackup()

	return upload
}

// currentBackup returns the uploader and the interval of the backup loop.
func (a *Agent) currentBackup() (*uploader, time.Duration) {
	a.liveMu.Lock()
	defer a.liveMu.Unlock()

	period := a.backupPeriod
	if period <= 0 {
		period = defaultBackupPeriod
	}

	return a.backup, period
}

// snapshot returns the state a status call reports.
func (a *Agent) snapshot() statusSnapshot {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()

	return a.status
}

// publishLocked copies the current state into the status snapshot. It
// must be called with the lifecycle lock held.
func (a *Agent) publishLocked() {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()

	a.status = statusSnapshot{
		phase:       a.phase,
		gameVersion: a.gameVersionLocked(),
		players:     a.players,
	}
}

// gameVersionLocked returns the game version of the last applied
// configuration, which is empty before the first configure. It must be
// called with the lifecycle lock held.
func (a *Agent) gameVersionLocked() string {
	if a.config == nil {
		return ""
	}

	return a.config.GameVersion
}

// stop stops the game under the lifecycle lock.
func (a *Agent) stop(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.stopLocked(ctx)
}

// suspend stops the game for a suspension of the server: it stops and
// saves the game like stop and then records the suspension in the state
// file, so the agent that starts the game again notifies Discord once. It
// backs the stop RPC; the stops of a game version change and of a Pod
// termination leave the marker down.
func (a *Agent) suspend(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	err := a.stopLocked(ctx)
	if err != nil {
		return err
	}

	if a.suspended {
		return nil
	}

	a.suspended = true

	err = a.persistStateLocked()
	if err != nil {
		a.log.Error(err, "Could not persist the agent state")
	}

	return nil
}

// notifyResumed posts the one-time Discord message of a server that
// started its game again after a suspension. The post runs in the
// background and a failure is only logged, so a slow or broken webhook
// never holds back the game start.
func (a *Agent) notifyResumed(ctx context.Context) {
	notifier := a.currentNotifier()
	if notifier == nil {
		return
	}

	postCtx := context.WithoutCancel(ctx)

	go func() {
		err := notifier.Send(postCtx, notifyResumedMessage)
		if err != nil {
			a.log.Error(err, "Could not notify Discord", "message", notifyResumedMessage)
		}
	}()
}

// requireToken verifies the token a state-changing RPC call carries.
// Every call is verified on its own: the agent serves several connections
// at a time, so a flag of the agent would let a client that authenticated
// once open the way for every other client.
//
// An empty expected token accepts every call, whatever the call carries:
// only an agent started without a token file and without a token (the
// unit tests, a development run) reaches it, because expectedToken turns a
// missing or empty token file into an error instead.
func (a *Agent) requireToken(received string) error {
	expected, err := a.expectedToken()
	if err != nil {
		return err
	}

	if expected == "" {
		return nil
	}

	if subtle.ConstantTimeCompare([]byte(received), []byte(expected)) != 1 {
		return errUnauthenticated
	}

	return nil
}

// expectedToken returns the token a call has to carry. The token file is
// read on every call, so a rotated or recreated Secret reaches the agent
// without a restart. An empty token accepts every call: the unit tests and
// a development agent pass none, while the production agent always gets
// the token file of its Pod.
func (a *Agent) expectedToken() (string, error) {
	if a.tokenFile == "" {
		return a.token, nil
	}

	content, err := os.ReadFile(a.tokenFile)
	if err != nil {
		return "", fmt.Errorf("could not read the RPC token file: %w", err)
	}

	token := strings.TrimSpace(string(content))
	if token == "" {
		// An empty file is no way to run without authentication: the
		// controller always writes a token into the Secret.
		return "", errUnauthenticated
	}

	return token, nil
}

// readRPCConfig reads the Config struct of a configure call.
func readRPCConfig(params rpcapi.Agent_configure_Params) (*Config, error) {
	rpcConfig, err := params.Cfg()
	if err != nil {
		return nil, fmt.Errorf("could not read the Config struct: %w", err)
	}

	config := &Config{LeaveTimeoutSeconds: rpcConfig.LeaveTimeoutSeconds()} //nolint:exhaustruct_v5 // Filled in below.

	config.GameVersion, err = rpcConfig.GameVersion()
	if err != nil {
		return nil, fmt.Errorf("could not read the game version: %w", err)
	}

	err = readRPCFiles(rpcConfig, config)
	if err != nil {
		return nil, err
	}

	err = readRPCBackup(rpcConfig, config)
	if err != nil {
		return nil, err
	}

	err = readRPCCredentials(rpcConfig, config)
	if err != nil {
		return nil, err
	}

	return config, nil
}

// readRPCCredentials reads the Discord webhook URLs and the download
// credentials into config.
func readRPCCredentials(rpcConfig rpcapi.Config, config *Config) error {
	err := readRPCDiscordWebhookURLs(rpcConfig, config)
	if err != nil {
		return err
	}

	if rpcConfig.HasDownloadUsername() {
		config.DownloadUsername, err = rpcConfig.DownloadUsername()
		if err != nil {
			return fmt.Errorf("could not read the download username: %w", err)
		}
	}

	if rpcConfig.HasDownloadToken() {
		config.DownloadToken, err = rpcConfig.DownloadToken()
		if err != nil {
			return fmt.Errorf("could not read the download token: %w", err)
		}
	}

	return nil
}

// readRPCDiscordWebhookURLs reads the legacy single Discord webhook URL
// and the URL list into config.
func readRPCDiscordWebhookURLs(rpcConfig rpcapi.Config, config *Config) error {
	if rpcConfig.HasDiscordWebhookURL() {
		webhookURL, err := rpcConfig.DiscordWebhookURL()
		if err != nil {
			return fmt.Errorf("could not read the Discord webhook URL: %w", err)
		}

		config.DiscordWebhookURL = webhookURL
	}

	if !rpcConfig.HasDiscordWebhookURLs() {
		return nil
	}

	urls, err := rpcConfig.DiscordWebhookURLs()
	if err != nil {
		return fmt.Errorf("could not read the Discord webhook URLs: %w", err)
	}

	config.DiscordWebhookURLs = make([]string, 0, urls.Len())

	for index := range urls.Len() {
		webhookURL, err := urls.At(index)
		if err != nil {
			return fmt.Errorf("could not read a Discord webhook URL: %w", err)
		}

		config.DiscordWebhookURLs = append(config.DiscordWebhookURLs, webhookURL)
	}

	return nil
}

// readRPCFiles reads the delivered files into config.
func readRPCFiles(rpcConfig rpcapi.Config, config *Config) error {
	files, err := rpcConfig.Files()
	if err != nil {
		return fmt.Errorf("could not read the files: %w", err)
	}

	config.Files = make([]ConfigFile, 0, files.Len())

	for index := range files.Len() {
		entry := files.At(index)

		name, err := entry.Name()
		if err != nil {
			return fmt.Errorf("could not read a file name: %w", err)
		}

		content, err := entry.Content()
		if err != nil {
			return fmt.Errorf("could not read the content of file %s: %w", name, err)
		}

		config.Files = append(config.Files, ConfigFile{Name: name, Content: string(content)})
	}

	return nil
}

// readRPCBackup reads the backup settings into config. Incomplete
// settings leave the backup disabled, following the schema comment that
// a zero value disables backups.
func readRPCBackup(rpcConfig rpcapi.Config, config *Config) error {
	if !rpcConfig.HasBackup() {
		return nil
	}

	backup, err := rpcConfig.Backup()
	if err != nil {
		return fmt.Errorf("could not read the backup settings: %w", err)
	}

	settings := &BackupSettings{} //nolint:exhaustruct_v5 // Filled in below.

	settings.EndpointURL, err = backup.EndpointURL()
	if err != nil {
		return fmt.Errorf("could not read the backup endpoint URL: %w", err)
	}

	settings.Bucket, err = backup.Bucket()
	if err != nil {
		return fmt.Errorf("could not read the backup bucket: %w", err)
	}

	settings.AccessKeyID, err = backup.AccessKeyID()
	if err != nil {
		return fmt.Errorf("could not read the backup access key id: %w", err)
	}

	settings.SecretAccessKey, err = backup.SecretAccessKey()
	if err != nil {
		return fmt.Errorf("could not read the backup secret access key: %w", err)
	}

	settings.RetentionCount = backup.RetentionCount()
	settings.IntervalSeconds = backup.IntervalSeconds()

	if settings.EndpointURL == "" || settings.Bucket == "" {
		return nil
	}

	config.Backup = settings

	return nil
}

// randomPassword returns a random hex string for the RCON password.
func randomPassword() (string, error) {
	buffer := make([]byte, rconPasswordBytes)

	_, err := rand.Read(buffer)
	if err != nil {
		return "", fmt.Errorf("could not read random bytes: %w", err)
	}

	return hex.EncodeToString(buffer), nil
}

// clampPlayers limits a player count to what the protocol can report.
func clampPlayers(players int) uint16 {
	if players > maxPlayers {
		return uint16(maxPlayers)
	}

	if players < 0 {
		return 0
	}

	return uint16(players)
}

// savePath returns the save file the game is started with.
func (a *Agent) savePath() string {
	return filepath.Join(a.savesDir(), saveFileName)
}

// savesDir returns the directory holding the save files.
func (a *Agent) savesDir() string {
	return filepath.Join(a.saveDir, "saves")
}

// persistStateLocked writes the state file. It must be called with the
// lifecycle lock held.
func (a *Agent) persistStateLocked() error {
	err := saveState(a.saveDir, &persistedState{
		Config:       a.config,
		RconPort:     a.rconPort,
		RconPassword: a.rconPassword,
		Suspended:    a.suspended,
	})
	if err != nil {
		return fmt.Errorf("could not persist the agent state: %w", err)
	}

	return nil
}

// setPhaseLocked records the phase and publishes the status. It must be
// called with the lifecycle lock held.
func (a *Agent) setPhaseLocked(phase rpcapi.Phase) {
	if a.phase != phase {
		a.log.Info("Agent phase changed", "phase", phase.String())
	}

	a.phase = phase
	a.publishLocked()
}

// needsRestart reports whether a game running with the configuration c
// must be restarted to run with other: a game version change or a
// change of the delivered files needs a new process, the other settings
// apply to the running game.
func (c *Config) needsRestart(other *Config) bool {
	return c.GameVersion != other.GameVersion || !slices.Equal(c.Files, other.Files)
}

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

// execSyscall executes the binary, replacing this process.
func execSyscall(path string, argv []string, env []string) error {
	//nolint:gosec // The path is the verified agent upgrade target.
	err := syscall.Exec(path, argv, env)
	if err != nil {
		return fmt.Errorf("could not exec %s: %w", path, err)
	}

	return nil
}
