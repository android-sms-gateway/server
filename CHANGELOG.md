# Changelog

All notable changes to this project will be documented in this file.

## [Unreleased]

### New Features

#### Attachment storage

- **External blob store for large inbox attachments** — with `STORAGE__URL` set (`file://<path>` for a directory or `s3://<bucket>` for an S3-compatible bucket), inbox attachment payloads larger than the inline limit are written to the blob store instead of the database; the database keeps a storage key and the payload is streamed from the store on download. `ATTACHMENTS__INLINE_MAX_BYTES` sets the split point (default `0` follows `HTTP__BODY_LIMIT`, default `4194304` bytes); with no blob store configured, larger payloads are rejected with HTTP 413 as before. The background worker gains an `attachment_sweep` task (interval `24h`, grace `24h`) that deletes blobs no longer referenced by any attachment row. Requires migration `20261210000000` (`make db-upgrade`), which makes `inbox_attachments.data` nullable and adds `inbox_attachments.storage_key`.

## [1.54.4] - 2026-12-25

### New Features

#### Webhooks

- **`message:*` webhook event names** — webhook registrations now accept the `message:sent`, `message:delivered`, `message:failed` and `message:cancelled` event names alongside the legacy `sms:*` names. Both families are accepted; registrations made under either name remain valid.

## [1.54.3] - 2026-12-18

### Bug Fixes

- **Push send timeout** — the push timeout now applies to each message individually instead of the whole batch, so one slow recipient no longer times out the other notifications. `FCM__TIMEOUT_SECONDS` sets the per-message limit and is raised to a minimum of 10 seconds (previously 1 second). Messages in a batch are sent concurrently, up to 20 at a time, and tokens rejected as unregistered are blacklisted immediately instead of being retried.

### Maintenance

- **Workflow labels** — the `pr-labels` workflow now also runs on `pull_request` events.

## [1.54.2] - 2026-12-14

### Maintenance

- **Linting** — `lo.ToPtr` call sites replaced with the built-in `new`.
- **Documentation** — clarified that in private mode the private token is required only for new accounts; existing accounts enroll additional devices with their credentials.

## [1.54.1] - 2026-12-10

### Bug Fixes

- **Server-sent event proxy buffering** — `GET /api/mobile/v1/events` now sends `X-Accel-Buffering: no`, asking NGINX-style reverse proxies not to buffer event streams.

## [1.54.0] - 2026-12-01

### New Features

#### Firebase Cloud Messaging

- **Firebase Installation ID push targets** — `POST /api/mobile/v1/device` and `PATCH /api/mobile/v1/device` accept optional `pushTokenType`: `token` for legacy FCM registration tokens or `fid` for Firebase Installation IDs. When `pushToken` is supplied, omitted `pushTokenType` uses `token`. Requires migration `20261127000000` (`make db-upgrade`), which adds `devices.push_token_type`.

## [1.53.0] - 2026-11-27

### New Features

#### Device state

- **Device state and selection** — devices now carry an `Active` or `Disabled` state, returned by `GET /api/3rdparty/v1/devices`. `PATCH /api/3rdparty/v1/devices/{id}` sets the state with the `devices:update` scope. Only `Active` devices are eligible for delivery: explicit sends to a disabled device are rejected and random selection skips them. New devices default to `Active`. Requires migration `20261119000000` (`make db-upgrade`), which adds the `state` column.

## [1.52.8] - 2026-11-24

### Maintenance

- **Pub/Sub transport** — the internal pub/sub layer now uses `go-core-fx/pubsubfx`.

## [1.52.7] - 2026-11-15

### New Features

#### Request throttling

- **API rate limits** — the Swarm deployment applies per-client-IP rate limits and in-flight request caps to the third-party API, upstream and mobile API routes.

#### Message listing

- **Cached message list totals** — `GET /api/3rdparty/v1/messages` reuses cached total counts instead of recomputing them on every request. The cache lifetime is set with `MESSAGES__LIST_COUNT_CACHE_TTL_SECONDS` (default `5` seconds); `0` disables storing totals.

## [1.52.6] - 2026-11-10

### Maintenance

- **Message indexes** — added an index on user, device and deletion time for message lookups, and removed the unused index on unhashed recipients.

## [1.52.5] - 2026-11-07

### Maintenance

- **Worker HTTP server** — the background worker's HTTP wiring now uses Fiber v3.
- **Dependency updates** — go-jose/go-jose upgraded from v4.1.5 to v4.1.8.

## [1.52.4] - 2026-11-05

### Bug Fixes

- **Inbox attachment payloads** — MMS attachments uploaded to `POST /api/mobile/v1/inbox` are stored and served verbatim as the device's opaque encryption envelope, without transforming the payload.

## [1.52.3] - 2026-11-03

### Maintenance

- **Cache sweeping** — cached entries are now evicted periodically by a background sweep.
- **Deployment** — TLS certificates are issued through a CloudFlare cert resolver, and nodes labelled for Traefik are excluded from the application service placement.

## [1.52.1] - 2026-10-28

### Maintenance

- **Linting** — support for golangci-lint v2.15.

## [1.52.0] - 2026-10-23

### New Features

#### Message status

- **`scheduleAt` in message status** — message state responses now report when the message is scheduled for delivery, as an RFC 3339 timestamp. The field is returned only for scheduled messages and is omitted for all others. Returned by `POST /api/3rdparty/v1/messages`, `GET /api/3rdparty/v1/messages`, `GET /api/3rdparty/v1/messages/{id}`, and `DELETE /api/3rdparty/v1/messages/{id}`.

### Bug Fixes

- **Message list pagination** — `GET /api/3rdparty/v1/messages` now applies the `offset` query parameter, which was previously accepted but ignored, so the second and later pages of a listing can be fetched. The `limit` parameter is now capped at 100 (default 50).

## [1.51.1] - 2026-10-21

### Maintenance

- **Dependency updates** — the OpenTelemetry Go SDK and its instrumentation packages were upgraded from v1.44.0 to v1.46.0 (contrib packages v0.69.0 to v0.71.0), together with updates to the Firebase, Fiber, Redis and MySQL driver libraries.

## [1.51.0] - 2026-10-19

### New Features

#### Device encryption keys

- **Device public key and key version** — `POST /api/mobile/v1/device` and `PATCH /api/mobile/v1/device` now accept `publicKey` (base64-encoded RSA public key) and `keyVersion`, and both are returned by `GET /api/mobile/v1/device` and `GET /api/3rdparty/v1/devices`. Sending a new key with a version overwrites the stored key, so devices can rotate keys; clearing a stored key is not supported. Requires migration `20261002000000` (`make db-upgrade`), which adds the `public_key` and `key_version` columns.

#### Phone number validation

- **Phone number length limit raised to 512 characters** — recipients in `phoneNumbers` on send requests are no longer rejected past 128 characters at request validation. The same migration widens `message_recipients.phone_number` to `varchar(512)`; until `make db-upgrade` is run, un-hashed recipients longer than 128 characters (encrypted requests, or requests with phone validation skipped) are still rejected by the database.

## [1.50.0] - 2026-10-16

### New Features

#### Message status

- **`createdAt` in message status** — message state responses now report when the message was created, as an RFC 3339 timestamp. Returned by `POST /api/3rdparty/v1/messages`, `GET /api/3rdparty/v1/messages`, `GET /api/3rdparty/v1/messages/{id}`, and `DELETE /api/3rdparty/v1/messages/{id}`.

### Bug Fixes

- **Clearing a device push token** — `PATCH /api/mobile/v1/device` with `"pushToken": ""` now clears the stored FCM token. Previously the empty value was treated as "no change", so the device kept its old token and continued receiving pushes.

## [1.49.0] - 2026-10-02

### New Features

- **Outgoing MMS** — send requests now accept an `mmsMessage` with an optional subject, an optional text body and a list of attachments, each carrying its MIME type, an optional file name and base64-encoded content. The stored message is returned as `mmsMessage` in status responses when `includeContent=true`. The request shape is provided by `client-go` v1.16.0. Requires migration `20260925000000` (`make db-upgrade`), which widens the `messages.content` column and adds the `Mms` message type.

## [1.49.1] - 2026-10-09

### Bug Fixes

- **Gateway mode validation** — `gateway.mode` now accepts only `public` or `private`; any other value fails at startup with a clear error instead of silently defaulting to public-mode FCM push.

## [1.48.0] - 2026-09-25

### New Features

- **Encrypted inbox ingestion** — Devices can upload batches of encrypted SMS, data SMS, and MMS messages, including attachments, to `POST /api/mobile/v1/inbox`.
- **Inbox listing and attachment access** — API users can filter and paginate `GET /api/3rdparty/v1/inbox` with the `inbox:list` scope, request MMS attachment metadata, and download individual attachments with `inbox:read`.
- **Inbox refresh and retention** — Users can request inbox synchronization with `POST /api/3rdparty/v1/inbox/refresh`, while the background worker removes inbox messages and attachments after the configured `TASKS__INBOX_CLEANUP__MAX_AGE` period, which defaults to 30 days.