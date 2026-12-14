package bigsegments

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/launchdarkly/ld-relay/v8/config"
	"github.com/launchdarkly/ld-relay/v8/internal/httpconfig"
	"github.com/launchdarkly/ld-relay/v8/internal/retry"

	es "github.com/launchdarkly/eventsource"
	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
	"github.com/launchdarkly/go-sdk-common/v3/ldtime"
)

const (
	unboundedPollPath      = "/sdk/big-segments/revisions"
	unboundedStreamPath    = "/big-segments"
	streamReadTimeout      = 5 * time.Minute
	revisionsPollTimeout   = 90 * time.Second
	synchronizedOnInterval = 30 * time.Second

	// The retry binding for this component. A failure that is unlikely to correct itself
	// soon, such as a rejected SDK key, moves the synchronizer from the normal delays to
	// the extended ones. It keeps retrying either way, because an operator can make the key
	// valid again without Relay knowing.
	//
	// The extended ceiling bounds how much load a whole fleet of Relay Proxy instances puts
	// on a service that is rejecting every request. The Relay Proxy reports big segment
	// data as potentially stale well before then, so a long wait stays visible: read
	// bigSegmentsStaleThreshold in the status resource.
	retryInitialDelay         = 10 * time.Second
	retryNormalCeiling        = 30 * time.Second
	retryExtendedInitialDelay = 5 * time.Minute
	retryExtendedCeiling      = time.Hour

	// How long the synchronizer must keep the store marked as synchronized before its retry
	// state returns to the normal delays. The synchronizer marks the store on every stream
	// message and at least every synchronizedOnInterval, so this is two of those marks.
	retryResetThreshold = 60 * time.Second

	segmentUpdatesChannelBufferSize = 20
)

// BigSegmentSynchronizer synchronizes big segment state for a given environment.
type BigSegmentSynchronizer interface {
	// Start begins synchronization of an environment.
	//
	// This method does not block.
	//
	// If the BigSegmentSynchronizer has already been started, or has been closed, this has no effect.
	Start()

	// HasSynced returns true if the synchronizer has ever successfully synced the data.
	//
	// We use this to determine whether Relay's internal SDK instances should bother trying to query
	// big segments metadata. If we haven't yet written any metadata, then trying to do so would
	// produce useless errors.
	HasSynced() bool

	// SegmentUpdatesCh returns a channel for notifications about segment data updates.
	//
	// Each value posted to this channel represents a batch of updates that the synchronizer has
	// applied. The caller is responsible for reading the channel to avoid blocking the
	// synchronizer.
	SegmentUpdatesCh() <-chan UpdatesSummary

	// Close ends synchronization of an environment.
	//
	// This method does not block.
	//
	// The BigSegmentSynchronizer cannot be restarted after calling Close.
	Close()
}

// UpdatesSummary describes a batch of updates that the synchronizer has applied.
type UpdatesSummary struct {
	// SegmentKeysUpdated is a slice of segment keys (plain keys as used by the SDK-- not segment
	// IDs, i.e. there is no generation suffix).
	SegmentKeysUpdated []string
}

// BigSegmentSynchronizerFactory creates an implementation of BigSegmentSynchronizer. We
// only use a single implementation in real life, but this allows us to use a mock one
// in tests. Calling the factory does not automatically start the synchronizer.
type BigSegmentSynchronizerFactory func(
	httpConfig httpconfig.HTTPConfig,
	store BigSegmentStore,
	pollURI string,
	streamURI string,
	envID config.EnvironmentID,
	sdkKey config.SDKKey,
	loggers ldlog.Loggers,
	logPrefix string,
) BigSegmentSynchronizer

// defaultBigSegmentSynchronizer is the standard implementation of BigSegmentSynchronizer.
type defaultBigSegmentSynchronizer struct {
	httpConfig httpconfig.HTTPConfig
	store      BigSegmentStore
	pollURI    string
	streamURI  string
	envID      config.EnvironmentID
	sdkKey     config.SDKKey
	// retryStrategy decides how long to wait after each failed synchronization. Only the
	// syncSupervisor goroutine touches it, so it needs no lock: sync, consumeStream and
	// setSynced all run on that goroutine.
	retryStrategy      *retry.Strategy
	segmentUpdatesChan chan UpdatesSummary
	hasSynced          bool
	syncedLock         sync.RWMutex
	startOnce          sync.Once
	closeChan          chan struct{}
	closeOnce          sync.Once
	loggers            ldlog.Loggers
}

type segmentChangesSummary map[string]struct{}

type applyPatchesResult struct {
	totalPatchesCount   int
	patchesAppliedCount int
	segmentsUpdated     segmentChangesSummary
	// rejectedPreviousVersion is the PreviousVersion of the patch the store refused, if any.
	rejectedPreviousVersion string
}

// DefaultBigSegmentSynchronizerFactory creates the default implementation of BigSegmentSynchronizer.
func DefaultBigSegmentSynchronizerFactory(
	httpConfig httpconfig.HTTPConfig,
	store BigSegmentStore,
	pollURI string,
	streamURI string,
	envID config.EnvironmentID,
	sdkKey config.SDKKey,
	loggers ldlog.Loggers,
	logPrefix string,
) BigSegmentSynchronizer {
	return newDefaultBigSegmentSynchronizer(httpConfig, store, pollURI, streamURI, envID, sdkKey, loggers, logPrefix)
}

func newDefaultBigSegmentSynchronizer(
	httpConfig httpconfig.HTTPConfig,
	store BigSegmentStore,
	pollURI string,
	streamURI string,
	envID config.EnvironmentID,
	sdkKey config.SDKKey,
	loggers ldlog.Loggers,
	logPrefix string,
) *defaultBigSegmentSynchronizer {
	s := defaultBigSegmentSynchronizer{
		httpConfig:         httpConfig,
		store:              store,
		pollURI:            strings.TrimSuffix(pollURI, "/") + unboundedPollPath,
		streamURI:          strings.TrimSuffix(streamURI, "/") + unboundedStreamPath,
		envID:              envID,
		sdkKey:             sdkKey,
		retryStrategy:      retry.NewStrategy(defaultRetryConfig()),
		segmentUpdatesChan: make(chan UpdatesSummary, segmentUpdatesChannelBufferSize),
		closeChan:          make(chan struct{}),
		loggers:            loggers,
	}

	if logPrefix != "" {
		logPrefix += " "
	}
	logPrefix += "BigSegmentSynchronizer:"
	s.loggers.SetPrefix(logPrefix)

	return &s
}

type httpStatusError struct {
	statusCode int
}

func (m httpStatusError) Error() string {
	return fmt.Sprintf("HTTP error %d", m.statusCode)
}

// errStoreRejectedPatch means the store refused a patch that follows its cursor, so the
// problem is in the store rather than in the poll response.
var errStoreRejectedPatch = errors.New("big segment store did not apply a patch that follows its cursor")

// brokenChainError means a poll returned patches, but the first one does not follow the
// stored cursor, so none could be applied.
type brokenChainError struct {
	cursor          string
	previousVersion string
}

func (e *brokenChainError) Error() string {
	return fmt.Sprintf("poll response does not follow stored cursor %q (first patch follows %q)",
		e.cursor, e.previousVersion)
}

func (s *defaultBigSegmentSynchronizer) Start() {
	s.startOnce.Do(func() {
		go s.syncSupervisor()
	})
}

func (s *defaultBigSegmentSynchronizer) HasSynced() bool {
	s.syncedLock.RLock()
	ret := s.hasSynced
	s.syncedLock.RUnlock()
	return ret
}

func (s *defaultBigSegmentSynchronizer) SegmentUpdatesCh() <-chan UpdatesSummary {
	return s.segmentUpdatesChan
}

func (s *defaultBigSegmentSynchronizer) Close() {
	// If we haven't yet started, we still need to close the updates channel; calling
	// startOnce.Do also ensures that Start() will have no effect after this
	s.startOnce.Do(func() {
		close(s.segmentUpdatesChan)
	})
	// If we had already started, then there's a goroutine which will detect the closing
	// of closeChan, and that goroutine will take care of closing the updates channel
	s.closeOnce.Do(func() {
		close(s.closeChan)
	})
}

func (s *defaultBigSegmentSynchronizer) syncSupervisor() {
	isRetry := false
	for {
		err := s.sync(isRetry)
		if err != nil {
			s.recordFailure(err)
		} else {
			// sync returns a nil error when the stream ends, or when an out-of-order patch
			// makes it restart. The connection is gone either way, so this is an ordinary
			// transient failure and gets the normal delays.
			s.retryStrategy.OnFailure(retry.Normal)
		}

		wait := s.retryStrategy.NextWait()
		s.loggers.Warnf("Will retry in %s", wait)
		timer := time.NewTimer(wait)
		select {
		case <-s.closeChan:
			timer.Stop()
			close(s.segmentUpdatesChan)
			return
		case <-timer.C:
		}
		isRetry = true
	}
}

// recordFailure sorts a synchronization failure into a retry class, logs it, and updates
// the retry state. It never stops the synchronizer: an operator can make a rejected SDK key
// valid again without Relay knowing, so the synchronizer keeps trying on the extended
// delays instead.
func (s *defaultBigSegmentSynchronizer) recordFailure(err error) {
	// No transport-level failure is unexpected, so only an HTTP status can move the
	// synchronizer to the longer delays.
	class := retry.Normal
	var statusError *httpStatusError
	if errors.As(err, &statusError) {
		class = retry.ClassifyHTTPStatus(statusError.statusCode)
	}

	// An unexpected failure nearly always means a real configuration problem, so it is worth
	// an error even though the synchronizer recovers on its own if the problem is fixed.
	if class == retry.Unexpected {
		s.loggers.Error("Synchronization failed:", err)
	} else {
		s.loggers.Warn("Synchronization failed:", err)
	}

	if s.retryStrategy.OnFailure(class) {
		s.loggers.Info("Classified failure as UNEXPECTED; engaging extended backoff.")
	}
}

func (s *defaultBigSegmentSynchronizer) sync(isRetry bool) error {
	s.loggers.Debug("Polling for big segment updates")
	segmentsUpdated := make(segmentChangesSummary)
	for {
	SyncLoop:
		for {
			select {
			case <-s.closeChan:
				return nil
			default:
				done, updates, err := s.poll()
				if err != nil {
					return err
				}
				if isRetry {
					s.loggers.Warn("Re-established connection")
					isRetry = false
				}
				segmentsUpdated.addAll(updates)
				if done {
					break SyncLoop
				}
			}
		}

		stream, err := s.connectStream()
		if err != nil {
			return err
		}
		defer stream.Close()

		done, updates, err := s.poll()
		if err != nil {
			return err
		}
		segmentsUpdated.addAll(updates)
		if !done {
			continue
		}

		s.loggers.Debug("Marking store as synchronized")
		err = s.setSynced()
		if err != nil {
			s.loggers.Error("Updating store timestamp failed:", err)
			return err
		}

		s.notifySegmentsUpdated(segmentsUpdated)

		return s.consumeStream(stream)
	}
}

func (s *defaultBigSegmentSynchronizer) setSynced() error {
	err := s.store.setSynchronizedOn(ldtime.UnixMillisNow())
	if err != nil {
		return err
	}
	s.syncedLock.Lock()
	s.hasSynced = true
	s.syncedLock.Unlock()

	// Marking the store as synchronized is what this component exists to do, so it is the
	// signal that the synchronizer is healthy. Enough of these in a row returns the retry
	// state to the normal delays. A successful HTTP response alone is not enough, because
	// the store is what readers depend on.
	s.retryStrategy.OnHealthy()

	return nil
}

// defaultRetryConfig returns this component's binding of the retry timings.
func defaultRetryConfig() retry.Config {
	return retry.Config{
		InitialDelay:         retryInitialDelay,
		NormalCeiling:        retryNormalCeiling,
		ExtendedInitialDelay: retryExtendedInitialDelay,
		ExtendedCeiling:      retryExtendedCeiling,
		ResetThreshold:       retryResetThreshold,
	}
}

func (s *defaultBigSegmentSynchronizer) poll() (bool, segmentChangesSummary, error) {
	client := s.httpConfig.Client()
	client.Timeout = revisionsPollTimeout

	request, err := http.NewRequest("GET", s.pollURI, nil)
	if err != nil {
		return false, nil, err
	}

	request.Header.Set("Authorization", string(s.sdkKey))

	cursor, err := s.store.getCursor()
	if err != nil {
		return false, segmentChangesSummary{}, err
	}

	if cursor != "" {
		query := request.URL.Query()
		query.Add("after", cursor)
		request.URL.RawQuery = query.Encode()
	}

	s.loggers.Debugf("Polling %s", request.URL)
	response, err := client.Do(request)
	if err != nil {
		return false, segmentChangesSummary{}, err
	}
	defer response.Body.Close() //nolint:errcheck

	if response.StatusCode == http.StatusGone && cursor != "" {
		// The service no longer has the revision history that follows the stored cursor, so the
		// cursor can never advance. Start over; the next poll is a full synchronization.
		return false, segmentChangesSummary{}, s.discardCursor(cursor,
			fmt.Sprintf("Revision history after stored cursor %q is no longer available (HTTP 410)", cursor))
	}

	if response.StatusCode != 200 {
		return false, segmentChangesSummary{}, &httpStatusError{response.StatusCode}
	}

	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return false, segmentChangesSummary{}, err
	}

	applyPatchResult, err := s.applyPatches(responseBody)
	if err == nil && applyPatchResult.totalPatchesCount > 0 && applyPatchResult.patchesAppliedCount == 0 {
		// Polling again at once would send the same cursor and get the same response, so this
		// poll must not count as progress.
		return false, applyPatchResult.segmentsUpdated,
			s.handleNoProgress(cursor, applyPatchResult.rejectedPreviousVersion)
	}

	return applyPatchResult.totalPatchesCount == 0, applyPatchResult.segmentsUpdated, err
}

// handleNoProgress decides what to do after a poll returned patches but the store applied none
// of them. A nil result means the caller can poll again at once; an error goes through the
// retry strategy like any other synchronization failure.
func (s *defaultBigSegmentSynchronizer) handleNoProgress(sentCursor, rejectedPreviousVersion string) error {
	currentCursor, err := s.store.getCursor()
	if err != nil {
		return err
	}
	if currentCursor != sentCursor {
		// Another Relay instance sharing this store advanced the cursor after this poll read it.
		// Polling again from the new cursor is progress.
		s.loggers.Debugf("Stored cursor moved from %q to %q during the poll; polling again", sentCursor, currentCursor)
		return nil
	}
	if rejectedPreviousVersion == sentCursor {
		return errStoreRejectedPatch
	}

	chainErr := &brokenChainError{cursor: sentCursor, previousVersion: rejectedPreviousVersion}
	if sentCursor == "" {
		// There is no cursor to discard, so clearing it would change nothing.
		return chainErr
	}
	// The service does not serve history that follows this cursor, typically because the store
	// kept a cursor older than the service's revision history. Clearing it costs one full
	// synchronization and removes no membership, so one such response is enough.
	return s.discardCursor(sentCursor, chainErr.Error())
}

// discardCursor clears the stored cursor, if it still equals cursor, so the next poll starts a
// full synchronization. The existing membership stays in place, and the full synchronization is
// applied on top of it, so evaluations keep their current data meanwhile. Users removed from a
// segment while the cursor was stuck stay in it until the store is cleared by hand.
func (s *defaultBigSegmentSynchronizer) discardCursor(cursor, reason string) error {
	cleared, err := s.store.clearCursor(cursor)
	if err != nil {
		return fmt.Errorf("clearing big segment cursor: %w", err)
	}
	if !cleared {
		// Another Relay instance sharing this store changed the cursor first. Polling again
		// from whatever it stored is progress, and its cursor is not ours to discard.
		s.loggers.Debugf("Stored cursor changed from %q before it could be cleared; polling again", cursor)
		return nil
	}
	s.loggers.Warnf("%s; cleared the stored cursor and synchronizing from scratch", reason)
	return nil
}

func (s *defaultBigSegmentSynchronizer) connectStream() (*es.Stream, error) {
	s.loggers.Debugf("Making stream request to %s", s.streamURI)
	request, err := http.NewRequest("GET", s.streamURI, nil)
	if err != nil {
		return nil, err
	}

	request.Header.Set("Authorization", string(s.sdkKey))

	client := s.httpConfig.Client()
	client.Timeout = 0

	stream, err := es.SubscribeWithRequestAndOptions(request,
		es.StreamOptionHTTPClient(client),
		es.StreamOptionReadTimeout(streamReadTimeout),
		es.StreamOptionLogger(s.loggers.ForLevel(ldlog.Info)),
		es.StreamOptionErrorHandler(func(err error) es.StreamErrorHandlerResult {
			s.loggers.Warnf("Stream connection failed: %s", err)
			return es.StreamErrorHandlerResult{CloseNow: true}
		}),
	)
	if err != nil {
		if se, ok := err.(es.SubscriptionError); ok {
			return nil, &httpStatusError{se.Code}
		}
		return nil, err
	}

	return stream, nil
}

func (s *defaultBigSegmentSynchronizer) consumeStream(stream *es.Stream) error {
	for {
		timer := time.NewTimer(synchronizedOnInterval)
		select {
		case event, ok := <-stream.Events:
			timer.Stop()
			if !ok {
				s.loggers.Debug("Stream ended")
				return nil
			}

			s.loggers.Debug("Received update(s) from stream")
			applyPatchResult, err := s.applyPatches([]byte(event.Data()))
			if err != nil {
				return err
			}
			s.notifySegmentsUpdated(applyPatchResult.segmentsUpdated)
			if applyPatchResult.patchesAppliedCount < applyPatchResult.totalPatchesCount {
				return nil // forces a restart if we got an out-of-order patch
			}

			if err := s.setSynced(); err != nil {
				return err
			}
		case <-timer.C:
			err := s.setSynced()
			if err != nil {
				return err
			}
		case <-s.closeChan:
			timer.Stop()
			return nil
		}
	}
}

// Returns total number of patches, number of patches applied, raw segment IDs, error
func (s *defaultBigSegmentSynchronizer) applyPatches(jsonData []byte) (applyPatchesResult, error) {
	var patches []bigSegmentPatch
	err := json.Unmarshal(jsonData, &patches)
	if err != nil {
		return applyPatchesResult{}, err
	}

	ret := applyPatchesResult{
		totalPatchesCount: len(patches),
		segmentsUpdated:   make(segmentChangesSummary),
	}
	for _, patch := range patches {
		if enableTraceLogging {
			s.loggers.Debugf("Received patch: %+v", patch)
		} else {
			s.loggers.Debugf("Received patch for version %q (from previous version %q)", patch.Version, patch.PreviousVersion)
		}
		success, err := s.store.applyPatch(patch)
		if err != nil {
			return ret, err
		}
		if !success {
			ret.rejectedPreviousVersion = patch.PreviousVersion
			s.loggers.Warnf("Received a patch to previous version %q which was not the latest known version; skipping", patch.PreviousVersion)
			break
		}
		ret.patchesAppliedCount++
		ret.segmentsUpdated.addSegmentID(patch.SegmentID)
	}
	if ret.patchesAppliedCount > 0 {
		updatesDesc := "updates"
		if ret.patchesAppliedCount == 1 {
			updatesDesc = "update"
		}
		s.loggers.Infof("Applied %d %s", ret.patchesAppliedCount, updatesDesc)
	}
	return ret, nil
}

func (s *defaultBigSegmentSynchronizer) notifySegmentsUpdated(segmentsUpdated segmentChangesSummary) {
	keys := segmentsUpdated.getUpdatedSegmentKeys()
	if len(keys) != 0 {
		s.segmentUpdatesChan <- UpdatesSummary{SegmentKeysUpdated: keys}
	}
}

func segmentIDToSegmentKey(segmentID string) string {
	if p := strings.LastIndexByte(segmentID, '.'); p > 0 {
		return segmentID[0:p]
	}
	return segmentID
}

func (s *segmentChangesSummary) addSegmentID(segmentID string) {
	(*s)[segmentIDToSegmentKey(segmentID)] = struct{}{}
}

func (s *segmentChangesSummary) addAll(other segmentChangesSummary) {
	for key := range other {
		(*s)[key] = struct{}{}
	}
}

func (s *segmentChangesSummary) getUpdatedSegmentKeys() []string {
	if len(*s) == 0 {
		return nil
	}
	ret := make([]string, 0, len(*s))
	for key := range *s {
		ret = append(ret, key)
	}
	return ret
}
