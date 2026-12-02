# Deployment

## Docker Compose

```bash
cp .env.example .env
docker network create proxy   # once, or reuse your proxy's network
docker compose up -d
```

`docker-compose.yml` builds the image from source: the Go binary is compiled
inside the build stage, so the host needs only Docker.

Two host directories hold all persistent state:

```
./data/          SQLite database
./credentials/   OAuth tokens rotated at runtime
```

Nothing is published to the host. The container joins an external Docker network
so a reverse proxy can reach it by name at `monAI:8080`. To expose it directly
for local use, uncomment the `ports:` block.

The image tag is `monai:latest` because Docker requires lowercase repository
names; the service, container and network alias keep the `monAI` spelling.

## Runtime identity

The container is unprivileged, drops all capabilities, has a read-only root
filesystem and `no-new-privileges`.

It runs as UID/GID 10001 by default, so `./data` and `./credentials` must be
writable by that ID. If they are owned by your login user, set the IDs in `.env`
instead of loosening the directories:

```env
MONAI_UID=1000
MONAI_GID=1000
```

Symptom of a mismatch: the container restarts in a loop with
`store: ping: unable to open database file (14)`, because SQLite cannot create
its file.

The database is created with mode `0600`.

## Reverse proxy

Nginx Proxy Manager, on the same Docker network:

| Field | Value |
|---|---|
| Domain | your hostname |
| Scheme | `http` |
| Forward hostname | `monAI` |
| Forward port | `8080` |
| Block common exploits | on |
| SSL | Let's Encrypt, Force SSL |

Set the network name in `.env` if it is not `proxy`:

```env
MONAI_NETWORK=proxy
```

An access list in the proxy is not a substitute for the API key. The service
enforces its own authentication regardless of what sits in front of it.

## Updating

```bash
git pull
docker compose up -d --build
```

Database migrations run at startup and are additive, so existing rows survive.
`docker compose down` keeps the bind mounts; only `down -v` would discard named
volumes, which this setup does not use.

## Backup

SQLite runs in WAL mode. Use its backup command for a consistent copy:

```bash
docker run --rm -v "$PWD/data":/data -v "$PWD":/backup alpine \
  sh -c 'apk add -q sqlite && sqlite3 /data/monai.db ".backup /backup/monai.db"'
```

Back up `credentials/` too when token rotation is enabled; it holds tokens the
database does not.

## Restore

1. Stop the service.
2. Replace `data/monai.db` and remove any `-wal` / `-shm` files beside it.
3. Start the service; migrations apply automatically.

## Resource use

One process, one SQLite connection, a bounded HTTP connection pool, and a single
event loop that sleeps until the next scheduled check. There is no polling loop
and no background worker per account.

## Health

The image defines a health check against `/api/v1/health`, which needs no
authentication and exposes no account data. `docker compose ps` reports it, and
the same endpoint works for an external monitor:

```json
{ "status": "ok", "database": { "pending_schedules": 6, "pending_notifications": 0 } }
```

## Running on an existing host

If `./data` or `./credentials` already exist and are owned by root from an
earlier container run, and you have no passwordless sudo, move them aside and
recreate them as your own user — but only when they are empty:

```bash
ls -A data credentials            # must print nothing
mv data data.old && mkdir data && rmdir data.old
```

If they contain a database, back it up first, then chown with elevated
permissions, or simply set `MONAI_UID` to their current owner.
