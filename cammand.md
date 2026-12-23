# Invisi RPC command reference

Use `invisi-rpc` to configure chains, run the public indexer and manage snapshots. For JSON-RPC methods such as `invisi_getEvents`, see the [API reference](api.md). To update an existing node, start with [Compact history upgrade](#compact-history-upgrade).

## Build and command tree

Build with Go 1.26.1 or later. Released binaries include SQLite and require neither Go nor a C runtime. PostgreSQL deployments require PostgreSQL 16+. Help and initialization work offline.

```sh
go build -o ./bin/invisi-rpc ./cmd
./bin/invisi-rpc --help
```

```text
invisi-rpc [--dir DATA_DIR] COMMAND
  init [DATA_DIR] [--listen HOST:PORT]
  run [--listen HOST:PORT]
  chain
    add ID --rpc URL [options]
    remove ID
    set-rpc ID --rpc URL
    list
  snapshot
    export [--chain ID] [--output DIRECTORY]
    inspect SNAPSHOT_FILE [--max-bytes BYTES]
  help [COMMAND...]
```

Use `--help` or `-h` at any level. The root and command groups also show help when invoked alone. The CLI has no version flag, signing commands or wallet commands.

## Directory selection and argument parsing

The first applicable setting selects the service directory.

1. Positional `DATA_DIR` on `init`.
2. Last explicit `--dir` or `-dir` flag, including flags on parent commands.
3. `INVISI_RPC_DATA_DIR`.
4. `./invisi-rpc` under the current working directory.

An empty selected value uses `./invisi-rpc`. Relative paths resolve from the working directory. Flags can follow arguments. Use `--` before a positional path starting with `-`.

```sh
# The positional argument selects ./chosen.
./bin/invisi-rpc --dir ./ancestor init ./chosen --dir ./leaf --listen 127.0.0.1:8090
# These three commands read the same configuration.
./bin/invisi-rpc --dir ./chosen chain list
./bin/invisi-rpc chain --dir ./chosen list
./bin/invisi-rpc chain list --dir ./chosen
```

`init` accepts at most one directory. It rejects regular files and paths ending in `.json` regardless of case. There is no configuration import. Chain mutations and `snapshot inspect` require one positional argument each. Other leaf commands accept none. Help and syntax errors leave service state untouched.

## Initialization, listener and shutdown

```sh
./bin/invisi-rpc init ./data --listen 127.0.0.1:8080
./bin/invisi-rpc run --dir ./data
```

`init` creates new directories with mode `0700` and an empty chain list in `config.json` with mode `0600`. It preserves existing directory permissions, refuses to overwrite configuration and generates no wallet keys. Keep the directory private because it can hold upstream and database credentials. The CLI uses `.config.lock` to publish configuration changes atomically.

Both commands prefer `--listen` over a nonempty `INVISI_RPC_LISTEN`. With neither set, `init` saves `127.0.0.1:8080` and `run` uses the saved address. A runtime override lasts for that process only.

Use `host:port` with a numeric port from 1 to 65535. Hosts can be empty, DNS names or IP addresses. Bracket IPv6 addresses, for example `[::1]:8080`. Empty overrides (`--listen ""`), slashes, backslashes, whitespace and control characters fail validation before startup. Binding checks hostname resolution and address availability. Protect externally exposed listeners with access controls.

`run` stays in the foreground and can wait for chains on an empty installation. Press Ctrl-C or send SIGINT or SIGTERM for graceful shutdown. The process cancels workers and closes the listener and databases. There is no `stop` command.

## Chain and snapshot flags

Use a positive decimal `ID` without leading zeros, such as `31337`. Every command accepts `--dir`.

| Command | Option | Default or effect |
| --- | --- | --- |
| `chain add`, `chain set-rpc` | `--rpc URL` | Required HTTP(S) or WS(S) URL with a host. Falls back to `CHAIN_RPC_URL`. |
| `chain add` | `--deployment-file PATH` | `./deployment.json` in the working directory |
| `chain add` | `--database DRIVER` | `sqlite` or `postgres`, default `sqlite` |
| `chain add` | `--database-url URL` | PostgreSQL only. See [environment variables](#environment-variables). |
| `chain add` | `--snapshot FILE` | Optional local snapshot |
| `chain add` | `--snapshot-sha256 HASH` | Requires `--snapshot`. Supply 64 hex digits with an optional `0x` prefix. |
| `chain add` | `--snapshot-max-bytes BYTES` | Maximum decompressed bytes. The default `0` allows unlimited total size. A positive limit must be below MaxInt64. |
| `chain add` | `--snapshot-interval DURATION` | `6h`. Use a nonnegative Go duration or `0s` to disable automatic exports. |
| `snapshot export` | `--chain ID` | Required for multiple configured chains, optional for one |
| `snapshot export` | `--output DIRECTORY` | `DATA_DIR/snapshots` |
| `snapshot inspect` | `--max-bytes BYTES` | Same decompressed limit as `--snapshot-max-bytes` |

### Deployment catalog

Obtain `deployment.json` from the Protocol deployment tooling. `chain add` reads `./deployment.json` in the current working directory by default, independently of `--dir`. Select another path with `--deployment-file` or `INVISI_RPC_DEPLOYMENT_FILE`. The binary has no embedded catalog. A missing file, invalid catalog or unknown chain ID leaves the configuration unchanged.

For an initialized `./data` directory and a catalog containing chain `31337`, run the following from the directory containing `deployment.json`.

```sh
./bin/invisi-rpc --dir ./data chain add 31337 \
  --deployment-file ./deployment.json --rpc http://127.0.0.1:8545
./bin/invisi-rpc --dir ./data chain list
```

A version-1 catalog maps decimal IDs under `chains` to a required `protocol` and optional `name`, `registry` and `broadcasterRegistry`. Each contract entry supplies a distinct nonzero `address`, a nonzero `runtimeCodeHash` (Keccak-256 of deployed runtime bytecode, including library addresses and immutables) and `fromBlock` (creation height).

`chain add` saves these pins in `config.json`. Later catalog edits leave existing chains unchanged. Indexing starts at the earliest configured deployment block. Registry updates commit and roll back with their blocks. Adding or changing registry pins on a populated deployment requires a fresh, reviewed index so earlier registrations are included.

### Manage running chains

```sh
./bin/invisi-rpc --dir ./data chain set-rpc 31337 --rpc http://127.0.0.1:9545
# Remove the configuration and route, keeping the database and snapshots.
./bin/invisi-rpc --dir ./data chain remove 31337
```

- `chain add` rejects duplicate IDs. It prepares storage and finishes any snapshot import before saving configuration. Re-adding a removed chain with the same pins and storage resumes its checkpoint.
- `chain set-rpc` and `chain remove` require a configured ID. The service validates new chains and replacement upstreams independently. A failed replacement leaves the previous connection active while the service retries. Removing a chain stops its workers.
- `chain list` prints saved `id`, `protocol`, `rpcPathV1` and `rpcHost` as JSON. It omits URL credentials, paths and query tokens. `GET /v1` lists active chains, which can differ while validation is pending. Send JSON-RPC requests to `/v1/chains/<chainId>`.

### Service directory and indexing

With SQLite and a snapshot export, the example directory looks like this.

```text
data/
├── config.json
├── chains/31337/protocol.sqlite
└── snapshots/31337/0x<protocol-address>/
    ├── <height>-<block-hash>-<sha256>.snapshot.json.gz
    ├── <snapshot-file>.sha256
    └── latest.json
```

Each chain has its own `chainRpc`, deployment, database, indexing and snapshot settings in `config.json`. Chain settings are reloaded while running; changing `listen` or `maxConcurrentRequests` requires a restart.

`run` validates all configured chains before opening the shared listener. It checks chain identity, deployed code, Protocol version and saved state. An upstream behind the saved checkpoint fails startup. Choose an EVM RPC with the historical state needed at the checkpoint and subsequent heights.

The indexer follows `latest` and reconciles reorganizations. `indexBatchSize` defaults to 64 and accepts 1–128. Set it to 1 for sequential indexing. During catch-up, complete finalized ranges use batched headers, a ranged log query, sequential event and root checks, and one atomic commit. Log-range errors halve the range. Near the head or without batch or native finality support, indexing proceeds block by block. Invalid headers, logs, roots or finality evidence reject the batch without advancing its checkpoint. Successful catch-up steps continue immediately. `pollSeconds` controls idle and retry waits.

## Environment variables

Flags override the process environment. The CLI does not load `.env` files.

| Variable | Option or purpose |
| --- | --- |
| `INVISI_RPC_DATA_DIR` | `--dir` |
| `CHAIN_RPC_URL` | `chain add` and `chain set-rpc` with `--rpc` |
| `INVISI_RPC_DEPLOYMENT_FILE` | `chain add --deployment-file` |
| `INVISI_RPC_DATABASE` | `chain add --database` |
| `INVISI_RPC_DATABASE_URL`, `DATABASE_URL` | `chain add --database-url`, in priority order |
| `INVISI_RPC_LISTEN` | `init --listen` and `run --listen` |
| `INVISI_RPC_COMPACT_CURSOR_KEY` | Optional shared secret for [compact history cursors](#compact-history-upgrade) |
| `INVISI_RPC_SNAPSHOT_INTERVAL` | `chain add --snapshot-interval` |
| `INVISI_RPC_SNAPSHOT` | `chain add --snapshot` |
| `INVISI_RPC_SNAPSHOT_SHA256` | `chain add --snapshot-sha256` |
| `INVISI_RPC_SNAPSHOT_MAX_BYTES` | Import and inspection decompressed size limit |
| `INVISI_RPC_CHAIN` | `snapshot export --chain` |
| `INVISI_RPC_SNAPSHOT_OUTPUT` | `snapshot export --output` |

## Compact history upgrade

**SQLite and PostgreSQL automatically upgrade index format 4 to 5 when the store opens.** New stores start at format 5. The service directory stays in place and [portable snapshots](#snapshots-and-bootstrap) remain at format 4.

1. Drain readers, stop old writers and back up the configuration and database. Opening a store through `run`, `chain add` or `snapshot export` can trigger the upgrade.
2. Start one new process with `run --dir /existing/path`. Allow time for a full pass over local history. The migration checks continuity and rebuilds compact fragments from stored logs in batches of up to 128 whole blocks, targeting 8 MiB of source data. It records format 5 only after checking the original checkpoint.
3. If interrupted, restart the new binary. It rechecks the history and reuses matching fragments. Restore missing source data or rebuild from a trusted source if validation fails. Rolling back to the older binary requires a compatible database backup.
4. Use the same binary and `INVISI_RPC_COMPACT_CURSOR_KEY` on all replicas. Supply a nonzero random 32-byte secret as 64 hex digits without `0x`. An empty value is invalid. With the variable unset, each process generates its own key. A restart or replica change can invalidate cursors. Rotate keys together if a rebuild changes history or fragment boundaries. Resume invalidated scans from verified coverage.
5. [Check compact history readiness](#check-compact-history-readiness) on each replica before routing traffic to it.

### Check compact history readiness

After startup or upstream replacement, the background indexer must verify `latest` and `finalized` and have an accepted finalized anchor on the indexed branch. A fresh or restored node may need to catch up to the native finalized height first. A successful idle poll can advance the anchor. `invisi_getStatus` samples live heads, which can lead local coverage. Calling it cannot enable compact reads.

Query [`invisi_getEvents`](api.md#compact-history) for one known finalized height. Set `fromBlock` and `toBlock` to that height, `direction` to `forward` and `blockHash` to the expected canonical hash. If the height spans pages, follow `nextCursor` until the height is complete. Verify that `covered.from` and `covered.through` match the height and `covered.endHash` matches the hash.

- `-32101` means history is unavailable for the request. Check worker logs, upstream finality support and catch-up progress.
- `-32102` indicates a hash mismatch at the pinned endpoint or an invalid cursor. For `-32104`, investigate the index and the persistent finalized-history conflict flag before resuming.
- Without `blockHash`, the service can shorten the range to its indexed head. A successful read can include unfinalized blocks. Only `covered` establishes progress. Empty `blocks` with valid coverage means the interval had no changes. `covered: null` leaves the interval pending.

## Database selection and chain isolation

SQLite uses one database per chain with WAL, serialized writes and independent readers. To run the local PostgreSQL example with the same [deployment catalog](#deployment-catalog), use a separate directory.

```sh
docker compose up -d postgres
export DATABASE_URL='postgres://invisi:local-development-only@127.0.0.1:5432/invisi?sslmode=disable'
./bin/invisi-rpc init ./data-pg
./bin/invisi-rpc --dir ./data-pg chain add 31337 \
  --rpc http://127.0.0.1:8545 --database postgres
./bin/invisi-rpc --dir ./data-pg run
```

Prefer one PostgreSQL database per chain to isolate backups, rebuilds and load. Set `--database-url` per chain. Shared databases use the same tables and isolate records by chain ID and Protocol address.

## Snapshots and bootstrap

**Snapshot format 4 is portable between SQLite and PostgreSQL.** It contains deployment metadata, contiguous public block batches with original logs, and a checkpoint. The `invisi-core-v1-unified-receipts` source profile and ABI hash identify the expected event formats. Compact fragments and the accepted finality anchor stay local.

### Export and inspect

`run` checks each chain every `snapshotInterval` (default `6h`, disabled with `0s`). It skips empty indexes and unchanged checkpoints since the last automatic export in that process. Export reads a consistent snapshot while indexing continues. It publishes the compressed file and SHA-256 sidecar before `latest.json`. Operators manage retention and distribution.

```sh
# Run on the source node. Export prints the file path.
./bin/invisi-rpc --dir ./data snapshot export --chain 31337

# After transferring the file, validate its structure and inspect its metadata.
./bin/invisi-rpc snapshot inspect /trusted/index.snapshot.json.gz
```

### Restore a fresh node

Obtain the snapshot and expected digest from a trusted publisher. `--snapshot-sha256` checks the entire compressed file. Without an explicit digest, import uses an adjacent `.sha256` file when available. A checksum alone cannot establish that the publisher included every historical event.

```sh
./bin/invisi-rpc init ./new-data
./bin/invisi-rpc --dir ./new-data chain add 31337 \
  --deployment-file ./deployment.json --rpc http://127.0.0.1:8545 \
  --snapshot /trusted/index.snapshot.json.gz \
  --snapshot-sha256 YOUR_TRUSTED_SHA256
./bin/invisi-rpc --dir ./new-data run
```

1. `chain add` checks the snapshot against the selected deployment, source profile and ABI. It rejects discontinuities, invalid footers and corrupt or truncated files. Each JSON record is limited to 64 MiB. There is no total decompressed size limit by default. For untrusted snapshots, set `INVISI_RPC_SNAPSHOT_MAX_BYTES` to a positive value for both inspection and import, or use `snapshot inspect --max-bytes` and `chain add --snapshot-max-bytes`.
2. Import replays the batches locally into an empty store. One transaction rebuilds public trees, nullifiers, Note/Credit projections, registry history and format-5 compact fragments, and saves the checkpoint. Processing time grows with snapshot history. No upstream requests are needed for the import.
3. `run` checks the checkpoint hash and timestamp against the canonical header and verifies current roots against `rootHistory` before serving restored state. If the upstream has pruned required state, use a newer snapshot or an upstream that retains it. Let indexing resume and [verify the finalized anchor](#check-compact-history-readiness).

Failed imports roll back the transaction. If saving configuration fails after a completed import, retry `chain add` with the same snapshot. The CLI reuses a populated target only if its stored data matches the snapshot.

## Upgrades, failures and exit status

Reuse the service directory with `--dir`. The CLI never moves, deletes or resets it automatically. Remove the obsolete `confirmations` field from existing configurations. For incompatible index versions or snapshot profiles, rebuild separately or export a compatible snapshot with the current indexer.

Ordinary reorganizations roll back to an indexed common ancestor. A reorganization at the deployment start requires a reviewed reset. For persistent finalized-history conflicts, follow the [native finality recovery guidance](api.md#canonical-settlement-facts). Preserve the saved anchor for investigation.

Successful commands, help and graceful shutdown exit with status 0. Command failures print to stderr and return a nonzero status, normally 1. Files created before an operational failure may remain for retry.

See [Container images](README.md#container-images) for volumes and image provenance and [Development](README.md#development) for tests and optional PostgreSQL and EVM integration dependencies.
