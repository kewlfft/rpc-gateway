# RPC Gateway

A high-performance RPC gateway that provides failover and health checking for multiple RPC providers.

## Features

- Requests go to the first healthy provider, in config order (or shuffled once at startup with `randomizeProviders`)
- Health checking with automatic failover
- Support for multiple chains
- Configurable timeouts and intervals
- Request bodies are limited to 16 MiB (larger requests get HTTP 413)
- Unknown config keys are rejected at startup

## Configuration

The gateway is configured using a YAML file. Here's an example configuration:

```yaml
port: 3000 # port for RPC gateway

proxies:
  - path: "eth" # directory path for the proxy (e.g. http://localhost:3000/eth)
    timeout: "1s" # health checks, and time for a provider to start responding or stall mid-response
    healthChecks:
      interval: "12s" # how often to do healthchecks
      blockDiffThreshold: 2 # how many blocks behind the max block number to taint
    targets:
      - name: "provider1"
        connection:
          http:
            url: "https://provider1.example.com"
      - name: "provider2"
        connection:
          http:
            url: "https://provider2.example.com"
```

### Configuration Parameters

- `port`: The port on which the RPC gateway will listen
- `proxies`: List of proxy configurations for different chains
  - `path`: The URL path for this proxy (e.g., "eth" for Ethereum)
  - `chainType`: `evm` (default), `solana` or `tron`
  - `timeout`: Health check timeout, and how long a provider may take to start responding (send response headers). Response bodies may stream for as long as needed, but a provider that sends nothing for longer than `timeout` mid-response is cut off
  - `healthChecks`: Health check configuration
    - `interval`: How often to perform health checks (required). Under 10 s, on a chain with irregular block times, set `blockDiffThreshold` to 2 or more: a provider that merely answered first could be taken for lagging
    - `blockDiffThreshold`: Maximum allowed block difference between providers (default 0: one block behind taints)
  - `targets`: List of RPC providers
    - `name`: Provider identifier
    - `connection.http.url`: Provider's HTTP URL
    - `connection.http.headers`: Headers to send with HTTP requests and health checks (optional), e.g. `Authorization`
    - `connection.websocket.url`: Provider's WebSocket URL (`wss://...`); a provider needs at least one of the two URLs

## Health Checking

The gateway performs health checks on each RPC provider:

1. Block number check: Verifies the provider can return the latest block number, and reads its network fingerprint (EVM chain ID, Solana genesis hash, Tron block 0 hash; a Solana WebSocket endpoint, which serves subscriptions only, takes its provider's HTTP one) once, and again when a tainted provider is rechecked or while the path's endpoints disagree on it
2. `eth_call` check: Verifies the provider executes EVM code (SHA-256 precompile), every second cycle

A provider is marked as unhealthy if:
- Any health check fails, or gets no answer within the configured timeout
- Its block number is more than `blockDiffThreshold` behind the highest block of the same check cycle (allowing for blocks produced while the other providers were still answering). With three providers or more, the highest block counts only if another provider is within `blockDiffThreshold` of it: a provider further ahead of all the others (possibly reporting a bogus block) is set aside, neither trusted nor tainted, and the others are judged against the highest block among themselves

A provider marked unhealthy by health checks comes back only after a scheduled check passes once its backoff (30 s, doubling up to 20 min) has elapsed; with no other endpoint of the path in service, the backoff is waived and starts over, and every scheduled check runs. Failed live requests taint for a short time (10–60 s); a request that times out or gets a 5xx or 408 may be at fault itself (a heavy trace), so failover stops after two such failures, only the first provider it fails on is counted, and that provider is tainted once three requests in a row have failed on it that way; connection errors, including no connection within the timeout, taint at once and don't stop the failover, a request the provider refuses (a redirect, a web page, or any other 4xx but 429) fails over without tainting, as it may be malformed or outside that provider's plan, and rate-limited providers (HTTP 429, or nothing but rate-limit errors in an answer of up to 4 KiB), whether limited on a live request or a health check, recover through a probe.

Checks of a path run on a fixed schedule (the second one 10 s after the first, so block rates are known early), keeping all its providers in the same cycle however long each takes to answer. When a provider's WebSocket endpoint is found lagging or on the wrong chain, its open WebSocket sessions are closed with code 1012 (service restart) so clients reconnect to a healthy provider; a lagging one's stay open if no other WebSocket endpoint is in service. Other taints (a failed check, a failed live request, a 429) only steer new connections away: they say nothing about the open sessions, which end by their own ping timeout if the provider is dead. If every provider of a path is tainted at once, which more likely means a problem on the gateway's side, the tainted ones are still tried as a last resort, those that failed a health check last; so are they for a request that every provider in service fails or refuses, unless one took too long to answer, answered with a 5xx or found the request malformed.

All endpoints of a path must report the same network fingerprint. An endpoint off the network reported by a majority of providers (a misconfigured URL, or a testnet such as Solana devnet or Tron Nile) is excluded, with a warning; each provider votes once, however many endpoints it has. If they disagree with no majority, the gateway logs an error listing each endpoint's network and answers 503 for that path until the wrong URL is removed from the config.

## Building

```bash
go build -o rpc-gateway
```

## Running

```bash
./rpc-gateway -config config.yml
```

## License

MIT

```mermaid
sequenceDiagram
Alice->>RPC Gateway: eth_call
loop Healthcheck
    RPC Gateway->>Alchemy: Check health
    RPC Gateway->>Infura: Check health
end
Note right of RPC Gateway: Routes only to healthy targets
loop Configurable Retries
RPC Gateway->>Alchemy: eth_call?
Alchemy-->>RPC Gateway: ERROR
end
Note right of RPC Gateway: RPC Call is rerouted after failing retries
RPC Gateway->>Infura: eth_call?
Infura-->>RPC Gateway: {"result":[...]}
RPC Gateway-->>Alice: {"result":[...]}
```

## Development

Make sure the test pass
```console
go test -v ./...
```

To run the app locally
```console
# Set log level (optional, defaults to "warn")
export LOG_LEVEL=debug  # Available levels: debug, info, warn, error

go run . --config example_config.yml
```