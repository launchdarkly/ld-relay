package filedata

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	helpers "github.com/launchdarkly/go-test-helpers/v3"

	"log/slog"

	"github.com/launchdarkly/ld-relay/v9/config"
	"github.com/launchdarkly/ld-relay/v9/internal/logging/logtest"
)

func TestStartWithValidFile(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, allTestEnvs...)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(allTestEnvs...)
	})
}

func TestStartWithMissingFile(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {}, func(p archiveManagerTestParams) {
		require.Error(t, p.archiveManagerError)
		assert.Contains(t, p.archiveManagerError.Error(), "unable to read file data source")
		assert.Contains(t, p.archiveManagerError.Error(), "no such file")
	})
}

func TestStartWithMalformedFile(t *testing.T) {
	archiveManagerTest(t, writeMalformedArchive, func(p archiveManagerTestParams) {
		require.Error(t, p.archiveManagerError)
	})
}

func TestStartWithFileWithBadChecksum(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, makeChecksumFileInvalidInArchive, allTestEnvs...)
	}, func(p archiveManagerTestParams) {
		require.Error(t, p.archiveManagerError)
		assert.Contains(t, p.archiveManagerError.Error(), "checksum of environments did not match")
	})
}

func TestStartWithFileWithNoEnvironments(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)
		assert.True(t, p.mockLog.HasMessage(slog.LevelWarn, "does not contain any environments"))
	})
}

func TestStartWithFileWithOneBadEnvironment(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, func(dirPath string) {
			badData := []byte("that doesn't look like anything to me")
			require.NoError(t, os.WriteFile(envMetadataFilePath(dirPath, testEnv1.rep.EnvID), badData, 0660))
			rehash(dirPath, testEnv1.rep.EnvID, testEnv2.rep.EnvID)
		}, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)
		assert.True(t, p.mockLog.HasMessage(slog.LevelError, "found invalid data for environment"))
		p.expectEnvironmentsAdded(testEnv2)
	})
}

func TestDefaultRetryInterval(t *testing.T) {
	helpers.WithTempFile(func(filePath string) {
		writeArchive(t, filePath, false, nil)

		logger, _ := logtest.NewMockLogger()

		messageHandler := newTestMessageHandler()

		archiveManager, err := NewArchiveManager(
			filePath,
			messageHandler,
			0,
			logger,
		)
		require.NoError(t, err)
		defer archiveManager.Close()

		assert.Equal(t, defaultMonitoringInterval, archiveManager.monitoringInterval)
	})
}

func TestFileUpdatedWithValidDataAddedEnvironment(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1)

		writeAtomicArchive(t, p.filePath, false, nil, testEnv1, testEnv2)

		p.expectEnvironmentsAdded(testEnv2)
		p.expectReloaded()
	})
}

func TestFileAtomicUpdatedWithValidDataAddedEnvironment(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeAtomicArchive(t, filePath, false, nil, testEnv1)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1)

		writeAtomicArchive(t, p.filePath, false, nil, testEnv1, testEnv2)

		p.expectEnvironmentsAdded(testEnv2)
		p.expectReloaded()

		writeAtomicArchive(t, p.filePath, false, nil, testEnv1)

		p.expectEnvironmentsDeleted(testEnv2.id())
		p.expectReloaded()
	})
}

func TestFileUpdatedWithValidDataUpdatedEnvironmentMetadataOnly(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		testEnv1a := testEnv1.withMetadataChange()
		writeAtomicArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

		p.expectEnvironmentsUpdated(testEnv1a.withoutSDKData())
		p.expectReloaded()
	})
}

func TestFileUpdatedWithValidDataUpdatedEnvironmentSDKData(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		testEnv1a := testEnv1.withSDKDataChange()
		writeAtomicArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

		p.expectEnvironmentsUpdated(testEnv1a)
		p.expectReloaded()
	})
}

func TestFileUpdatedWithValidDataDeletedEnvironment(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		writeAtomicArchive(t, p.filePath, false, nil, testEnv2)

		p.expectEnvironmentsDeleted(testEnv1.rep.EnvID)
		p.expectReloaded()
	})
}

func TestFileUpdatedWithInvalidDataAndDoesNotBecomeValid(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		writeMalformedArchive(p.filePath)

		requireLogMessage(t, p.mockLog, slog.LevelWarn, "data file reload failed")

		p.requireNoMoreMessages()
	})
}

func TestFileUpdatedWithInvalidDataAndThenValidData(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		writeMalformedArchive(p.filePath)

		requireLogMessage(t, p.mockLog, slog.LevelWarn, "file is invalid")

		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		writeAtomicArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

		// The valid archive replaces the malformed one, so the manager must recover from the failed reload.

		p.expectEnvironmentsUpdated(testEnv1a)
		p.expectReloaded()
	})
}

func TestFileDeletedAndThenRecreatedWithValidData(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		require.NoError(t, os.Remove(p.filePath))

		requireLogMessage(t, p.mockLog, slog.LevelError, "not found")

		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		writeAtomicArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

		p.expectEnvironmentsUpdated(testEnv1a)
		p.expectReloaded()
	})
}

func TestFileDeletedAndThenRecreatedWithInvalidDataAndThenValidData(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		require.NoError(t, os.Remove(p.filePath))

		requireLogMessage(t, p.mockLog, slog.LevelError, "not found")

		writeMalformedArchive(p.filePath)

		requireLogMessage(t, p.mockLog, slog.LevelWarn, "file is invalid")

		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		writeAtomicArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

		p.expectEnvironmentsUpdated(testEnv1a)
		p.expectReloaded()
	})
}

func requireLogMessage(t *testing.T, mockLog *logtest.MockHandler, level slog.Level, expectedSubstring string) {
	require.Eventuallyf(t, func() bool {
		warnings := mockLog.Messages(level)
		for _, w := range warnings {
			if strings.Contains(w, expectedSubstring) {
				return true
			}
		}
		return false
	}, time.Second*5, time.Millisecond*100, "wanted log message (%s) containing %q", level, expectedSubstring)
}

func TestRefusedEnvironmentIsRetriedWhenACorrectedFileKeepsTheSameVersion(t *testing.T) {
	// An operator who hand-fixes an environment in the archive has no reason to bump its version, and
	// the data file keeps the same data ID. Recording a refused archive's version would make the next
	// pass treat the corrected file as unchanged and skip it, so the fix would never land without a
	// restart. The version is recorded only once the handler accepts the environment.
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)
		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		// The handler refuses testEnv1, standing in for a malformed credential payload.
		p.messageHandler.refuseEnvironment(testEnv1.rep.EnvID, errors.New("malformed credential payload"))

		testEnv1a := testEnv1.withMetadataChange()
		writeAtomicArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)
		p.expectEnvironmentsUpdated(testEnv1a.withoutSDKData())
		p.expectReloaded()

		// The operator corrects the archive. The content is the same shape as the refused one, so the
		// environment's version and data ID are unchanged; only the file's mtime moves.
		p.messageHandler.acceptEnvironment(testEnv1.rep.EnvID)
		writeAtomicArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

		p.expectEnvironmentsUpdated(testEnv1a.withoutSDKData())
		p.expectReloaded()
	})
}

func countLogMessages(mockLog *logtest.MockHandler, level slog.Level, substr string) int {
	n := 0
	for _, m := range mockLog.Messages(level) {
		if strings.Contains(m, substr) {
			n++
		}
	}
	return n
}

func TestUnchangedInvalidFileIsNotReloadedOnEveryTick(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)
		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		writeMalformedArchive(p.filePath)
		// Poll tightly so that the ticks below all fall well inside the retry delay.
		require.Eventually(t, func() bool {
			return countLogMessages(p.mockLog, slog.LevelWarn, "data file reload failed") > 0
		}, 5*time.Second, time.Millisecond)

		// Ten monitoring ticks, a third of the retry delay. Each extra attempt would expand the archive
		// again.
		time.Sleep(testMonitoringInterval * 10)
		assert.Equal(t, 1, countLogMessages(p.mockLog, slog.LevelWarn, "data file reload failed"))
		requireNoArchiveTempDirs(t, tempDir)
		p.requireNoMoreMessages()
	})
}

func TestFileIsReloadedWhenNonAtomicCopyCompletes(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)
		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		fullPath := filepath.Join(t.TempDir(), "full.tar")
		writeArchive(t, fullPath, false, nil, testEnv1a, testEnv2)
		full, err := os.ReadFile(fullPath)
		require.NoError(t, err)

		// The copy is caught partway through: the manager sees an incomplete file and fails to load it.
		require.NoError(t, os.WriteFile(p.filePath, full[:len(full)/2], 0o600))
		requireLogMessage(t, p.mockLog, slog.LevelWarn, "data file reload failed")

		// The copy finishes in place, which changes the file's size.
		require.NoError(t, os.WriteFile(p.filePath, full, 0o600))

		p.expectEnvironmentsUpdated(testEnv1a)
		p.expectReloaded()
	})
}

func TestUnchangedFileIsRetriedAfterFailureUnrelatedToFile(t *testing.T) {
	// A load can fail for reasons that have nothing to do with the file, such as TMPDIR being full.
	// The file does not change again, so only the periodic retry can pick it up.
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)
		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		stagedPath := p.filePath + ".staged"
		writeArchive(t, stagedPath, false, nil, testEnv1a, testEnv2)

		missingTempDir := filepath.Join(t.TempDir(), "missing")
		t.Setenv("TMPDIR", missingTempDir)
		require.NoError(t, os.Rename(stagedPath, p.filePath))
		requireLogMessage(t, p.mockLog, slog.LevelWarn, "data file reload failed")

		require.NoError(t, os.Mkdir(missingTempDir, 0o700))

		p.expectEnvironmentsUpdated(testEnv1a)
		p.expectReloaded()
		assert.True(t, p.mockLog.HasMessage(slog.LevelInfo, "retrying data file load"))
	})
}

func TestStartWithEnvironmentWhoseEnvIDDoesNotMatchFileName(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, func(dirPath string) {
			renameEnvFilesInArchive(dirPath, testEnv1.id(), "rogue", testEnv2.id())
		}, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv2)
		requireMismatchWarning(t, p.mockLog, testEnv1.id(), "rogue")
	})
}

func TestFileUpdatedWithEnvironmentWhoseEnvIDDoesNotMatchFileName(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		writeAtomicArchive(t, p.filePath, false, func(dirPath string) {
			renameEnvFilesInArchive(dirPath, testEnv1.id(), "rogue", testEnv2.id())
		}, testEnv1, testEnv2)

		// The mismatched entry is skipped, so the environment it was previously loaded as is torn
		// down under the identity that it was registered with.
		msg := p.requireMessage()
		require.NotNil(t, msg.delete)
		assert.Equal(t, testEnv1.id(), msg.delete.EnvironmentID)
		p.requireNoMoreMessages()
		requireMismatchWarning(t, p.mockLog, testEnv1.id(), "rogue")
	})
}

func requireMismatchWarning(t *testing.T, mockLog *logtest.MockHandler, envID, fileNameEnvID config.EnvironmentID) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, e := range mockLog.EntriesForLevel(slog.LevelWarn) {
			if strings.Contains(e.Message, "did not match the archive file name") &&
				fmt.Sprint(e.Attrs["envId"]) == string(envID) && fmt.Sprint(e.Attrs["fileNameEnvId"]) == string(fileNameEnvID) {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "wanted envId mismatch warning for %s/%s", envID, fileNameEnvID)
}
