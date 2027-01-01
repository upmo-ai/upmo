# Operations

How to run Upmo on your own servers. Back to the [README](../../README.md).

Environment variables are in [Configuration](../configuration.md).

## Services

- `brain` runs every part of the app in one process.
- `gateway` routes model calls and holds provider credentials. It listens on localhost:8082. It builds each chat request in this order: tools, system, messages. Each attempt writes one ledger row.
- `sandboxd` serves the sandbox port, the egress proxy and the credential injector. It listens on localhost:8083. It runs each sandbox as a Docker container through the engine socket. If the engine does not answer, it uses an in-memory stub (`UPMO_SANDBOX_DRIVER`).

## Embedding settings API

Signed-in members can read `GET /api/settings/embedding`. People with `settings:manage` can request `POST /api/settings/embedding/estimate` and, after step-up, start `PUT /api/settings/embedding`. Starting a change tests the selected account with fixed text before it creates a reindex run; it does not switch the live embedding model.

## Knowledge search context

Add a chat route named `knowledge-distill`, installed or shared with everyone, to let Upmo write a short search context for each new knowledge passage. The person who adds or re-ingests the source pays. Choose a fast model without long reasoning: an answer that takes more than 28 seconds is lost. Upmo writes context for the first 2,000 passages of a source. The rest stay searchable without it.

## Create the first owner

Run `upmo bootstrap --email <email> --name <name>`. It prints a one-time link. Open the link to register the owner's passkey.

## Back up

`upmo backup` writes one archive. It holds:

- a consistent Postgres snapshot
- the artifacts and knowledge volumes
- a manifest

The archive is encrypted by default. The key is sealed by `UPMO_MASTER_KEY`. See [Data at rest](data-at-rest.md).

By default the file is `upmo-backup-<UTC time>.tar.gz` in the current directory, for example `upmo-backup-20261122T093000Z.tar.gz`. To choose another path, use `--out <file>`.

Backup never overwrites a file. If the file exists, the command stops with an error.

The volumes are read from `UPMO_ARTIFACTS_DIR` and `UPMO_KNOWLEDGE_DIR`. If you did not set them and the default directory does not exist, backup skips that volume. If you set a directory and it does not exist, backup stops with an error.

A default archive needs the master key it was sealed with. An archive made with `--passphrase-env <VAR>` needs that passphrase instead of the master key. Sealed database rows still need the master keys they were sealed with.

## Restore

The `--in <file>` flag is required for `upmo restore`. It does 4 things:

1. It verifies the archive.
2. It rehearses the restore in a throwaway database.
3. It replaces the database and both volumes.
4. It checks the audit chain.

If the archive is older than the schema, restore migrates it forward. Run `upmo migrate` only if restore says the forward migration failed after the data was restored.

The worker and `upmo migrate` record a checksum for each migration file they apply. They stop with an error when an applied file has changed, or when the database has no checksum for it. The error names the schema and the file. Before beta, the fix is to rebuild the database.

Restore refuses an archive whose key id is not in the keyring.

Restore writes the volumes to `UPMO_ARTIFACTS_DIR` and `UPMO_KNOWLEDGE_DIR`, or to their defaults. It creates a directory if it is missing.

## Upgrade pgvector

Compose runs Postgres with pgvector 1.0.0. A database made on an older image keeps working on the new image. Its extension stays at the old version until you update it. The update is optional for 1.0.0.

To update the extension:

1. Back up first. See [Back up](#back-up).
2. Connect with `psql` as the database owner.
3. Run `ALTER EXTENSION vector UPDATE;`.
4. Run `SELECT extversion FROM pg_extension WHERE extname = 'vector';`. It returns `1.0.0`.

After the update, do not go back to an older image.

## Rotate keys

After you change `UPMO_MASTER_KEY`, run `upmo keys reseal`. It seals every sealed row again under the current key. It works in batches. You can stop it and run it again.

Add `--dry-run` to see the counts without changing anything. Full steps are in [Data at rest](data-at-rest.md#key-loss-and-retirement).

## Check the version

`GET /version` and `GET /api/version` need no sign-in. They return JSON with:

- `version`
- `commit`
- `build_time`
- `schema_versions`: each schema and its applied migration version
