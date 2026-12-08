package filedata

import (
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/launchdarkly/ld-relay/v9/config"
)

const (
	// This value was chosen as a default after switching from file-watcher event-based monitoring to simple polling.
	// This idea is that polling should react fairly quickly to changes, just as the event-based system did to preserve
	// any use-cases that relied on it. In practice, much longer intervals could likely be chosen.
	defaultMonitoringInterval = 1 * time.Second

	// After a failed load, an unchanged file is retried only once every this many monitoring intervals.
	// Each attempt expands the whole archive, so retrying an invalid file on every tick wastes I/O for
	// as long as it stays invalid. The occasional retry still recovers from failures that had nothing
	// to do with the file, such as TMPDIR being full or briefly unwritable.
	failedLoadRetryMultiplier = 30
)

// ArchiveManager manages the file data source.
//
// That includes reading and unarchiving the data file, watching for changes to the file, and maintaining the
// last known state of the data so that it can determine what environmennts if any are affected by a change.
//
// Relay provides an implementation of the UpdateHandler interface which will be called for all changes that
// it needs to know about.
type ArchiveManager struct {
	filePath           string
	monitoringInterval time.Duration
	failedRetryDelay   time.Duration
	handler            UpdateHandler
	lastKnownEnvs      map[config.EnvironmentID]environmentMetadata
	logger             *slog.Logger
	closeCh            chan struct{}
	closeOnce          sync.Once
}

// ArchiveManagerInterface is an interface containing the public methods of ArchiveManager. This is used
// for test stubbing.
type ArchiveManagerInterface interface {
	io.Closer
}

// NewArchiveManager creates the ArchiveManager instance and attempts to read the initial file data.
//
// If successful, it calls handler.AddEnvironment() for each environment configured in the file, and also
// starts a file watcher to detect updates to the file.
func NewArchiveManager(
	filePath string,
	handler UpdateHandler,
	monitoringInterval time.Duration, // zero = use the default; we set a nonzero brief interval in unit tests
	logger *slog.Logger,
) (*ArchiveManager, error) {
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		return nil, errCannotOpenArchiveFile(filePath, err)
	}

	am := &ArchiveManager{
		filePath:           filePath,
		handler:            handler,
		monitoringInterval: monitoringInterval,
		lastKnownEnvs:      make(map[config.EnvironmentID]environmentMetadata),
		logger:             logger.With("component", "FileDataSource"),
		closeCh:            make(chan struct{}),
	}
	if am.monitoringInterval == 0 {
		am.monitoringInterval = defaultMonitoringInterval
	}
	am.failedRetryDelay = am.monitoringInterval * failedLoadRetryMultiplier

	ar, err := newArchiveReader(filePath)
	if err != nil {
		return nil, err
	}
	defer ar.Close()

	am.updatedArchive(ar)
	go am.monitorForChanges(fileInfo)

	return am, nil
}

// Close shuts down the ArchiveManager.
func (am *ArchiveManager) Close() error {
	am.closeOnce.Do(func() {
		close(am.closeCh)
	})
	return nil
}

func (am *ArchiveManager) monitorForChanges(original os.FileInfo) {
	ticker := time.NewTicker(am.monitoringInterval)
	defer ticker.Stop()

	prevInfo := original
	var lastFailure time.Time // zero while the last load succeeded

	am.logger.Info("monitoring data file for changes", "file", am.filePath, "interval", am.monitoringInterval, "size", original.Size(), "mtime", original.ModTime())

	for {
		select {
		case <-am.closeCh:
			return
		case <-ticker.C:
			nextInfo, err := os.Stat(am.filePath)
			if err != nil {
				if os.IsNotExist(err) {
					am.logger.Error("data file stat failed; file not found", "file", am.filePath)
				} else {
					am.logger.Error("data file stat failed", "error", err)
				}
				continue
			}
			changed := fileMayHaveChanged(prevInfo, nextInfo)
			retryDue := !lastFailure.IsZero() && time.Since(lastFailure) >= am.failedRetryDelay
			if changed || retryDue {
				if changed {
					am.logger.Info("data file has changed", "file", am.filePath, "size", nextInfo.Size(), "mtime", nextInfo.ModTime())
				} else {
					am.logger.Info("retrying data file load after earlier failure", "file", am.filePath)
				}
				// Record the file as seen even if the load fails. A file that is still being copied over
				// non-atomically changes size or mtime when the copy completes, so it is picked up on the
				// next tick; one that stays invalid is not expanded again until it changes or the retry
				// delay passes.
				prevInfo = nextInfo
				reader, err := newArchiveReader(am.filePath)
				if err != nil {
					// A failure here might be a real failure, or it might be that the file is being copied
					// over non-atomically so that we're seeing an invalid partial state.
					am.logger.Warn("data file reload failed; file is invalid or possibly incomplete", "error", err,
						"retryAfter", am.failedRetryDelay)
					lastFailure = time.Now()
					continue
				}
				lastFailure = time.Time{}
				am.logger.Warn("reloaded data from file", "file", am.filePath)
				am.updatedArchive(reader)
				reader.Close()
			} else {
				am.logger.Debug("data file has not changed", "file", am.filePath, "size", nextInfo.Size(), "mtime", nextInfo.ModTime())
			}

			prevInfo = nextInfo
		}
	}
}

func (am *ArchiveManager) updatedArchive(ar *archiveReader) {
	unusedEnvs := make(map[config.EnvironmentID]environmentMetadata)
	for envID, envData := range am.lastKnownEnvs {
		unusedEnvs[envID] = envData
	}
	envIDs := ar.GetEnvironmentIDs()
	if len(envIDs) == 0 {
		am.logger.Warn("the data file does not contain any environments; check your configuration")
	}
	for _, envID := range envIDs {
		envMetadata, err := ar.GetEnvironmentMetadata(envID)
		if err != nil {
			am.logger.Error("found invalid data for environment; skipping this environment", "envID", envID)
			continue
		}
		if envMetadata.params.EnvID != envID {
			// The environment is registered under the ID inside the file, but tracked and later deleted
			// under the ID from the file name. If they differed, a reload that dropped the file would
			// delete the wrong ID and leave the registered environment behind.
			am.logger.Warn("ignoring environment data whose envId did not match the archive file name",
				"envId", envMetadata.params.EnvID, "fileNameEnvId", envID)
			continue
		}
		envName := envMetadata.params.Identifiers.GetDisplayName()
		delete(unusedEnvs, envID)
		if old, found := am.lastKnownEnvs[envID]; found {
			// Updating an existing environment
			if old.dataID == envMetadata.dataID && old.version == envMetadata.version {
				// Neither the metadata nor the SDK data has changed
				continue
			}
			ae := ArchiveEnvironment{Params: envMetadata.params}
			if old.dataID != envMetadata.dataID {
				// Reload the SDK data only if it has changed
				ae.SDKData, err = ar.GetEnvironmentSDKData(envID)
				if err != nil {
					am.logger.Error("found invalid data for environment; skipping this environment", "envID", envID)
					continue
				}
			}
			am.logger.Info("updated environment", "envID", envID, "envName", envName)
			if err := am.handler.UpdateEnvironment(ae); err != nil {
				// The handler would not apply this environment, so do not advance what we have
				// recorded for it. lastKnownEnvs is the only thing that decides whether a reload
				// counts as a change: the check at the top of this loop compares each environment's
				// version and data ID against the entry recorded here and skips it when both match.
				//
				// An operator correcting a refused environment by hand has no reason to bump its
				// version, and the flag data it points at need not change either. Recording the
				// refused archive's metadata would make the corrected file compare equal, so it
				// would be skipped and the correction would never be applied. Leaving the previous
				// entry in place means the corrected file still differs from it, so it is offered to
				// the handler again.
				continue
			}
		} else {
			// Adding a new environment
			ae := ArchiveEnvironment{Params: envMetadata.params}
			ae.SDKData, err = ar.GetEnvironmentSDKData(envID)
			if err != nil {
				am.logger.Error("found invalid data for environment; skipping this environment", "envID", envID)
				continue
			}
			am.logger.Info("added environment", "envID", envID, "envName", envName)
			if err := am.handler.AddEnvironment(ae); err != nil {
				// The handler refused the environment, so it does not exist as far as Relay is
				// concerned. Recording its metadata would leave lastKnownEnvs claiming we have an
				// environment we never created, and the next reload would take the update branch
				// above and compare versions rather than trying to add it again. Recording nothing
				// keeps it absent, so a corrected archive arrives here as a new environment.
				continue
			}
		}
		am.lastKnownEnvs[envID] = envMetadata
	}
	for envID, envData := range unusedEnvs {
		// Delete any environments that are no longer in the file
		// Delete under the ID the environment was registered with, not the map key.
		am.logger.Info("removed environment", "envID", envData.params.EnvID, "envName", envData.params.Identifiers.GetDisplayName())
		delete(am.lastKnownEnvs, envID)
		am.handler.DeleteEnvironment(envData.params.EnvID)
	}
}

func fileMayHaveChanged(oldInfo, newInfo os.FileInfo) bool {
	return oldInfo.ModTime() != newInfo.ModTime() || oldInfo.Size() != newInfo.Size()
}
