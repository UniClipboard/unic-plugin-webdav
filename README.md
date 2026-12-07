# unic-plugin-webdav (`unic.webdav`)

SyncClipboard-compatible WebDAV clipboard sync backend plugin for [UniClipboard (`unic`)](https://github.com/UniClipboard/UniClipboard).

## Features

- **Bidirectional Text & PNG Sync**: Reads and writes the standard SyncClipboard WebDAV layout (`SyncClipboard.json` + `file/<name>`), supporting SyncClipboard v3 JSON on write and both v3 / legacy v2 on read.
- **Low-Latency Adaptive Polling**: Uses HTTP/2 persistent connections, `If-None-Match` ETag conditional requests, lazy `MKCOL` directory creation, and adaptive polling (`500ms` during active 30s windows, falling back to the configured idle interval, with automatic `429`/`503` `Retry-After` backoff).
- **Secure Settings Schema**: Generated from [`config.go`](config.go) into [`settings.schema.json`](settings.schema.json). `password` is `writeOnly`; HTTPS is enforced by default (loopback HTTP allowed for local testing).
- **Live Start & Multi-Instance**: Uses the `object_store` + `external_channels` profile so it can be started live in `unicd` and instantiated multiple times for separate WebDAV accounts.

## Installation

```sh
unic plugin install https://github.com/UniClipboard/unic-plugin-webdav --build --enable
```

Configure the WebDAV URL, optional Basic Auth credentials, and channel name (default `webdav`), then register the local external channel:

```sh
unic device channel-add unic.webdav webdav
```

## Development & Verification

```sh
# Unit tests, schema/manifest parity, and real subprocess RPC E2E (mock WebDAV):
TMPDIR=/private/tmp sh scripts/verify.sh

# Optional live WebDAV E2E (e.g. Jianguoyun / Nextcloud / Alist):
TMPDIR=/private/tmp \
  UNIC_E2E_WEBDAV_ENDPOINT='https://dav.example.com/dav/' \
  UNIC_E2E_WEBDAV_USER='user@example.com' \
  UNIC_E2E_WEBDAV_PASS='app-password' \
  go test -race -v -count=1 -run '^TestLiveWebDAVSubprocessE2E$' ./e2e/process/...
```
