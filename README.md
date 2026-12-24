# Yabanin Core

![img.png](img.png)

**Website:** <https://yabanin.ai>
**Community:** <https://discord.gg/wDaz4v28x>
Yabanin Core is a self-hosted AI gateway. Connect applications through
OpenAI-compatible or Anthropic-compatible APIs, route requests to model
providers, manage access and budgets, and inspect request logs and usage.

This is a **Developer Preview**. Read the release notes before deploying it
with production traffic. Protocol support and client verification levels are
recorded in the [compatibility matrix](docs/compatibility.md); a feature's
presence in source is not a claim of production readiness.

Preview history is temporary: when the first major version is released, the
`main` branch will be squashed. Do not base durable forks or branches on
individual preview commits; track release tags instead.

## Features

Everything below ships in this self-hosted Apache-2.0 repository - no hosted
plan, metered feature flag, or per-seat upgrade, although hosted gateways
commonly sell comparable capabilities as paid tiers or enterprise add-ons.
Protocol support and client verification levels are recorded in the
[compatibility matrix](docs/compatibility.md); a feature's presence in source
is not a claim of production readiness. The [quickstart](docs/quickstart.md)
stands up a full local stack with a mock provider - no provider account or
paid inference needed.

### One API, verified clients

- **OpenAI-compatible routes**: `/v1/chat/completions` with streaming and
  tool calls, `/v1/completions` (FIM), `/v1/models`, and Batch/Files
  (`/v1/files`, `/v1/batches`).
- **Anthropic-compatible route**: `/v1/messages` with streaming and
  `tool_use`/`tool_result` round-trips - translated to an OpenAI-compatible
  upstream, or forwarded natively to an Anthropic provider.
- **Codex-style route**: `/v1/responses` with custom tool calls, verified
  end-to-end with the real Codex CLI (tools loop, capability errors,
  mid-stream cancel) against a mock upstream.
- **Bring your own provider keys** with [BYOK](docs/byok.md): per-organization
  credentials stored encrypted and masked to the last four characters.

### Routing, resilience and cost control

- **Automatic model routing.** Match prompt complexity to cheap, mid, or
  premium pools through a deterministic easy/medium/hard classifier with an
  optional ML service, balance requests across pool members, keep KV-cache
  session affinity, and override routing per organization. The final model
  choice and its reasons are exposed through `X-Yabanin-Decision`.
  [Task classifier](docs/classifier.md)
- **Retries and fallback.** Retry eligible failures, switch to configured
  fallback models, and use circuit breakers for failing upstreams.
  [Request path](docs/architecture.md)
- **Exact and semantic caching.** Redis exact cache plus an optional
  pgvector semantic layer with per-org privacy modes, streaming replay and
  A/B experiments; semantic reuse needs your embedder and quality
  evaluation. [Caching](docs/cache.md)
- **Shadow mode.** Replay a sampled fraction of real traffic to a candidate
  model and record its actual cost and latency while the client response
  stays byte-for-byte identical. Off by default.
  [Shadow mode](docs/shadow-mode.md)
- **Access and spend controls.** Organization roles, API keys, rate limits,
  credits, and budget caps keep shared model access manageable.
  [Organization setup](docs/organization-setup.md)
- **Usage beyond dollars.** Recorded USD cost, wallet credits, tokens and
  factor-based CO₂e estimates in one organization-scoped report, with
  scenario costs kept separate from recorded spend. The active price catalog
  is versioned with digests and source dates, making cost calculations
  traceable. [Usage and impact accounting](docs/usage-and-impact.md)
- **Usage visibility and offline audits.** Asynchronous request logging with
  history and export, the React dashboard, the admin API and `yb` CLI, and
  an offline spend audit that exports Markdown, JSON or a standalone HTML
  report without a running gateway or provider calls.
  [Offline spend audit](docs/audit.md)

### Programmable guardrails and governance

- **Scriptable policy pipeline.** Compose YAML policies with 20 builtin
  detectors and mutators (national PII across 10 jurisdictions, secrets,
  prompt injection, regex and JSON-schema checks, redaction, reversible
  pseudonymization, model rewrite), scriptable `when` conditions in three
  engines - `expr`, sandboxed `lua`, `starlark` - a `decide` verdict DSL,
  SSRF-guarded external HTTP callouts, and LLM judges through the gateway's
  own upstream pool. Shadow-to-enforce rollout, per-step timeouts,
  fail-closed defaults. [Policy pipeline](docs/pipeline.md)
- **Policy config-as-code.** Git is the source of truth; `yb policies
  reconcile` plans and applies changes and reports drift; versions are
  immutable with atomic activation and rollback. Request-content
  authorization and offline guard packs fail closed, with staged activation
  and rollback. [Policy pipeline](docs/pipeline.md)
- **Agent governance.** Give agents separate identities (`yag_*` keys),
  daily budgets, task token limits, and delegated time-boxed keys.
  [Agent governance](docs/agent-governance.md)
- **Tool and MCP governance.** Allow-listed external MCP servers with
  agent-only access and an audit trail, deny rules for MCP/A2A and
  model-declared tool calls, and a server-side `web_fetch` executor.
  Off by default. [MCP](docs/mcp-gateway.md) -
  [A2A](docs/a2a-gateway.md) - [tool policies](docs/tool-policies.md)
- **Admin SSO.** OpenID Connect Authorization Code flow with PKCE and
  fail-closed user mapping. [OIDC](docs/sso-oidc.md)
- **Signed request records.** Optional Ed25519-signed lineage preserves
  model and region-related claims in a tamper-evident per-org hash chain,
  with verification and export; see also residency packs and the sovereign
  model registry. Signatures verify record integrity, not the physical
  location of inference. [Lineage](docs/lineage.md)
- **Offline operations.** Offline evaluation suites for classifier and guard
  regressions, and an offline bundle for air-gapped installs with artifact
  verification. [Evaluation](docs/evaluation.md) -
  [offline bundle](docs/onprem/offline-bundle.md)

Costs depend on configured prices and recorded usage. The bundled reference
prices have limited coverage and may be outdated. Configure current prices
before relying on cost reports. The mock quickstart makes no paid provider calls.

### Cost, resources and environmental estimates

The dashboard's **Budgets → Units & spend** view keeps five quantities separate:

| Quantity | What it represents |
| --- | --- |
| Recorded cost · USD | Recorded request cost under the configured pricing data |
| What-if cost · USD | A counterfactual scenario, not another charge or guaranteed savings |
| Credits spent | Wallet usage settlements; one credit equals USD 0.01 |
| Tokens used | Recorded input and output tokens, with estimated or missing usage identified |
| Estimated CO₂e · grams | Token usage multiplied by configured model carbon factors |

Carbon factors must be supplied by the operator; the quickstart does not include
a populated emissions catalog. CO₂e is a model-based estimate, not a hardware
measurement. Carbon-cap status is informational, and this view does not measure
water or electricity consumption. Monetary accounting remains USD-based; credits
and tokens are separate units, not foreign-exchange conversion. See the
[calculation and coverage details](docs/usage-and-impact.md).

## Quickstart with Docker Compose

Start the whole local stand — gateway, PostgreSQL, Redis, a mock model
provider, and the dashboard UI — with one Compose stack. No provider account
or paid inference is needed. The mock returns sample responses so you can try
the API, request logging, and the dashboard. Nothing listens on `0.0.0.0`.

You need Docker with Compose v2, Git, Bash, OpenSSL, curl, and Python 3.
On Windows, use WSL2 with Docker integration. Keep localhost ports **3000**
(dashboard), **8082** (gateway), and **8086** (admin API) and Docker subnet
**10.207.0.0/24** available. The first build downloads Go modules and
container images; you do not need Go or Node.js installed on your computer
(see [First-start timing](#first-start-timing)).

### One command

Run from the root of the Core checkout:

```bash
bash scripts/quickstart/demo.sh
```

The command builds this revision, starts the gateway and dashboard, creates
credentials, then verifies four labeled requests in the Seed organization.
Open the printed Requests link and sign in using the password in the printed
private directory. Run the same command again to resume. To connect several
OpenAI-compatible models during setup, pass `--providers /path/to/providers.json`.
See [provider setup and demo scenarios](docs/demo.md). The steps below describe
manual installation.

### 1. Download, configure, and start

```bash
git clone https://github.com/yabaninai/yabanin-core.git
cd yabanin-core

bash scripts/quickstart/init-env.sh

docker compose -f deploy/quickstart/docker-compose.yml \
  --profile mock --profile ui build \
  --build-arg SOURCE_DATE_EPOCH="$(git log -1 --format=%ct)"

docker compose -f deploy/quickstart/docker-compose.yml \
  --profile mock --profile ui up -d --no-build --wait
```

The `mock` profile adds the mock provider; the `ui` profile adds the
containerized dashboard on **http://127.0.0.1:3000**. Omit `--profile ui` for
a leaner stack without the dashboard. Configuration is saved in
`deploy/quickstart/.env`; keep this file with your database between restarts.

### 2. Create your organization and credentials

```bash
bash scripts/quickstart/seed.sh
```

Save the **gateway API key** and **admin password** printed by the command.
They are shown once. The default admin email is `admin@localhost`.

### 3. Send a request

Paste the gateway API key when prompted:

```bash
read -r -s -p "Gateway API key: " YABANIN_API_KEY
printf '\n'

curl --fail-with-body --silent --show-error \
  http://127.0.0.1:8082/v1/chat/completions \
  -H "Authorization: Bearer $YABANIN_API_KEY" \
  -H 'Content-Type: application/json' \
  --data '{"model":"mock-model","stream":false,"messages":[{"role":"user","content":"Hello from Yabanin"}]}'
```

You should receive a chat response with `choices[0].message.content`.
Check model discovery, chat responses, and request logging together:

```bash
bash scripts/quickstart/smoke.sh "$YABANIN_API_KEY"
```

### 4. Open the dashboard

Open **http://127.0.0.1:3000** and sign in with the admin credentials from
step 2 (default email `admin@localhost`). The dashboard container serves the
built UI and proxies `/api` and `/auth` to the admin API on the same origin,
so no local Node.js and no CORS configuration are needed. Port 8086 serves
the admin API itself; it does not serve the dashboard.

The [full quickstart](docs/quickstart.md) covers organization membership,
request history, real providers, and troubleshooting. To iterate on the
dashboard source with hot reload, install Node.js 22 and npm and run in
another terminal:

```bash
npm ci --prefix web/dashboard
npm --prefix web/dashboard run dev -- --host 127.0.0.1
```

Then open **http://127.0.0.1:5173**.

To stop the stack while keeping its database:

```bash
docker compose -f deploy/quickstart/docker-compose.yml \
  --profile mock --profile ui down
```

### First-start timing

With images built once, `up -d --wait` finishes in about ten seconds, and the
`mock-openai` container itself starts in under a second (its health check
polls every two seconds). If the stand appears to hang on the mock, it is
waiting on image transfer or build, not on the service. The first start is
dominated by three things:

- **Image pulls — the largest cost, network-bound.** The builds download the
  pinned `golang` builder image and Alpine, Node, and nginx base images, and
  `up` pulls the pinned PostgreSQL and Redis images; together roughly a
  gigabyte unpacked. On a slow or throttled link to Docker Hub this takes
  minutes and the progress lines sit on `mock-openai` for most of it, which
  is why the mock *looks* like the slow part. Configuring a registry mirror
  is the effective fix.
- **Compilation.** The gateway image downloads all Go modules and compiles
  the whole monorepo (about a minute on a fast machine); the mock image
  compiles its binary. BuildKit layer cache plus the mock's persistent Go
  build cache make later rebuilds take seconds.
- **The dashboard build** runs `npm ci` and the Vite production build (tens
  of seconds).

Restarting later reuses the layer cache and the named database volume, so
`up` returns in seconds.

## Documentation

| Task | Guide |
| --- | --- |
| Understand the request path | [Introduction](docs/intro.md) · [Architecture](docs/architecture.md) |
| Connect an application | [Compatibility](docs/compatibility.md) · [SDKs](docs/clients/sdk-versions.md) |
| Set up access and provider keys | [Organizations](docs/organization-setup.md) · [BYOK](docs/byok.md) |
| Configure routing and policies | [Providers](docs/providers.md) · [Pipeline](docs/pipeline.md) |
| Understand cost, credits, tokens and CO₂e | [Usage and impact accounting](docs/usage-and-impact.md) |
| Inspect a local request log | [Spend audit](docs/audit.md) · [CLI](docs/cli.md) |
| Deploy and operate | [Deployment](docs/deployment-options.md) · [Production runbook](docs/runbooks/production.md) |
| Build and contribute | [Development](docs/DEVELOPMENT.md) · [Contributing](CONTRIBUTING.md) |
| Ask a question or talk to the maintainers | [Discord](https://discord.gg/wDaz4v28x) |

## Build from source

Use the Go version declared in `go.mod`, Git, and make:

```bash
make unified yb
./yb --help
```

`yabanin` runs the server components, migrations, and bootstrap commands.
`yb` provides operator commands. For service configuration and tests, see
[Development](docs/DEVELOPMENT.md).

## Community

Questions, feature ideas and setup help go to the
[Yabanin Discord](https://discord.gg/wDaz4v28x). Bugs are tracked in this
repository's issues.
Do not post suspected vulnerabilities publicly; use the process in
[SECURITY.md](SECURITY.md).

## Security

Keep provider credentials and the generated `.env` file out of Git.
The quickstart is a local demonstration; use deployment-specific secrets and
network settings for production. See [SECURITY.md](SECURITY.md) to report a
vulnerability and the release notes for known issues.

## License

Yabanin Core is licensed under [Apache-2.0](LICENSE), copyright 2026
Dmitry Lakhvich. Commercial use, modification, and redistribution are permitted
under that license. Third-party materials retain their own terms; see
[NOTICE](NOTICE) and [LICENSING.md](LICENSING.md).
The license does not grant rights to the Yabanin trademarks beyond its terms.
