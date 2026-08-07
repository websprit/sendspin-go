# Multiroom Control API implementation plan

## Outcome

Add a control plane for an Android application without changing the existing
Sendspin player connection at `/sendspin`. A server can own multiple playback
groups; every group has its own audio source and playback runtime, while all
members of one group receive chunks carrying the same server-clock timestamp.

## Compatibility constraints

- Existing clients still connect to `/sendspin` and require no protocol change.
- A client that has never been assigned joins the default group.
- `client_id` is the stable speaker identity; connection state is transient.
- Moving a speaker is atomic from the control plane's perspective. Once the
  move commits, the old group must not enqueue another audio chunk for it.
- The control API never performs encoding or audio reads on an HTTP handler.
- `ServerConfig.Source` and `Server.Group()` remain supported.

## Chosen module boundary

`MultiroomCoordinator` is the deep module and the only writer of topology.
Callers see three operations:

```go
type MultiroomCoordinator interface {
    Snapshot(context.Context) (MultiroomSnapshot, error)
    Apply(context.Context, MultiroomCommand) (MultiroomResult, error)
    Subscribe(context.Context, uint64) (<-chan MultiroomEvent, error)
}
```

The HTTP adapter translates JSON to commands. The Sendspin connection adapter
reports online/offline speakers and asks the coordinator for their assigned
runtime. Persistence stores only desired state; sockets, encoders, buffers and
open audio sources are runtime state and are rebuilt after restart.

Internally, each `GroupRuntime` owns:

- one `Group` and its roles;
- one `AudioSource` plus its descriptive `SourceSpec`;
- playback state and source read error accounting;
- the member set used by the streaming tick.

The server retains one monotonic clock. Sharing a clock does not couple group
content: each runtime reads its own source, but a group's members reuse the same
read and timestamp.

## State and concurrency

Every accepted mutation increments a server-wide `revision`. Snapshots and
events contain that revision. Commands may include `expected_revision`; a stale
value fails with HTTP 409 instead of silently overwriting another controller.

Commands may include `idempotency_key`. The coordinator caches the result of a
bounded number of recent keys so Android retries do not duplicate group
creation or playback commands.

Topology is validated before mutation:

- group IDs and names are non-empty and bounded;
- every referenced group exists;
- one speaker appears in at most one group;
- the default group cannot be deleted;
- deleting a non-empty group requires moving its members in the same topology
  operation first.

The coordinator lock serializes topology commits. Audio ticks take a snapshot
of runtimes and group members, then release the topology lock before reading or
encoding. Moving a live client clears its old codec state, removes it from the
old group, and joins the new group. An empty codec is not streamable, preventing
old-format data from racing the new group's `stream/start` negotiation.

## HTTP and event API

All endpoints are under `/api/v1`:

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/snapshot` | Complete reconnect snapshot |
| `POST` | `/groups` | Create a group |
| `PATCH` | `/groups/{id}` | Rename, change source, or set playback state |
| `DELETE` | `/groups/{id}` | Delete an empty non-default group |
| `PUT` | `/groups/{id}/members` | Idempotently replace one group's members |
| `PUT` | `/topology` | Atomically replace membership across groups |
| `GET` | `/events?after_revision=N` | WebSocket event stream and replay |

Responses include `ETag: "<revision>"`. Mutations accept `If-Match` and
`Idempotency-Key`. Errors use a stable JSON envelope with `code`, `message`, and
the current revision when relevant. If `ServerConfig.ControlToken` is set, the
API requires `Authorization: Bearer <token>`; `/sendspin` is unaffected.

## Source and persistence adapters

`SourceFactory` opens an `AudioSource` from a `SourceSpec`. The library does not
know about files, HTTP, HLS, or ffmpeg. The CLI adapts its existing
`internal/server.NewAudioSource` factory.

`MultiroomStore` loads and saves desired topology. The first implementation is
an atomic JSON-file adapter selected by a CLI flag. With no state path, the
server uses memory-only state. A failed save rejects the mutation so the API
does not report state that cannot survive restart.

## Delivery slices and verification

1. Coordinator contract: tests for create/update/delete, offline assignment,
   topology validation, revisions, conflict detection, idempotency and replay.
2. Runtime integration: tests that same-group clients get identical timestamps,
   different groups read different sources, and a moved client receives no
   subsequent old-group chunk.
3. HTTP adapter: handler tests for JSON, status codes, ETags, auth and WebSocket
   replay/reconnect.
4. CLI/persistence/discovery: config tests, atomic JSON save/load tests and mDNS
   TXT tests for `api=/api/v1`, `api_version=1`, and `server_id`.
5. Regression: targeted packages, `go test ./...`, `go test -race ./pkg/sendspin`
   and a final standards/spec review.

## Explicit non-goals for this change

- User accounts, cloud access and TLS certificate provisioning.
- Queue/catalog browsing and music-service credentials.
- Per-speaker DSP, delay trim, volume normalization or room correction.
- Changing the Sendspin wire protocol or requiring new client firmware.
