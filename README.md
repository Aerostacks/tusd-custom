# tusd-custom

Custom tusd image with zstd support for extracting uploaded mission archives.

## What it does

Extends `tusproject/tusd:latest` with:
- `zstd` for decompressing `.tar.zst` archives
- `jq` for parsing hook event payloads

The `post-finish` hook extracts uploaded tar.zst archives into a sibling directory after upload completes.

## Build & Push

```bash
docker build -t ghcr.io/aerostacks/tusd-custom:latest .
docker push ghcr.io/aerostacks/tusd-custom:latest
```

## Usage

Replace `tusproject/tusd:latest` with `ghcr.io/aerostacks/tusd-custom:latest` in your docker-compose and mount the hooks directory:

```yaml
services:
  tusd_missiondata:
    image: ghcr.io/aerostacks/tusd-custom:latest
    volumes:
      - ./hooks:/srv/tusd-hooks
      - /mnt/data/storage/missiondata:/data/missiondata
    command:
      - -port
      - "7000"
      - -upload-dir
      - /data/missiondata
      - -base-path
      - /
      - -hooks-dir
      - /srv/tusd-hooks
      - -hooks-enabled-events
      - post-finish
```

## Rolling GPS uploads

The separate `gps/` image wraps tusd 2.10.2. It listens on 7000 and reads
`GPS_PROBE_TOKENS` (JSON mapping probe IDs to tokens), `GPS_HOOK_URL`,
`GPS_HOOK_TOKEN` and `GPS_UPLOAD_ROOT`. Put the endpoint behind TLS for remote
probes. Set `Authorization: Bearer <probe token>` and `GPS-Probe` on requests.
The GPS file volume is shared read-only with Hamburger.

Create an empty deferred-length upload and append framed GPS batches with
PATCH. On a successful write, the service passes the stored byte offset to
Hamburger. A `GPS-Ingested-Offset` response header appears only when Hamburger
confirms its database commit through that offset. If an acknowledgment is
lost, the probe can use HEAD to resume, then resend any remaining bytes or
issue an empty PATCH at the stored offset to get a new receipt. A probe
deletes a rolling resource after the final batch is acknowledged. Monitor
abandoned server files from lost creates or probes that never reconnect.
