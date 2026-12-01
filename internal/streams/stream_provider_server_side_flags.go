package streams

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/launchdarkly/ld-relay/v9/internal/credential"
	"github.com/launchdarkly/ld-relay/v9/internal/dataview"
	"github.com/launchdarkly/ld-relay/v9/internal/tracing"

	"golang.org/x/sync/singleflight"

	"github.com/launchdarkly/ld-relay/v9/config"

	"github.com/launchdarkly/eventsource"
)

// This is the standard implementation of the /flags stream for old server-side SDKs.
type serverSideFlagsOnlyStreamProvider struct {
	fdv1Server *eventsource.Server
	fdv2Server *eventsource.Server
	closeOnce  sync.Once
}

type serverSideFlagsOnlyEnvStreamProvider struct {
	server   *eventsource.Server
	channels []string
	view     dataview.View
	logger   *slog.Logger
}

type serverSideFlagsOnlyEnvStreamRepository struct {
	view   dataview.View
	logger *slog.Logger

	flightGroup singleflight.Group
}

func (s *serverSideFlagsOnlyStreamProvider) HandlerV1(params credential.SDKCredential) http.HandlerFunc {
	if _, ok := params.(config.SDKKey); !ok {
		return nil
	}
	return withCloseConnection(s.fdv1Server.Handler(params.String()))
}

func (s *serverSideFlagsOnlyStreamProvider) HandlerV2(params credential.SDKCredential) http.HandlerFunc {
	if _, ok := params.(config.SDKKey); !ok {
		return nil
	}
	return withCloseConnection(s.fdv2Server.Handler(params.String()))
}

func (s *serverSideFlagsOnlyStreamProvider) RegisterV1(
	params credential.SDKCredential,
	view dataview.View,
	logger *slog.Logger,
) EnvStreamProvider {
	if _, ok := params.(config.SDKKey); !ok {
		return nil
	}
	repo := &serverSideFlagsOnlyEnvStreamRepository{view: view, logger: logger}
	s.fdv1Server.Register(params.String(), repo)
	envStream := &serverSideFlagsOnlyEnvStreamProvider{server: s.fdv1Server, channels: []string{params.String()}, view: view, logger: logger}
	return envStream
}

func (s *serverSideFlagsOnlyStreamProvider) RegisterV2(
	params credential.SDKCredential,
	view dataview.View,
	logger *slog.Logger,
) EnvStreamProvider {
	if _, ok := params.(config.SDKKey); !ok {
		return nil
	}
	repo := &serverSideFlagsOnlyEnvStreamRepository{view: view, logger: logger}
	s.fdv2Server.Register(params.String(), repo)
	envStream := &serverSideFlagsOnlyEnvStreamProvider{server: s.fdv2Server, channels: []string{params.String()}, view: view, logger: logger}
	return envStream
}

func (s *serverSideFlagsOnlyStreamProvider) Close() {
	s.closeOnce.Do(func() {
		s.fdv1Server.Close()
		s.fdv2Server.Close()
	})
}

func (e *serverSideFlagsOnlyEnvStreamProvider) Apply(update dataview.Update) {
	for _, event := range e.makeEvents(update) {
		e.server.Publish(e.channels, event)
	}
}

func (e *serverSideFlagsOnlyEnvStreamProvider) makeEvents(update dataview.Update) []eventsource.Event {
	if update.Intent == dataview.IntentFull {
		return []eventsource.Event{MakeServerSideFlagsOnlyPutEvent(update.Changes, e.view.Omit)}
	}
	var events []eventsource.Event
	for _, change := range update.Changes {
		if change.Kind != dataview.KindFlag {
			continue
		}
		if change.Deleted {
			events = append(events, MakeServerSideFlagsOnlyDeleteEvent(change.Key, change.Version))
			continue
		}
		if event, ok := MakeServerSideFlagsOnlyPatchEvent(change, e.view.Omit); ok {
			events = append(events, event)
		}
	}
	return events
}

func (e *serverSideFlagsOnlyEnvStreamProvider) InvalidateClientSideState() {}

func (e *serverSideFlagsOnlyEnvStreamProvider) SendHeartbeat() {
	e.server.PublishComment(e.channels, "")
}

func (e *serverSideFlagsOnlyEnvStreamProvider) Close() {
	for _, key := range e.channels {
		e.server.Unregister(key, true)
	}
}

// Ensure the repository advertises context support so the eventsource server calls
// ReplayWithContext (and thus propagates the connection's lifetime) rather than Replay.
var _ eventsource.RepositoryWithContext = (*serverSideFlagsOnlyEnvStreamRepository)(nil)

// Replay satisfies the eventsource.Repository interface. It delegates to replay with a background
// context; in practice the eventsource server prefers ReplayWithContext (below) whenever the
// repository implements it, so this context-less path is only a fallback.
func (r *serverSideFlagsOnlyEnvStreamRepository) Replay(channel, id string) chan eventsource.Event {
	return r.replay(context.Background())
}

// ReplayWithContext satisfies the eventsource.RepositoryWithContext interface. The eventsource
// server passes the subscribing request's context, which is cancelled when the SDK client
// disconnects. This lets the producer goroutine below stop immediately on disconnect instead of
// blocking on a send whose reader has gone away; the same context also carries the request span
// that the replay's flight-group telemetry is recorded on (refer to tracing.SingleflightDo).
func (r *serverSideFlagsOnlyEnvStreamRepository) ReplayWithContext(ctx context.Context, channel, id string) <-chan eventsource.Event {
	return r.replay(ctx)
}

func (r *serverSideFlagsOnlyEnvStreamRepository) replay(ctx context.Context) chan eventsource.Event {
	out := make(chan eventsource.Event)
	if !r.view.Initialized() { // See serverSideEnvStreamRepository.Replay
		close(out)
		return out
	}
	go func() {
		defer close(out)
		select {
		case <-ctx.Done():
			// The subscriber already disconnected; don't bother building a payload nobody will read.
			r.logger.Info("subscriber disconnected before replay started; skipping replay")
			return
		default:
		}
		event, err := r.getReplayEvent(ctx)
		if err != nil {
			closeConnection(ctx) // See serverSideEnvStreamRepository.replay
			return
		}
		if event == nil {
			return
		}
		select {
		case out <- event:
		case <-ctx.Done():
			// The subscriber disconnected before consuming the replay; stop producing so this
			// goroutine and its payload are released promptly instead of leaking.
			r.logger.Info("subscriber disconnected mid-replay; stopping replay")
		}
	}()
	return out
}

func (r *serverSideFlagsOnlyEnvStreamRepository) getReplayEvent(ctx context.Context) (eventsource.Event, error) {
	data, err := tracing.SingleflightDo(ctx, &r.flightGroup, "getReplayEvent", func() (interface{}, error) {
		if !r.view.Initialized() {
			return nil, nil
		}
		flags, err := r.view.All(dataview.KindFlag)
		if err != nil {
			r.logger.Error("error getting all flags", "error", err)
			return nil, err
		}
		return MakeServerSideFlagsOnlyPutEvent(flags, r.view.Omit), nil
	})

	if err != nil {
		return nil, err
	}

	if data == nil {
		// The store was not initialized when the query ran; see replay. The caller sends no event.
		return nil, nil
	}
	event, ok := data.(eventsource.Event)
	if !ok {
		// Should be impossible: the closure above returns either nil or a put event.
		r.logger.Error("internal error: replay computation did not return an event; sending no initial event",
			"type", fmt.Sprintf("%T", data))
		return nil, nil
	}
	return event, nil
}
