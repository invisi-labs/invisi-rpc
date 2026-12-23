# Invisi RPC

Invisi RPC indexes public Invisi events on EVM chains and serves them through a read-only JSON-RPC API. It provides compact event history, Note Tree roots and membership paths, Credit transitions, registry data and settlement records. Wallets handle discovery, decryption, private storage, signing and proving locally.

[API reference](api.md) · [CLI and operations](cammand.md) · [Changelog](CHANGELOG.md) · [Latest release](https://github.com/invisi-labs/invisi-rpc/releases/latest)

## Compact history

**Breaking change in v1.4.0.** `invisi_getEvents` returns a page of public changes and an explicit coverage interval. Older clients expecting a flat event array must update their response handling. The Note and Credit range methods keep their existing contracts.

- Request up to 1,000,000 consecutive heights in either direction. Without `blockHash`, the first page caps the range at the local `indexedHead`. Coverage above finality can change during a reorganization. Supply the hash of `toBlock` to require that exact endpoint.
- Follow `nextCursor` with the original request. Record only fully processed `covered` intervals, including empty heights. Request any outstanding heights in a new scan. See the [request and response examples](api.md#compact-history).
- The background indexer verifies finality and stores compact data as it writes blocks. Each page reads the local database without an upstream call. `invisi_getStatus` samples live chain heads separately.

**Before upgrading**, stop older writers. Opening a compatible format-4 database upgrades it to format 5. Portable snapshots remain at format 4. See [upgrade and replica configuration](cammand.md#compact-history-upgrade).

## Release downloads

Choose a [release archive](https://github.com/invisi-labs/invisi-rpc/releases/latest) for your OS and architecture. Use the API and CLI references bundled with that release. The server release, the API namespace and the SDK versions in [go.mod](go.mod) are versioned independently.

The [release workflow](.github/workflows/image.yml) builds the CLI and container image from the same stable `vX.Y.Z` tag. Archives use `invisi-rpc_vX.Y.Z_<os>_<arch>` for Linux, macOS (`darwin`) and Windows on `amd64` and `arm64`. Verify the archive against `SHA256SUMS-vX.Y.Z.txt` before extracting it. Linux and macOS use `.tar.gz` and Windows uses `.zip`.

## Initialize and run

Use a release binary or build from source with Go 1.26.1 or later. SQLite is embedded. PostgreSQL deployments require PostgreSQL 16 or later. Each chain needs an EVM RPC endpoint and a matching [deployment catalog](cammand.md#deployment-catalog).

The example assumes a local deployment on chain `31337`, a node at `127.0.0.1:8545` and its catalog at `./deployment.json`. If you downloaded a binary, place it in `./bin` and skip the build.

```sh
go build -o ./bin/invisi-rpc ./cmd
./bin/invisi-rpc init
./bin/invisi-rpc chain add 31337 --rpc http://127.0.0.1:8545
./bin/invisi-rpc chain list
./bin/invisi-rpc run
```

- `init` creates an empty configuration offline and refuses to overwrite it. The data directory defaults to `./invisi-rpc`. Use `--dir` or `INVISI_RPC_DATA_DIR` to keep an existing path. The service does not move data automatically.
- `chain add` copies deployment addresses, runtime hashes and start heights into the configuration. Use `--deployment-file` or `INVISI_RPC_DEPLOYMENT_FILE` to select a different catalog. Subsequent catalog edits leave the saved pins in place.
- `run` checks the upstream chain ID, runtime code and saved checkpoint. Each chain has independent storage and shares the HTTP listener. Chain changes reload while running. Removing a chain preserves its database and snapshots.

Use a deployment with the current Core receipt events and uint128 Credit grant IDs. Format-3 databases and snapshots require a fresh index from a compatible deployment. For bootstrap, obtain the snapshot and expected checksum from a trusted publisher. See [snapshots and bootstrap](cammand.md#snapshots-and-bootstrap).

## Public API and trust

Discover active routes with `GET /v1`. Send JSON-RPC 2.0 requests with positional parameters to `POST /v1/chains/<chainId>`. Call `invisi_getDeployment` and compare the chain ID, addresses, runtime hashes and start heights with the deployment you expect.

Wallets verify roots and relevant chain facts independently. The [trusted Note confirmation](api.md#trusted-note-confirmation) and [restricted read gateway](api.md#restricted-read-gateway) modes rely on this service and its upstream. Native finality has no depth fallback. A pending or missing record cannot establish payment completion or absence.

Keep private keys, detection keys, note openings and proof witnesses on the client. Check receiving keys and signed Broadcaster quotes independently. See [registry trust](api.md#broadcaster-and-receiving-key-trust) and [private recovery](api.md#private-recovery-and-public-encrypted-data).

The backend is public by default. Put production traffic behind HTTPS and, where needed, gateway authentication and identity quotas. The [Nginx example](deploy/nginx.conf.example) includes optional access controls and CORS; gateway keys authorize access and are unrelated to wallet keys. Backend limits are 1 MiB bodies, 20-call batches, 16 MiB batch responses, 8 MiB ranged results, and a default 64 concurrent HTTP requests. Overload returns HTTP 429 with `Retry-After: 1`; back off with jitter. Full limits and transport behavior are in [api.md](api.md#http-routes-and-transport).

## Development

| Directory | Responsibility |
| --- | --- |
| `cmd/main.go` | Process entry point |
| `internal/app`, `internal/config` | CLI, initialization, lifecycle and settings |
| `internal/indexer` | Chain verification, latest canonical blocks, native finality and reorgs |
| `internal/protocol` | Pinned ABI, event normalization and compact encoding |
| `internal/compact` | Page limits, coverage and cursor positions |
| `internal/cryptography`, `internal/merkle` | Poseidon2, public Decaf377 key validation and membership paths |
| `internal/storage`, `internal/snapshot` | SQLite/PostgreSQL and portable bootstrap |
| `internal/rpc` | HTTP public queries and limits |

Core and receiving registry event schemas come from `invisi-sdk-go/protocol/contracts`. Run `go generate ./internal/protocol` to regenerate the Broadcaster Registry schema. Shared settlement fixtures live in the Go SDK's `protocol/settlement` directory. Run `node generate.mjs` there to regenerate them.

```sh
go test ./...
go vet ./...
go build -o ./bin/invisi-rpc ./cmd

# Include PostgreSQL integration and cross-backend snapshots.
TEST_DATABASE_URL='postgres://invisi:local-development-only@127.0.0.1:5432/invisi?sslmode=disable' go test -race ./...

# Include the real local contract lifecycle test on an existing local deployment.
TEST_CHAIN_RPC_URL=http://127.0.0.1:8545 TEST_DATABASE_URL='postgres://invisi:local-development-only@127.0.0.1:5432/invisi?sslmode=disable' go test ./internal/integration
```

The indexer processes finalized history in batches (`indexBatchSize` defaults to 64) and switches to individual blocks near the head. See [catch-up design, benchmarks and validation](performance.md) for configuration, measured results and limits.

SQLite tests run by default. PostgreSQL and EVM tests skip when their environment variables are unset. EVM tests use a local chain (31337) with mock verifiers. They do not exercise real proof verification.

### Local SDK development

The default build resolves the published Go SDK modules from [go.mod](go.mod). For local SDK changes, use an ignored `go.work` file. Verify the release dependencies with the workspace disabled and check that the protocol module has no replacement.

```sh
GOWORK=off go list -m -json github.com/invisi-labs/invisi-sdk-go/protocol
GOWORK=off go test ./...
GOWORK=off go build ./...
```

### Container images

The [Publish release workflow](.github/workflows/image.yml) publishes `linux/amd64` and `linux/arm64` images to `ghcr.io/invisi-labs/invisi-rpc`. Replace `X.Y.Z` with a release version without the leading `v`. Use the published image digest to pin an exact build.

```sh
docker pull ghcr.io/invisi-labs/invisi-rpc:X.Y.Z
docker run --rm ghcr.io/invisi-labs/invisi-rpc:X.Y.Z --help
docker buildx build -t invisi-rpc:local .
```

Mount the catalog read-only at `/deployment.json` and a writable data volume at `/data` for UID/GID 65532. Set `INVISI_RPC_LISTEN=0.0.0.0:8080` inside the container. On a new volume, run `init /data` followed by `chain add ID --dir /data --rpc URL` with the same mounts. The image starts `run` by default. Keep database credentials outside the image.

## Contributing

Submit focused pull requests with relevant tests. Run `go test -race ./...` and `go vet ./...` before submitting. Use synthetic fixtures and redact private information from logs, issues and test data. Preserve third-party licenses and attribution notices. This project is licensed under [Apache-2.0](LICENSE).

## Client-IP request limits

The optional top-level `rateLimit` configuration is shared across RPC, Provenance and Broadcaster:

```json
{
  "rateLimit": {
    "requestsPerMinute": 120,
    "exemptCIDRs": ["192.0.2.8", "2001:db8::/64"],
    "trustedProxyCIDRs": ["192.0.2.10/32", "2001:db8:ffff::/64"]
  }
}
```

RPC enables 120 HTTP requests/minute per client IP by default across all chains; a JSON-RPC batch counts as one HTTP request. The independent global `maxConcurrentRequests` limit remains active. Upgrades from v1.3.7 that explicitly configured zero must set a positive value to enable the frequency bucket.

Omitting `rateLimit` or `requestsPerMinute` keeps the service default; an explicit zero disables the configurable frequency bucket. Exemptions default to an empty list. Literal IPv4/IPv6 addresses and CIDRs are supported, including canonical IPv4-mapped addresses. Invalid entries or rates outside 0–1,000,000 are rejected. At most 256 exemption entries may be configured.

`trustedProxyCIDRs` defaults to empty. Only when the actual TCP peer matches this explicit list does the quota identity use exactly one valid bare IP from `X-Real-IP`. Configure only your Nginx proxy peer addresses; Nginx must overwrite `X-Real-IP` with its restored `$remote_addr` after validating any upstream proxy. `X-Forwarded-For`, `Forwarded` and Cloudflare headers are never parsed by the application. Missing, duplicate, list-valued, zoned or invalid `X-Real-IP` falls back to a dedicated nonexempt proxy-IP bucket, separate from valid visitor identities so a visitor cannot exhaust kubelet probe quota by sharing a node address. Untrusted direct peers always use `RemoteAddr`, ignoring all forwarded headers. Each trust list supports at most 256 IP/CIDR entries; all-address proxy prefixes (`0.0.0.0/0`, `::/0`) are rejected.

Exemptions use only the actual direct non-proxy TCP peer. Trusted proxies never receive exemptions, even if their address overlaps an exemption or the forwarded client matches a Pod CIDR. Keep Gateway/node addresses out of exemptions, and enforce firewall or NetworkPolicy restrictions around trusted proxies and exempt workloads. This process-local quota is not a distributed multi-replica quota.

An exemption skips frequency admission only; it does not grant administrative access or remove any concurrency, queue, request-size, timeout or business-validation bound. Restart RPC/Provenance to load changes to listener-level settings.
