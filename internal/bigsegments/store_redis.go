package bigsegments

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strconv"

	"github.com/launchdarkly/ld-relay/v8/config"
	"github.com/launchdarkly/ld-relay/v8/internal/sdks"

	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
	"github.com/launchdarkly/go-sdk-common/v3/ldtime"

	"github.com/go-redis/redis/v8"
)

func redisLockKey(prefix string) string {
	return fmt.Sprintf("%s:big_segments_lock", prefix)
}

func redisCursorKey(prefix string) string {
	return fmt.Sprintf("%s:big_segments_cursor", prefix)
}

func redisIncludeKey(prefix string, userHashKey string) string {
	return fmt.Sprintf("%s:big_segment_include:%s", prefix, userHashKey)
}

func redisExcludeKey(prefix string, userHashKey string) string {
	return fmt.Sprintf("%s:big_segment_exclude:%s", prefix, userHashKey)
}

func redisSynchronizedKey(prefix string) string {
	return fmt.Sprintf("%s:big_segments_synchronized_on", prefix)
}

// redisBigSegmentStore implements BigSegmentStore for redis.
type redisBigSegmentStore struct {
	client  redis.UniversalClient
	prefix  string
	loggers ldlog.Loggers
}

// newRedisBigSegmentStore creates an instance of RedisBigSegmentStore.
func newRedisBigSegmentStore(
	redisConfig config.RedisConfig,
	envConfig config.EnvConfig,
	checkOnStartup bool,
	loggers ldlog.Loggers,
) (*redisBigSegmentStore, error) {
	redisURL, prefix := sdks.GetRedisBasicProperties(redisConfig, envConfig)

	opts := redis.UniversalOptions{}

	// Relay's Redis configuration allows setting the server address either as a URL or as a
	// host & port, but our config validation logic simplifies this so that it is always a URL.
	// However, it is still possible to set the Password and TLS options separately from the
	// URL, so we still need to check for those.
	parsed, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, err
	}
	opts.DB = parsed.DB
	opts.Addrs = []string{parsed.Addr}
	opts.Username = parsed.Username
	opts.Password = parsed.Password
	opts.TLSConfig = parsed.TLSConfig
	if redisConfig.Password != "" {
		opts.Password = redisConfig.Password
	}
	if redisConfig.Username != "" {
		opts.Username = redisConfig.Username
	}
	if redisConfig.ConnectTimeout.IsDefined() {
		opts.DialTimeout = redisConfig.ConnectTimeout.GetOrElse(0)
	}
	if redisConfig.ReadTimeout.IsDefined() {
		opts.ReadTimeout = redisConfig.ReadTimeout.GetOrElse(0)
	}
	if redisConfig.TLS && opts.TLSConfig == nil {
		opts.TLSConfig = &tls.Config{
			ServerName: redisConfig.URL.Get().Hostname(),
			MinVersion: tls.VersionTLS12,
		}
	}

	store := redisBigSegmentStore{
		client:  redis.NewUniversalClient(&opts),
		prefix:  prefix,
		loggers: loggers,
	}

	if checkOnStartup {
		err := store.client.Ping(context.Background()).Err()
		if err != nil {
			return nil, err
		}
	}

	store.loggers.SetPrefix("RedisBigSegmentStore:")

	return &store, nil
}

// redisMaxPatchAttempts is how many times applyPatch runs its transaction when another writer
// changes the lock key between WATCH and EXEC.
const redisMaxPatchAttempts = 3

// applyPatch is used to apply updates to the store.
//
// It returns (false, nil) only when the stored cursor does not match the patch's previous
// version. Every other failure is returned as an error, so that the synchronizer backs off
// instead of re-polling immediately with a cursor it cannot advance.
func (r *redisBigSegmentStore) applyPatch(patch bigSegmentPatch) (bool, error) {
	var err error
	for attempt := 0; attempt < redisMaxPatchAttempts; attempt++ {
		var updated bool
		updated, err = r.tryApplyPatch(patch)
		if !errors.Is(err, redis.TxFailedErr) {
			return updated, err
		}
		// Another writer, typically a Relay instance sharing this store, changed the lock key
		// after our WATCH. Its write may have moved the cursor, so the next attempt reads it
		// again before deciding whether this patch still applies.
	}
	return false, fmt.Errorf("big segment patch to version %q kept conflicting with other writers: %w",
		patch.Version, err)
}

// tryApplyPatch makes a single attempt to apply a patch. It returns redis.TxFailedErr if the
// lock key changed between WATCH and EXEC.
func (r *redisBigSegmentStore) tryApplyPatch(patch bigSegmentPatch) (bool, error) {
	ctx := context.Background()

	updated := false

	err := r.client.Watch(ctx, func(tx *redis.Tx) error {
		// Every write of the cursor also writes the lock key in the same transaction, so the
		// WATCH on the lock key makes EXEC fail if the cursor changes after this read.
		cursor, err := tx.Get(ctx, redisCursorKey(r.prefix)).Result()
		if err != nil && err != redis.Nil {
			return err
		}

		// With no stored cursor, only the start of a full synchronization applies. A patch that
		// follows some other version would skip the full synchronization that clearCursor asked
		// for. This matches the DynamoDB store's condition.
		if err == redis.Nil && patch.PreviousVersion != "" {
			return nil
		}
		if err == nil && cursor != patch.PreviousVersion {
			return nil
		}

		// TxPipelined returns redis.TxFailedErr if the watched key changed, a Redis error such as
		// EXECABORT if the server rejected a command while queueing it (OOM, READONLY, NOPERM),
		// the first command's error if one failed during EXEC, or a network error. Redis does not
		// roll back the other commands when one fails during EXEC.
		_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, redisLockKey(r.prefix), "", 0)
			pipe.Set(ctx, redisCursorKey(r.prefix), patch.Version, 0)

			for _, v := range patch.Changes.Included.Add {
				pipe.SAdd(ctx, redisIncludeKey(r.prefix, v), patch.SegmentID)
			}

			for _, v := range patch.Changes.Included.Remove {
				pipe.SRem(ctx, redisIncludeKey(r.prefix, v), patch.SegmentID)
			}

			for _, v := range patch.Changes.Excluded.Add {
				pipe.SAdd(ctx, redisExcludeKey(r.prefix, v), patch.SegmentID)
			}

			for _, v := range patch.Changes.Excluded.Remove {
				pipe.SRem(ctx, redisExcludeKey(r.prefix, v), patch.SegmentID)
			}

			return nil
		})
		if err != nil {
			return err
		}
		updated = true
		return nil
	}, redisLockKey(r.prefix))

	return updated, err
}

func (r *redisBigSegmentStore) getCursor() (string, error) {
	cursor, err := r.client.Get(context.Background(), redisCursorKey(r.prefix)).Result()
	if err == redis.Nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}

	return cursor, nil
}

func (r *redisBigSegmentStore) setSynchronizedOn(synchronizedOn ldtime.UnixMillisecondTime) error {
	unixMilliseconds := strconv.FormatUint(uint64(synchronizedOn), 10)
	return r.client.Set(context.Background(), redisSynchronizedKey(r.prefix), unixMilliseconds, 0).Err()
}

func (r *redisBigSegmentStore) GetSynchronizedOn() (ldtime.UnixMillisecondTime, error) {
	synchronizedOn, err := r.client.Get(context.Background(), redisSynchronizedKey(r.prefix)).Result()
	if err == redis.Nil {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	milliseconds, err := strconv.ParseInt(synchronizedOn, 10, 64)
	if err != nil {
		return 0, err
	}
	return ldtime.UnixMillisecondTime(milliseconds), nil //nolint: gosec
}

func (r *redisBigSegmentStore) clearCursor(expected string) (bool, error) {
	ctx := context.Background()

	cleared := false

	// Watch the lock key, as applyPatch does, so the delete is discarded if a patch lands after
	// the cursor is read, and a patch in progress is discarded if the delete lands first.
	err := r.client.Watch(ctx, func(tx *redis.Tx) error {
		cursor, err := tx.Get(ctx, redisCursorKey(r.prefix)).Result()
		if err == redis.Nil || (err == nil && cursor != expected) {
			return nil
		}
		if err != nil {
			return err
		}

		_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, redisLockKey(r.prefix), "", 0)
			pipe.Del(ctx, redisCursorKey(r.prefix))
			return nil
		})
		if err != nil {
			return err
		}
		cleared = true
		return nil
	}, redisLockKey(r.prefix))
	if err == redis.TxFailedErr {
		return false, nil
	}

	return cleared, err
}

func (r *redisBigSegmentStore) Close() error {
	return r.client.Close()
}
