package events

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/launchdarkly/ld-relay/v9/internal/credential"

	"github.com/launchdarkly/ld-relay/v9/internal/httpconfig"
	"github.com/launchdarkly/ld-relay/v9/internal/logging"

	ldevents "github.com/launchdarkly/go-sdk-events/v3"
)

const (
	defaultFlushInterval = time.Minute
	defaultCapacity      = 1000
	inputQueueSize       = 100
	defaultEventsURIPath = "/bulk"
)

var defaultEventsBaseURI, _ = url.Parse("https://events.launchdarkly.com") //nolint:gochecknoglobals

// EventPublisher is the interface for the component that buffers events and delivers them to LaunchDarkly.
// Events are treated as raw JSON data; the component does not do any parsing or transformation of them.
//
// A single instance of the component exists for each environment, associated with a single credential (such
// as an SDK key). However, it can maintain multiple buffers if it is necessary to deliver events in
// separate batches due to SDKs providing different header metadata, as represented by EventPublisherContext.
//
// The only implementation of this in Relay is HTTPEventPublisher. It is an interface only so that it can
// be mocked in test code.
type EventPublisher interface {
	// Publish adds any number of JSON elements to the queue.
	//
	// The EventPayloadMetadata value provides a way to distinguish between batches of events that have
	// different header metadata. If no such distinction is needed, it can simply be an empty
	// EventPayloadMetadata{}. Otherwise, each distinct value of EventPayloadMetadata gets its own event
	// queue, all of which will be flushed at the same time but delivered in separate HTTP posts.
	Publish(EventPayloadMetadata, ...json.RawMessage)

	// Flush attempts to deliver all queued events.
	Flush()

	// ReplaceCredential changes the authorization credential used when sending events, if the previous
	// credential was of the same type.
	ReplaceCredential(credential.SDKCredential)

	// Close releases all resources used by this object.
	Close()
}

// EventPayloadMetadata represents HTTP header metadata that may be included in an event post from an SDK, which
// Relay should copy when it forwards the events to LaunchDarkly.
type EventPayloadMetadata struct {
	// SchemaVersion is the numeric value of the X-LaunchDarkly-Event-Schema header, or 1 if unknown
	// (in version 1, this header was not used).
	SchemaVersion int
	// Tags is the value of the X-LaunchDarkly-Tags header, or "" if none.
	Tags string
}

// GetEventPayloadMetadata parses EventPayloadMetadata values from an HTTP request.
func GetEventPayloadMetadata(req *http.Request) EventPayloadMetadata {
	ret := EventPayloadMetadata{
		Tags: req.Header.Get(TagsHeader),
	}
	ret.SchemaVersion, _ = strconv.Atoi(req.Header.Get(EventSchemaHeader))
	if ret.SchemaVersion <= 0 {
		ret.SchemaVersion = 1
	}
	return ret
}

// HTTPEventPublisher is the standard implementation of EventPublisher.
type HTTPEventPublisher struct {
	baseURI     string
	uriPath     string
	eventsURI   url.URL
	logger      *slog.Logger
	client      *http.Client
	authKey     credential.SDKCredential
	baseHeaders http.Header
	closer      chan<- struct{}
	closeOnce   sync.Once
	wg          sync.WaitGroup
	inputQueue  chan interface{}
	// stopped is closed once the event loop has exited, after which nothing reads inputQueue.
	stopped chan struct{}

	// cooldown governs whether a flush actually delivers or is discarded as a no-op. On an
	// unexpected delivery failure (such as an invalid SDK key) it opens a bounded, self-recovering
	// backoff window instead of disabling delivery permanently.
	cooldown deliveryCooldown

	queues          map[EventPayloadMetadata]*publisherQueue
	capacity        int
	initialCapacity int
	overflowed      bool
	eventMetrics    EventMetrics
	lock            sync.RWMutex
}

// deliveryCooldown is the part of ldevents.DeliveryCooldownTracker that the publisher uses, so that
// tests can observe which outcomes the publisher records.
type deliveryCooldown interface {
	InCooldown() bool
	BeginDelivery() ldevents.WindowToken
	RecordSuccess(token ldevents.WindowToken) (resumed bool)
	RecordFailure(token ldevents.WindowToken)
	RecordUnexpectedFailure(token ldevents.WindowToken) (time.Duration, bool)
	TakeDiscardWarning() (first bool, remaining time.Duration)
	Reset()
}

type eventBatch struct {
	metadata EventPayloadMetadata
	events   []json.RawMessage
}

type publisherQueue struct {
	events []json.RawMessage
}

type flush struct{}

// OptionType defines optional parameters for NewHTTPEventPublisher.
type OptionType interface {
	apply(*HTTPEventPublisher) error
}

// OptionBaseURI specifies a custom base URI for the events service.
type OptionBaseURI string

func (o OptionBaseURI) apply(p *HTTPEventPublisher) error {
	_, err := url.Parse(strings.TrimRight(string(o), "/") + defaultEventsURIPath)
	if err == nil {
		p.baseURI = string(o)
	}
	return nil
}

// OptionURIPath specifies a custom endpoint URI path for the events service.
type OptionURIPath string

func (o OptionURIPath) apply(p *HTTPEventPublisher) error {
	p.uriPath = string(o)
	return nil
}

// OptionFlushInterval specifies the interval for automatic flushes.
type OptionFlushInterval time.Duration

func (o OptionFlushInterval) apply(p *HTTPEventPublisher) error {
	return nil
}

// OptionCapacity specifies the event queue capacity.
type OptionCapacity int

func (o OptionCapacity) apply(p *HTTPEventPublisher) error {
	p.capacity = int(o)
	return nil
}

// OptionEventMetrics provides an EventMetrics implementation for recording metrics about event
// processing such as dropped event counts.
type OptionEventMetrics struct {
	EventMetrics EventMetrics
}

func (o OptionEventMetrics) apply(p *HTTPEventPublisher) error {
	p.eventMetrics = o.EventMetrics
	return nil
}

// OptionInitialCapacity specifies how many events to preallocate space for in each event queue.
// The queue still grows on demand (via append) up to OptionCapacity, and events are only dropped
// once OptionCapacity is reached; this option only controls the initial allocation so that a
// publisher with a large capacity does not reserve all of that memory up front. If unset, or not
// smaller than the capacity, the full capacity is preallocated, preserving the original behavior.
type OptionInitialCapacity int

//nolint:unparam // the error result is required by the OptionType interface
func (o OptionInitialCapacity) apply(p *HTTPEventPublisher) error {
	p.initialCapacity = int(o)
	return nil
}

// NewHTTPEventPublisher creates a new HTTPEventPublisher.
func NewHTTPEventPublisher(authKey credential.SDKCredential, httpConfig httpconfig.HTTPConfig, logger *slog.Logger, options ...OptionType) (*HTTPEventPublisher, error) {
	closer := make(chan struct{})

	client := httpConfig.Client()
	baseHeaders := make(http.Header)
	for k, v := range httpConfig.SDKHTTPConfig.DefaultHeaders {
		baseHeaders[k] = v
	}
	baseHeaders.Del("Authorization") // we don't necessarily want an SDK key here - we'll decide in makeEventSender()
	inputQueue := make(chan interface{}, inputQueueSize)
	p := &HTTPEventPublisher{
		baseHeaders: baseHeaders,
		client:      client,
		eventsURI:   *defaultEventsBaseURI,
		authKey:     authKey,
		closer:      closer,
		capacity:    defaultCapacity,
		inputQueue:  inputQueue,
		stopped:     make(chan struct{}),
		logger:      logger,
	}

	flushInterval := defaultFlushInterval

	for _, o := range options {
		err := o.apply(p)
		if err != nil {
			return nil, err // COVERAGE: can't happen in unit tests
		}
		if o, ok := o.(OptionFlushInterval); ok {
			if o > 0 {
				flushInterval = time.Duration(o)
			}
		}
	}

	if p.eventMetrics == nil {
		p.eventMetrics = NoOpEventMetrics{}
	}
	if p.cooldown == nil {
		p.cooldown = ldevents.NewDeliveryCooldownTracker()
	}
	p.queues = make(map[EventPayloadMetadata]*publisherQueue)
	p.wg.Add(1)

	ticker := time.NewTicker(flushInterval)

	go func() {
		for {
			if err := recover(); err != nil { // COVERAGE: can't happen in unit tests
				p.logger.Error("unexpected panic in event relay", "error", err)
				continue
			}
		EventLoop:
			for {
				select {
				case e := <-inputQueue:
					switch e := e.(type) {
					case flush:
						p.flush()
					case eventBatch:
						p.append(e)
					}
				case <-ticker.C:
					p.flush()
				case <-closer:
					break EventLoop
				}
			}
			ticker.Stop()
		DrainLoop:
			for {
				select {
				case e := <-inputQueue:
					switch e := e.(type) {
					case flush:
						p.flush()
					case eventBatch:
						p.append(e)
					}
				default:
					break DrainLoop
				}
			}
			close(p.stopped)
			p.flush()
			p.wg.Done()
			break
		}
	}()

	return p, nil
}

// initialQueueCapacity returns the number of events to preallocate space for in a new queue.
// It is the smaller of the configured initial capacity and the maximum capacity; when no initial
// capacity is configured (<= 0), the full maximum capacity is preallocated, which is the original
// behavior. The queue can still grow (via append) up to the maximum capacity regardless.
func initialQueueCapacity(capacity, initialCapacity int) int {
	if initialCapacity > 0 && initialCapacity < capacity {
		return initialCapacity
	}
	return capacity
}

func (p *HTTPEventPublisher) append(batch eventBatch) {
	queue := p.queues[batch.metadata]
	if queue == nil {
		// The queue still grows up to p.capacity via append regardless of the initial allocation.
		queue = &publisherQueue{events: make([]json.RawMessage, 0, initialQueueCapacity(p.capacity, p.initialCapacity))}
		p.queues[batch.metadata] = queue
	}
	available := p.capacity - len(queue.events)
	taken := len(batch.events)
	if available < len(batch.events) {
		if !p.overflowed {
			p.logger.Warn("exceeded event queue capacity; increase capacity to avoid dropping events", "capacity", p.capacity)
			p.overflowed = true
		}
		taken = available
		if dropped := len(batch.events) - taken; dropped > 0 {
			p.eventMetrics.RecordDroppedEvents(dropped)
		}
	} else {
		p.overflowed = false
	}
	queue.events = append(queue.events, batch.events[:taken]...)
	p.eventMetrics.RecordPendingEvents(p.totalPendingEvents())
}

func (p *HTTPEventPublisher) totalPendingEvents() int {
	total := 0
	for _, q := range p.queues {
		total += len(q.events)
	}
	return total
}

func (p *HTTPEventPublisher) ReplaceCredential(newCredential credential.SDKCredential) { //nolint:revive // method is already documented in interface
	p.lock.Lock()
	if reflect.TypeOf(newCredential) == reflect.TypeOf(p.authKey) {
		p.authKey = newCredential
		p.cooldown.Reset()
	}
	p.lock.Unlock()
}

func (p *HTTPEventPublisher) Publish(metadata EventPayloadMetadata, events ...json.RawMessage) { //nolint:revive // method is already documented in interface
	p.enqueue(eventBatch{metadata, events})
}

func (p *HTTPEventPublisher) Flush() { //nolint:revive // method is already documented in interface
	p.enqueue(flush{})
}

// enqueue sends a message to the event loop. Once the loop has exited the message is discarded, because
// waiting for space in a queue that nothing reads would block the caller forever.
func (p *HTTPEventPublisher) enqueue(message interface{}) {
	select {
	case p.inputQueue <- message:
	case <-p.stopped:
	}
}

func (p *HTTPEventPublisher) flush() {
	// Notes on implementation of this method:
	// - We are creating a new ldevents.EventSender for each payload delivery, because potentially
	// each one could have different headers (based on EventPayloadMetadata) and also because the
	// authorization key could change at any time. See comment on makeEventSender().
	// - In the common case where we do *not* receive events with multiple distinct EventsMetadata
	// values, we can save a tiny bit of overhead by reusing a single buffer. But if there are
	// multiple values (and therefore multiple queues), we don't want to keep accumulating buffers
	// that are never deallocated just because we received different metadata at some point. So in
	// the multiple-queue case, we will discard any buffers that haven't been used since last flush.
	if len(p.queues) == 0 {
		return
	}
	queues := p.queues
	discardingUnusedBuffers := false
	if len(p.queues) > 1 {
		// Recreate the map - we will re-add only the used buffers to it
		p.queues = make(map[EventPayloadMetadata]*publisherQueue)
		discardingUnusedBuffers = true
	}

	// We access p.authKey under lock because it can change. The window token is issued under the
	// same lock: ReplaceCredential swaps the key and resets the cooldown under the write lock, so a
	// delivery made with a key that has since been replaced always carries a stale window token,
	// and its failure cannot open a window against the new key.
	p.lock.RLock()
	authKey := p.authKey
	windowToken := p.cooldown.BeginDelivery()
	p.lock.RUnlock()

	for metadata, queue := range queues {
		count := len(queue.events)
		if count == 0 {
			continue
		}
		inCooldown := p.cooldown.InCooldown()
		var payload []byte
		var err error
		if !inCooldown {
			payload, err = json.Marshal(queue.events)
		}
		queue.events = queue.events[0:0]
		if discardingUnusedBuffers {
			p.queues[metadata] = queue
		}
		if inCooldown {
			// A cooldown window is open: discard this batch with no delivery attempt, and record it on
			// the dedicated discard counter rather than as a failed send.
			p.eventMetrics.RecordEventsFailedSend(count, EventSendFailureMetadata{DiscardedInCooldown: true})
			first, remaining := p.cooldown.TakeDiscardWarning()
			remaining = remaining.Round(time.Second)
			if first {
				p.logger.Warn("discarding events while event delivery is cooling down after an unexpected failure", "count", count, "remaining", remaining)
			} else {
				p.logger.Debug("discarding events while event delivery is cooling down after an unexpected failure", "count", count, "remaining", remaining)
			}
			continue
		}
		if err != nil { // COVERAGE: can't happen in unit tests
			p.logger.Error("unexpected error marshalling event json", "error", err)
			continue
		}

		p.wg.Add(1)

		schemaVersion := metadata.SchemaVersion
		tags := metadata.Tags

		getBaseHeaders := func() http.Header {
			ret := make(http.Header)
			for k, v := range p.baseHeaders {
				ret[k] = v
			}
			if authKey != nil && authKey.GetAuthorizationHeaderValue() != "" {
				ret.Set("Authorization", authKey.GetAuthorizationHeaderValue())
			}
			if tags != "" {
				ret.Set(TagsHeader, tags)
			}
			return ret
		}

		eventMetrics := p.eventMetrics
		go func() {
			// The EventSender created by ldevents.NewDefaultEventSender implements the standard retry behavior,
			// and error logging, in its SendEventData method. Retries could cause this call to block for a while,
			// so it's run on a separate goroutine.
			sendConfig := ldevents.EventSenderConfiguration{
				Client:            p.client,
				BaseURI:           p.baseURI,
				BaseHeaders:       getBaseHeaders,
				SchemaVersion:     schemaVersion,
				Loggers:           logging.NewLDLogBridge(p.logger),
				EnableCompression: true,
			}
			result := ldevents.SendEventDataWithRetry(sendConfig, ldevents.AnalyticsEventDataKind, p.uriPath, payload, count)
			switch {
			case result.Success:
				eventMetrics.RecordEventsSent(count)
				eventMetrics.RecordEventsBytesSent(len(payload))
				if p.cooldown.RecordSuccess(windowToken) {
					p.logger.Info("event delivery resumed after cooldown")
				}
			case result.IsUnexpectedFailure():
				eventMetrics.RecordEventsFailedSend(count, EventSendFailureMetadata{StatusCode: result.StatusCode})
				if window, opened := p.cooldown.RecordUnexpectedFailure(windowToken); opened {
					p.logger.Error("event delivery failed with an unexpected error; event delivery will not be attempted until the cooldown ends", "status", result.StatusCode, "cooldown", window.Round(time.Second))
				}
			default:
				eventMetrics.RecordEventsFailedSend(count, EventSendFailureMetadata{StatusCode: result.StatusCode})
				p.cooldown.RecordFailure(windowToken)
			}
			p.wg.Done()
		}()
	}
	p.eventMetrics.RecordPendingEvents(p.totalPendingEvents())
}

func (p *HTTPEventPublisher) Close() { //nolint:revive // method is already documented in interface
	p.closeOnce.Do(func() {
		close(p.closer)
		p.wg.Wait()
	})
}
