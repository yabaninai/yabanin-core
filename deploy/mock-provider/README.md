# Mock chat provider

From this module, run `MOCK_PROVIDER_LOOPBACK=1 go run ./cmd/mock-provider`
for a loopback-only test server. Without the flag it listens on all interfaces. Set
`MOCK_PROVIDER_PORT` to a TCP port or leave it unset to use 8081. The
container starts the same command. The fixture has no authentication.
Keep it on an isolated test network.

`GET /chat-count` returns the number of POST attempts at
`/v1/chat/completions` since this server started. Streaming and rejected
POST bodies count as attempts. Health checks, other methods and reading
the count do not increment it. Compare counts on the same instance.
