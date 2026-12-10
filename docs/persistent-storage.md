# LaunchDarkly Relay Proxy - Persistent storage

[(Back to README)](../README.md)

You can configure Relay Proxy nodes to persist feature flag settings in Redis, DynamoDB, or Consul. This provides durability in use cases like a temporary network partition that prevents the Relay Proxy from communicating with LaunchDarkly's servers. If you use Big Segments, you can only use Redis or DynamoDB as a feature store.

To learn more, read [Using a persistent feature store](https://docs.launchdarkly.com/sdk/concepts/data-stores), and the Relay Proxy documentation on [Configuration](./configuration.md).

The Relay Proxy does not support clustered Redis or Redis Sentinel.

**Note:** The Redis configurations should also work with [Valkey](https://valkey.io/), as Valkey maintains Redis compatibility.

```
# Configuration file examples

[Redis]
    host = "localhost"
    port = 6379
    localTtl = 30s

[DynamoDB]
    tableName = "my-feature-flags"
    localTtl = 30s
```

```
# Environment variables examples

USE_REDIS=1
REDIS_HOST=localhost
REDIS_PORT=6379
CACHE_TTL=30s

USE_DYNAMODB=1
DYNAMODB_TABLE=my-feature-flags
CACHE_TTL=30s
```

The Relay Proxy can only use one of these at a time. If you enable both Redis and DynamoDB it will result in an error.

LaunchDarkly SDK clients have their own options for configuring persistent storage. If you use [daemon mode](../README.md#daemon-mode), the clients need to be using the same storage configuration as the Relay Proxy. If you are not using daemon mode, the two configurations are completely independent. For example, you could have a Relay Proxy using Redis, but a client using DynamoDB or not using persistent storage at all.

If the database becomes unavailable, the Relay Proxy's behavior, based on its use of the Go SDK, depends on the `CACHE_TTL` setting:

- If the TTL is a positive number, the last known flag data will remain cached in memory for that amount of time, after which Relay will be unable to serve flags to SDK clients. After the database becomes available again, the Relay Proxy will request all of the flags from LaunchDarkly again and write the latest values to the database.
- If the TTL is a negative number, the in-memory cache never expires. Relay continues to serve flags to SDK clients and updates the cache if it receives any flag updates from LaunchDarkly. As Relay will only read from the database upon service startup, it is recommended that you avoid restarting the Relay Proxy while detecting database downtime. After the database becomes available again, the Relay Proxy will write the contents of the cache back to the database. Use the "cached forever" mode with caution, because it means that in a scenario where multiple Relay processes are sharing the database, and the current process loses connectivity to LaunchDarkly while other processes are still receiving updates and writing them to the database, the current process will have stale data.

The in-memory cache only helps SDKs using the Relay Proxy in proxy mode. SDKs configured to use daemon mode are connected to read directly from the database. To learn more, read [Configuring an SDK to use different modes](https://docs.launchdarkly.com/home/relay-proxy/using#configuring-an-sdk-to-use-different-modes).

## Read-only mode (experimental)

**Read-only mode is experimental.** Its behavior and configuration can change in a future release, without a major version change.

In read-only mode, a Relay Proxy instance reads from the database but never writes to it. Use it to point some Relay instances at a read replica, so that the primary database gets fewer connections. To enable it, set `readOnly = true` in the `[Redis]`, `[DynamoDB]`, or `[Consul]` section, or set `STORE_READ_ONLY=true`.

Read-only mode requires an infinite cache TTL. Set `localTtl` (`CACHE_TTL`) to a negative value, such as `-1s`. If the TTL is not negative, the Relay Proxy does not start. Relay checks a configuration file before it applies environment variables, so if you set `readOnly` in the file, set `localTtl` in the file too.

```
# Configuration file example

[Redis]
    url = "redis://my-replica:6379"
    localTtl = -1s
    readOnly = true
```

```
# Environment variables example

USE_REDIS=1
REDIS_URL=redis://my-replica:6379
CACHE_TTL=-1s
STORE_READ_ONLY=true
```

### Deployment

At least one Relay instance must write to the primary database for each environment. Run those instances without `readOnly`. The read-only instances point at the replica and use the same prefix, or the same table name, as the writers. If no instance writes to the primary, the replica does not get updates. Read-only instances then start with old data.

Each read-only instance still connects to LaunchDarkly and gets flag updates directly.

### Behavior

A read-only instance uses the database only when it starts:

- Before the instance gets data from LaunchDarkly, it serves the data in the database. It keeps each item that it reads in memory until the data from LaunchDarkly arrives, and it does not read that item again. If the database is not available or is empty when the instance checks it, the instance cannot serve flags from the database. It checks the database again at most every 5 seconds, until the database has data or the data from LaunchDarkly arrives.
- After the instance gets data from LaunchDarkly, it serves only that data, and the updates that it receives from LaunchDarkly. It does not read flag or segment data from the database again until it restarts, or until it removes the environment and adds it again. A database read that is in progress when the data arrives completes, and its request gets the database data. A server-side SDK that connects while that read is in progress can also get the database data. It gets the later updates from LaunchDarkly, but it keeps the database version of a flag that does not change until it connects again. A database outage after this time has no effect on the instance or on its data store status.
- If a database read fails before the instance gets data from LaunchDarkly, the SDK logs that the persistent store is not available and that updates will be cached. When the database recovers, the SDK logs `Successfully updated persistent store from cached data`. These messages come from the SDK. A read-only instance does not write to the database.
- With Redis, the instance does not keep idle connections to the database. After it gets data from LaunchDarkly and its reads in progress complete, it uses no connections for flag data. Connections for Big Segments are not affected.
- If the instance loses its connection to LaunchDarkly, it continues to serve the last data that it received. It does not get the updates that other instances write to the database. When the connection comes back, the instance gets the current data from LaunchDarkly.

A read-only instance does not do these writes:

- It does not write flag or segment data.
- It does not synchronize Big Segments. It reads Big Segment data from the database, so the instances that write must synchronize it. A read-only instance does not tell connected client-side SDKs when Big Segment membership changes.
- It does not write the auto-configuration cache (`AUTO_CONFIG_CACHE_KEY`).

SDKs in daemon mode read the database directly, so read-only mode does not change their behavior.

## DynamoDB storage limitation

As described in the notes for the [LaunchDarkly Go SDK DynamoDB integration](https://github.com/launchdarkly/go-server-sdk-dynamodb/blob/master/README.md#data-size-limitation), which is the internal implementation used by the Relay Proxy, it is not possible to store more than 400KB of JSON data for any one feature flag or segment when using DynamoDB.

If the Relay Proxy receives such a large data item, it will log an error message such as this:

```
    The item "my-flag-key" in "features" was too large to store in DynamoDB and was dropped
```

Any SDKs that are using daemon mode to read directly from the database will not be able to see this flag or segment. If SDKs are connected in proxy mode, they may be able to receive the item from the Relay Proxy, but depending on caching behavior it may become unavailable later. Therefore, if you see this message, consider redesigning your flag or segment configurations, or else do not use the Relay Proxy for the environment that contains this data item.

## Example: Persistent Store with 30 second TTL

This example shows Relay configured with a persistent store with a 30 second TTL. This means Relay will serve connections
from memory if it has been less than 30 seconds since the last read from the persistent store.

In the example, **SDK1** is served immediately from memory. **SDK2** is served after a slight delay required to read 
from the persistent store first, because 30 seconds has elapsed between the first connection and the second. 

```mermaid
sequenceDiagram
participant SDK1
participant SDK2
participant Relay Proxy
participant Persistent Store
participant LD as LaunchDarkly

Relay Proxy->>LD: Streaming request /all
LD-->>Relay Proxy: Streaming response
Relay Proxy->>Persistent Store: Store all flags with TTL 30 seconds
SDK1->>Relay Proxy: Streaming request /all
note over Relay Proxy: TTL fresh, serve from memory
Relay Proxy-->>SDK1: Streaming response
note over Relay Proxy: 30 seconds pass
SDK2->>Relay Proxy: Streaming request /all
note over Relay Proxy: TTL expired, read from store
Relay Proxy->>Persistent Store: Get all flags, reset TTL
Relay Proxy-->>SDK2: Streaming response
```

## Example: Persistent Store outage with 30 second TTL

In this example, the persistent store goes down for a period of time. 

Before the outage, **SDK1** is served immediately from memory. During the outage, **SDK2** attempts to connect 
and is denied since the TTL has elapsed since the first connection. If it had connected within the TTL, then it would
have been served from memory even if the persistent store was down.

After backing off and retrying, the persistent store is still down so **SDK2** is denied again.

The persistent store connection is then re-established and Relay writes all in-memory flag data to the store. 
**SDK2** is then able to connect and be served from memory.
```mermaid

sequenceDiagram
participant SDK1
participant SDK2
participant Relay Proxy
participant Persistent Store

SDK1->>Relay Proxy: Streaming request /all
note over Relay Proxy: TTL fresh, serve from memory
Relay Proxy-->>SDK1: Streaming response
note over Relay Proxy: 30 seconds pass
SDK2->>Relay Proxy: Streaming request /all
note over Relay Proxy: TTL expired, read from store
note over Persistent Store: Database goes down
Relay Proxy-xPersistent Store: Get all flags - FAILED
Relay Proxy-->>SDK2: Service Unavailable
note over SDK2: Backoff and retry
SDK2->>Relay Proxy: Streaming request /all
Relay Proxy-xPersistent Store: Get all flags - FAILED
Relay Proxy-->>SDK2: Service Unavailable
note over Persistent Store: Database comes back up
Relay Proxy->>Persistent Store: Store all flags
note over SDK2: Backoff and retry
SDK2->>Relay Proxy: Streaming request /all
note over Relay Proxy: TTL fresh, serve from memory
Relay Proxy-->>SDK2: Streaming response
```

## Example: Persistent Store during LaunchDarkly Outage - Cold Relay

In this example, LaunchDarkly SaaS is down. Additionally, the Relay in this diagram is starting up **during** the 
outage.

This does not apply to Relays that are already running during a LaunchDarkly outage, as they will already be 
initialized - see the next diagram for that scenario.

This diagram demonstrates the relationship between the [`initTimeout`](./configuration.md#file-section-main) 
configuration and persistent store usage. Specifically, the Relay will be unable to serve SDK connections until
the `initTimeout` has elapsed, at which point it will serve from the persistent store.

```mermaid
sequenceDiagram
participant SDK1
participant Relay Proxy
participant Persistent Store
participant LD as LaunchDarkly

Relay Proxy-xLD: Streaming request /all - FAILED
note over LD: LaunchDarkly is down
note over Relay Proxy: Backoff and retry
Relay Proxy-xLD: Streaming request /all - FAILED
SDK1-xRelay Proxy: Streaming request /all - FAILED
note over Relay Proxy: 10 second initTimeout elapses, keep retrying in background
Relay Proxy->>Persistent Store: Get all flags
SDK1->>Relay Proxy: Streaming request /all
note over Relay Proxy: TTL fresh, serve from memory
Relay Proxy-->>SDK1: Streaming response

```


## Example: Persistent Store during LaunchDarkly Outage - Warm Relay

In this example, an instance of Relay was already initialized when LaunchDarkly went down. This diagram shows how
the Relay is able to continue serving new connections.

While there is an outage, the Relay attempts to reconnect to LaunchDarkly on a backoff schedule. Once connected,
it will receive fresh flags and then write them back to the persistent store.

```mermaid
sequenceDiagram
participant SDK1
participant SDK2
participant Relay Proxy
participant Persistent Store
participant LD as LaunchDarkly

Relay Proxy->>LD: Streaming request /all
LD-->>Relay Proxy: Streaming response
Relay Proxy->>Persistent Store: Store all flags
SDK1->>Relay Proxy: Streaming request /all
note over Relay Proxy: TTL fresh, serve from memory
Relay Proxy-->>SDK1: Streaming response
note over LD: LaunchDarkly goes down
note over Relay Proxy: Backoff and retry
Relay Proxy->>LD: Streaming request /all - FAILED
SDK2->>Relay Proxy: Streaming request /all
note over Relay Proxy: TTL fresh, serve from memory
Relay Proxy-->>SDK2: Streaming response
note over Relay Proxy: Backoff and retry
note over LD: LaunchDarkly comes back up
Relay Proxy->>LD: Streaming request /all
LD-->>Relay Proxy: Streaming response
Relay Proxy->>Persistent Store: Store all flags
```
