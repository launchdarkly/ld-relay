// Package session owns one MegaStream connection to LaunchDarkly.
//
// A Session dials the socket, performs the handshake, answers heartbeats, honors the
// server's close advice, and reconnects on its own schedule. It exposes the connection as an
// ordered stream of decoded messages plus the two lifecycle events that bracket it.
//
// The session holds no credential state. Before every connection attempt it asks the consumer
// for the root credential and the scopes to register, through a request in the same ordered
// stream. A reconnect therefore presents whatever the consumer currently wants served, with
// the latest recorded selectors, and the consumer builds it after it has applied everything
// the previous connection said.
// Everything credential-shaped, and everything about the data those messages carry, belongs
// to layers above this one.
package session
