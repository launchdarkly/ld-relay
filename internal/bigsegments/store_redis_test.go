//go:build big_segment_external_store_tests
// +build big_segment_external_store_tests

package bigsegments

import (
	"context"
	"testing"

	"github.com/launchdarkly/ld-relay/v8/config"

	"github.com/launchdarkly/go-configtypes"
	"github.com/launchdarkly/go-sdk-common/v3/ldlog"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-redis/redis/v8"
)

const (
	envKey     = "abc"
	testPrefix = "prefix"
)

func TestRedisGenericAll(t *testing.T) {
	testGenericAll(t, withRedisStoreGeneric)
}

func makeStore(t *testing.T) *redisBigSegmentStore {
	redisConfig := config.RedisConfig{}
	redisConfig.URL, _ = configtypes.NewOptURLAbsoluteFromString("redis://127.0.0.1:6379")
	store, err := newRedisBigSegmentStore(redisConfig, config.EnvConfig{Prefix: testPrefix}, true, ldlog.NewDisabledLoggers())
	require.NoError(t, err)
	require.NoError(t, store.client.FlushAll(context.Background()).Err())
	return store
}

func withRedisStoreGeneric(t *testing.T, action func(BigSegmentStore, bigSegmentOperations)) {
	store := makeStore(t)
	defer store.Close()
	action(store, redisMakeOperations(store))
}

func redisMakeOperations(store *redisBigSegmentStore) bigSegmentOperations {
	return bigSegmentOperations{
		isUserIncluded: func(segmentKey string, userKey string) (bool, error) {
			return store.client.SIsMember(context.Background(), redisIncludeKey(testPrefix, userKey), segmentKey).Result()
		},
		isUserExcluded: func(segmentKey string, userKey string) (bool, error) {
			return store.client.SIsMember(context.Background(), redisExcludeKey(testPrefix, userKey), segmentKey).Result()
		},
	}
}

// beforeExecHook runs a function just before the client sends a MULTI/EXEC transaction, which
// is after the transaction's WATCH and cursor read.
type beforeExecHook struct {
	beforeExec func()
}

func (h beforeExecHook) BeforeProcess(ctx context.Context, _ redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (h beforeExecHook) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (h beforeExecHook) BeforeProcessPipeline(ctx context.Context, cmds []redis.Cmder) (context.Context, error) {
	if len(cmds) > 0 && cmds[0].Name() == "multi" {
		h.beforeExec()
	}
	return ctx, nil
}

func (h beforeExecHook) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

func TestRedisApplyPatchRetriesWhenAnotherWriterTouchesTheLock(t *testing.T) {
	store := makeStore(t)
	defer store.Close()
	other := makeStore(t)
	defer other.Close()

	attempts := 0
	store.client.AddHook(beforeExecHook{beforeExec: func() {
		attempts++
		if attempts == 1 {
			require.NoError(t, other.client.Set(context.Background(), redisLockKey(testPrefix), "", 0).Err())
		}
	}})
	patch := newPatchBuilder("segment.g1", "v1", "").addIncludes("user1").build()

	// Apply a patch while another writer changes the lock key, but not the cursor, before EXEC.
	success, err := store.applyPatch(patch)

	// The second attempt finds the cursor unchanged and applies the patch.
	require.NoError(t, err)
	assert.True(t, success)
	assert.Equal(t, 2, attempts)
	cursor, err := store.getCursor()
	require.NoError(t, err)
	assert.Equal(t, "v1", cursor)
	included, err := redisMakeOperations(store).isUserIncluded("segment.g1", "user1")
	require.NoError(t, err)
	assert.True(t, included)
}

func TestRedisApplyPatchIsNotAppliedWhenAnotherWriterAdvancesTheCursor(t *testing.T) {
	store := makeStore(t)
	defer store.Close()
	other := makeStore(t)
	defer other.Close()

	store.client.AddHook(beforeExecHook{beforeExec: func() {
		_, err := other.client.TxPipelined(context.Background(), func(pipe redis.Pipeliner) error {
			pipe.Set(context.Background(), redisLockKey(testPrefix), "", 0)
			pipe.Set(context.Background(), redisCursorKey(testPrefix), "other-version", 0)
			return nil
		})
		require.NoError(t, err)
	}})
	patch := newPatchBuilder("segment.g1", "v2", "v1").addIncludes("user1").build()
	require.NoError(t, store.client.Set(context.Background(), redisCursorKey(testPrefix), "v1", 0).Err())

	// Apply a patch while another writer moves the cursor past the patch's previous version.
	success, err := store.applyPatch(patch)

	// The patch is reported as not applied, and the other writer's cursor is kept.
	require.NoError(t, err)
	assert.False(t, success)
	cursor, err := store.getCursor()
	require.NoError(t, err)
	assert.Equal(t, "other-version", cursor)
	included, err := redisMakeOperations(store).isUserIncluded("segment.g1", "user1")
	require.NoError(t, err)
	assert.False(t, included)
}

func TestRedisApplyPatchReturnsErrorWhenConflictsPersist(t *testing.T) {
	store := makeStore(t)
	defer store.Close()
	other := makeStore(t)
	defer other.Close()

	store.client.AddHook(beforeExecHook{beforeExec: func() {
		require.NoError(t, other.client.Set(context.Background(), redisLockKey(testPrefix), "", 0).Err())
	}})
	patch := newPatchBuilder("segment.g1", "v1", "").addIncludes("user1").build()

	// Apply a patch while another writer changes the lock key before every EXEC.
	success, err := store.applyPatch(patch)

	// The conflict is returned as an error and nothing is written.
	assert.ErrorIs(t, err, redis.TxFailedErr)
	assert.False(t, success)
	cursor, err := store.getCursor()
	require.NoError(t, err)
	assert.Equal(t, "", cursor)
}

func TestRedisApplyPatchReturnsErrorWhenRedisRejectsAQueuedCommand(t *testing.T) {
	admin := makeStore(t)
	defer admin.Close()
	require.NoError(t, admin.client.Do(context.Background(),
		"ACL", "SETUSER", "bigseg-no-sadd", "on", ">password", "~*", "&*", "+@all", "-sadd").Err())
	defer admin.client.Do(context.Background(), "ACL", "DELUSER", "bigseg-no-sadd")

	redisConfig := config.RedisConfig{Username: "bigseg-no-sadd", Password: "password"}
	redisConfig.URL, _ = configtypes.NewOptURLAbsoluteFromString("redis://127.0.0.1:6379")
	store, err := newRedisBigSegmentStore(redisConfig, config.EnvConfig{Prefix: testPrefix}, true, ldlog.NewDisabledLoggers())
	require.NoError(t, err)
	defer store.Close()

	patch := newPatchBuilder("segment.g1", "v1", "").addIncludes("user1").build()

	// Apply a patch that needs a command the user is not allowed to run, so Redis
	// discards the transaction.
	success, err := store.applyPatch(patch)

	// The failure is returned as an error and the cursor is not advanced.
	assert.Error(t, err)
	assert.False(t, success)
	cursor, err := admin.getCursor()
	require.NoError(t, err)
	assert.Equal(t, "", cursor)
}

func TestRedisApplyPatchReturnsErrorWhenACommandFailsDuringExec(t *testing.T) {
	store := makeStore(t)
	defer store.Close()

	require.NoError(t, store.client.Set(context.Background(), redisIncludeKey(testPrefix, "user1"), "not a set", 0).Err())
	patch := newPatchBuilder("segment.g1", "v1", "").addIncludes("user1").build()

	// Apply a patch whose SADD hits a key of the wrong type.
	success, err := store.applyPatch(patch)

	// The failure is returned as an error.
	assert.Error(t, err)
	assert.False(t, success)
}
