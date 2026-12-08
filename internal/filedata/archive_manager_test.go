package filedata

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	helpers "github.com/launchdarkly/go-test-helpers/v3"

	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
	"github.com/launchdarkly/go-sdk-common/v3/ldlogtest"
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
		p.mockLog.AssertMessageMatch(t, true, ldlog.Warn, logMsgNoEnvs)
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
		p.mockLog.AssertMessageMatch(t, true, ldlog.Error, fmt.Sprintf(logMsgBadEnvData, testEnv1.rep.EnvID))
		p.expectEnvironmentsAdded(testEnv2)
	})
}

func TestDefaultRetryInterval(t *testing.T) {
	helpers.WithTempFile(func(filePath string) {
		writeArchive(t, filePath, false, nil)

		mockLog := ldlogtest.NewMockLog()
		defer mockLog.DumpIfTestFailed(t)

		messageHandler := newTestMessageHandler()

		archiveManager, err := NewArchiveManager(
			filePath,
			messageHandler,
			0,
			mockLog.Loggers,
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

		writeArchive(t, p.filePath, false, nil, testEnv1, testEnv2)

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
		writeArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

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
		writeArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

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

		writeArchive(t, p.filePath, false, nil, testEnv2)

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

		requireLogMessage(t, p.mockLog, ldlog.Warn, "Data file reload failed")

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

		requireLogMessage(t, p.mockLog, ldlog.Warn, "file is invalid")

		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		writeArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

		// Because writeArchive updates the file in-place, we expect several file watch events to be triggered
		// in a row as the data is written incrementally, so this should exercise our logic for retrying after
		// consecutive errors.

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

		requireLogMessage(t, p.mockLog, ldlog.Error, "not found")

		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		writeArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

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

		requireLogMessage(t, p.mockLog, ldlog.Error, "not found")

		writeMalformedArchive(p.filePath)

		requireLogMessage(t, p.mockLog, ldlog.Warn, "file is invalid")

		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		writeArchive(t, p.filePath, false, nil, testEnv1a, testEnv2)

		p.expectEnvironmentsUpdated(testEnv1a)
		p.expectReloaded()
	})
}

func TestUnchangedInvalidFileIsNotReExtractedOnEveryTick(t *testing.T) {
	tempDirPath := t.TempDir()
	t.Setenv("TMPDIR", tempDirPath)

	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1)

		writeMalformedArchive(p.filePath)
		// Poll tightly so that the ticks below all fall well inside the retry delay.
		require.Eventually(t, func() bool {
			return countLogMessages(p.mockLog, ldlog.Warn, "file is invalid") > 0
		}, 5*time.Second, time.Millisecond)

		// Ten monitoring ticks, a third of the retry delay. Each extra attempt would expand the archive
		// again.
		time.Sleep(testMonitoringInterval * 10)
		assert.Equal(t, 1, countLogMessages(p.mockLog, ldlog.Warn, "file is invalid"))
		assert.Equal(t, 0, countTempArchiveDirs(t, tempDirPath))

		// A subsequent change to the file must still be picked up.
		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		writeArchive(t, p.filePath, false, nil, testEnv1a)

		p.expectEnvironmentsUpdated(testEnv1a)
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
		p.mockLog.AssertMessageMatch(t, true, ldlog.Warn,
			regexp.QuoteMeta(fmt.Sprintf(logMsgEnvHasWrongID, testEnv1.id(), "rogue")))
	})
}

func TestFileUpdatedWithEnvironmentWhoseEnvIDDoesNotMatchFileName(t *testing.T) {
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1, testEnv2)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)

		p.expectEnvironmentsAdded(testEnv1, testEnv2)

		writeArchive(t, p.filePath, false, func(dirPath string) {
			renameEnvFilesInArchive(dirPath, testEnv1.id(), "rogue", testEnv2.id())
		}, testEnv1, testEnv2)

		// The mismatched entry is skipped, so testEnv1 is no longer in the file and is removed. This
		// does not show which ID the delete uses: the map key and params.EnvID are both testEnv1's here.
		msg := p.requireMessage()
		require.NotNil(t, msg.delete)
		assert.Equal(t, testEnv1.id(), msg.delete.EnvironmentID)
		p.mockLog.AssertMessageMatch(t, true, ldlog.Warn,
			regexp.QuoteMeta(fmt.Sprintf(logMsgEnvHasWrongID, testEnv1.id(), "rogue")))
	})
}

func TestUnchangedFileIsRetriedAfterFailureUnrelatedToFile(t *testing.T) {
	// A load can fail for reasons that have nothing to do with the file, such as TMPDIR being full.
	// The file does not change again, so only the periodic retry can pick it up.
	archiveManagerTest(t, func(filePath string) {
		writeArchive(t, filePath, false, nil, testEnv1)
	}, func(p archiveManagerTestParams) {
		require.NoError(t, p.archiveManagerError)
		p.expectEnvironmentsAdded(testEnv1)

		testEnv1a := testEnv1.withMetadataChange().withSDKDataChange()
		stagedPath := p.filePath + ".staged"
		writeArchive(t, stagedPath, false, nil, testEnv1a)

		missingTempDir := filepath.Join(t.TempDir(), "missing")
		t.Setenv("TMPDIR", missingTempDir)
		require.NoError(t, os.Rename(stagedPath, p.filePath))
		requireLogMessage(t, p.mockLog, ldlog.Warn, "file is invalid")

		require.NoError(t, os.Mkdir(missingTempDir, 0o700))

		p.expectEnvironmentsUpdated(testEnv1a)
		requireLogMessage(t, p.mockLog, ldlog.Info, "Retrying data file")
	})
}

func countLogMessages(mockLog *ldlogtest.MockLog, level ldlog.LogLevel, expectedSubstring string) int {
	count := 0
	for _, message := range mockLog.GetOutput(level) {
		if strings.Contains(message, expectedSubstring) {
			count++
		}
	}
	return count
}

func requireLogMessage(t *testing.T, mockLog *ldlogtest.MockLog, level ldlog.LogLevel, expectedSubstring string) {
	require.Eventuallyf(t, func() bool {
		warnings := mockLog.GetOutput(level)
		for _, w := range warnings {
			if strings.Contains(w, expectedSubstring) {
				return true
			}
		}
		return false
	}, time.Second*5, time.Millisecond*100, "wanted log message (%s) containing %q", level, expectedSubstring)
}
