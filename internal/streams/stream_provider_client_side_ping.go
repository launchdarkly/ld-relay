package streams

import (
	"log/slog"
	"net/http"
	"sync"

	"github.com/launchdarkly/ld-relay/v9/internal/credential"
	"github.com/launchdarkly/ld-relay/v9/internal/dataview"

	"github.com/launchdarkly/ld-relay/v9/config"

	"github.com/launchdarkly/eventsource"
)

// This is the standard implementation of a stream for client-side/mobile SDKs that sends only "ping" events,
// and does not do flag evaluations for specific users. The behavior of this stream is that it sends one "ping"
// event on initial connection, and another "ping" every time there is a data update of any kind.
type clientSidePingStreamProvider struct {
	fdv1Server *eventsource.Server
	fdv2Server *eventsource.Server
	isJSClient bool
	closeOnce  sync.Once
}

type clientSidePingEnvStreamProvider struct {
	server   *eventsource.Server
	channels []string
}

type clientSidePingEnvStreamRepository struct {
	view dataview.View
}

func (s *clientSidePingStreamProvider) validateCredential(credential credential.SDKCredential) bool {
	if s.isJSClient {
		if _, ok := credential.(config.EnvironmentID); ok {
			return true
		}
	} else {
		if _, ok := credential.(config.MobileKey); ok {
			return true
		}
	}
	return false
}

func (s *clientSidePingStreamProvider) HandlerV1(credential credential.SDKCredential) http.HandlerFunc {
	if !s.validateCredential(credential) {
		return nil
	}
	return s.fdv1Server.Handler(credential.String())
}

func (s *clientSidePingStreamProvider) HandlerV2(credential credential.SDKCredential) http.HandlerFunc {
	if !s.validateCredential(credential) {
		return nil
	}
	return s.fdv2Server.Handler(credential.String())
}

func (s *clientSidePingStreamProvider) RegisterV1(
	credential credential.SDKCredential,
	view dataview.View,
	_ *slog.Logger,
) EnvStreamProvider {
	if !s.validateCredential(credential) {
		return nil
	}
	repo := &clientSidePingEnvStreamRepository{view: view}
	s.fdv1Server.Register(credential.String(), repo)
	envStream := &clientSidePingEnvStreamProvider{server: s.fdv1Server, channels: []string{credential.String()}}
	return envStream
}

func (s *clientSidePingStreamProvider) RegisterV2(
	credential credential.SDKCredential,
	view dataview.View,
	_ *slog.Logger,
) EnvStreamProvider {
	if !s.validateCredential(credential) {
		return nil
	}
	repo := &clientSidePingEnvStreamRepository{view: view}
	s.fdv2Server.Register(credential.String(), repo)
	envStream := &clientSidePingEnvStreamProvider{server: s.fdv2Server, channels: []string{credential.String()}}
	return envStream
}

func (s *clientSidePingStreamProvider) Close() {
	s.closeOnce.Do(func() {
		s.fdv1Server.Close()
		s.fdv2Server.Close()
	})
}

// Apply sends a ping for every update. A client-side SDK then asks again for its flag values.
func (e *clientSidePingEnvStreamProvider) Apply(dataview.Update) {
	e.server.Publish(e.channels, MakePingEvent())
}

func (e *clientSidePingEnvStreamProvider) InvalidateClientSideState() {
	e.server.Publish(e.channels, MakePingEvent())
}

func (e *clientSidePingEnvStreamProvider) SendHeartbeat() {
	e.server.PublishComment(e.channels, "")
}

func (e *clientSidePingEnvStreamProvider) Close() {
	for _, key := range e.channels {
		e.server.Unregister(key, true)
	}
}

func (r *clientSidePingEnvStreamRepository) Replay(channel, id string) chan eventsource.Event {
	out := make(chan eventsource.Event, 1)
	if r.view.Initialized() { // See serverSideEnvStreamRepository.Replay
		out <- MakePingEvent()
	}
	close(out)
	return out
}
