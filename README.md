# kagent-freehand

Run Microsoft's [FreeHand](https://github.com/microsoft/FreeHand) agent harness as a
kagent 1.0.2 agent through a BYO (bring your own) `Harness`.

FreeHand gives a frontier model one `bash` tool and lets it manage its own context.
This image wraps it in kagent's private runtime contract, so a kagent `Agent` can use
FreeHand the way it uses the built-in kagent, Codex and Claude harnesses.

## How it works

The image holds two programs:

- `kagent-freehand`, a Go adapter built on kagent's own harness packages (pinned to
  the `v1.0.2` commit). It serves A2A over gRPC on port 80 and `/readyz` on port
  8081, and stores tasks through the control plane's TaskStore.
- FreeHand, pinned to one commit and installed with a uv-managed CPython on
  Debian bookworm. Substrate's gVisor checkpoint/restore supports bookworm's glibc.
  The build applies one patch, `patches/acp_backpressure.py`. Upstream's ACP server
  disconnects when `session/load` replays more than about 60 tool calls, so FreeHand
  could not continue a long conversation. The patch makes the output queue wait up
  to 5 seconds instead. The build fails if the upstream line changes.

At startup the adapter reads the controller's bootstrap bundle. It translates the
compiled `ADKConfig` into `$FREEHAND_HOME/config.json` and `$FREEHAND_HOME/AGENTS.md`
under `/data/freehand`. Each turn starts `freehand acp` and talks to it over
[ACP v1](https://agentclientprotocol.com/):

| kagent | FreeHand ACP |
| --- | --- |
| First turn of an Actor | `session/new`; the session ID becomes the Actor's continuation |
| Later turns, and turns after a snapshot restore | `session/load` with the saved session ID |
| Prompt text | `session/prompt` |
| Assistant text, tool calls, tool results | `agent_message_chunk`, `tool_call`, final `tool_call_update` |
| Task cancel | `session/cancel`; the adapter reports open tool calls as unfinished |
| End of every turn | the `freehand acp` process exits, and the adapter kills every other process of its user |
| MCP tool bindings | Streamable HTTP `mcpServers` on each session |

The conversation and the workspace (`/data/workspace`) live on the Actor's durable
volume, so they survive snapshot restore and Actor replacement.

## Install

Each release publishes a multi-arch image (`linux/amd64`, `linux/arm64`) to
`ghcr.io/jayaras/kagent-freehand`. kagent admits only images pinned by `sha256`
digest. The [release notes](https://github.com/jayaras/freehand-kagent/releases)
give the digest reference, and the attached `freehand-agent.yaml` has it filled in:

```bash
SNAPSHOT_LOCATION=s3://ate-snapshots/kagent/ envsubst < freehand-agent.yaml | kubectl apply -f -
kagent agent session create --agent freehand -n kagent
```

The manifest creates a `freehand` Harness (`spec.byo`, with the required
`workload.command`) and an `Agent` with an inline template.

## Build

```bash
make test                                   # unit tests; runner tests need FreeHand on PATH or FREEHAND_BIN
make lint                                   # CI's lint, deadcode and vulnerability checks
make push REGISTRY=ghcr.io/<you> TAG=dev    # multi-arch push; prints the digest reference
```

To deploy your own build, render the template with that reference:

```bash
FREEHAND_IMAGE=ghcr.io/<you>/kagent-freehand@sha256:<digest> \
SNAPSHOT_LOCATION=s3://ate-snapshots/kagent/ \
  envsubst < examples/freehand-agent.yaml.tmpl | kubectl apply -f -
```

## Release

CI (`.github/workflows/ci.yml`) lints the code, runs the tests with the race
detector, checks for known vulnerabilities, builds the image, and reruns the tests
inside it. `hack/govulncheck-allow.txt` lists the advisories it accepts, and why. Trivy scans each
built image and, daily, the latest release for fixable HIGH and CRITICAL vulnerabilities. Pushes to `main` publish the `edge` and `sha-*` tags. A `v*` tag
publishes `X.Y.Z` and `X.Y` tags and creates a GitHub release:

```bash
git tag v0.1.0 && git push origin v0.1.0
```

### Upstream releases

The image pins FreeHand to a release commit and the adapter pins kagent's Go module to a
release commit. `hack/bump-upstream.sh` moves one pin, skips prereleases, and prints the tag
it moved to:

- `hack/bump-upstream.sh freehand` moves FreeHand to its newest `vX.Y.Z` release.
- `hack/bump-upstream.sh kagent` moves kagent to the newest patch release in the pinned
  minor, and updates the kagent version in this README and the local cluster guide. A new
  kagent minor needs a matching cluster, so move to it by hand.

`.github/workflows/upstream-bump.yml` runs the script daily and opens one pull request per
release, on a `bump/<upstream>-<tag>` branch. It leaves a release alone once it has a pull
request, so commits you push onto a bump branch stay, and a closed bump stays closed.

The workflow runs as a GitHub App, because pull requests opened with the default
`GITHUB_TOKEN` do not start CI. Install an App on this repository with contents and
pull-requests write access, then set the `BUMP_APP_ID` variable and the
`BUMP_APP_PRIVATE_KEY` secret.

## Model configuration

The AgentTemplate must name a `ModelConfig`. The adapter supports:

| ModelConfig | FreeHand provider |
| --- | --- |
| OpenAI, no `baseUrl` or `apiFormat: responses` | `openai-responses` |
| OpenAI with a `baseUrl`, or `apiFormat: chatCompletions` | `openai-chat` |
| Anthropic | `anthropic` |

The ModelConfig's API key Secret never enters the image. kagent sets
`OPENAI_API_KEY` or `ANTHROPIC_API_KEY` to a placeholder, and Substrate's egress
gateway replaces the auth header in flight. FreeHand trusts the gateway's CA through
`SSL_CERT_FILE`. The adapter turns off FreeHand's WebSocket mode
(`mid_turn_steering: false`) so model calls use HTTPS through the gateway.

## Limits

The adapter refuses to start, with a message naming the problem, when the agent uses:

- Azure OpenAI, Gemini, Bedrock, Ollama or another provider FreeHand does not speak.
- `defaultHeaders` on the ModelConfig. FreeHand cannot send custom headers.
- SSE or stdio MCP servers. ACP sessions take Streamable HTTP servers only.
- `requireApproval` on an MCP binding. FreeHand has no approval step, so kagent
  human-in-the-loop does not apply.
- Subagents or structured output.

An MCP binding that lists `tools` exposes the whole server. kagent's API allows a
harness that cannot filter tools to do this, and the adapter logs a warning.

Other behavior to know:

- The model's bash commands can reach only the destinations the Agent's egress
  policy allows.
- Each turn runs in a new FreeHand process. FreeHand starts every command in its
  own session, so after each turn the adapter kills all other processes running as
  its user. Commands the model leaves running in the background stop at the end of
  the turn.
- A failed turn reaches the user as a generic failure. FreeHand withholds provider
  errors because they can contain secrets. The adapter logs the reason, such as a
  provider's HTTP 401 message, as `freehand turn failed` in the worker pod's log.
- ACP does not report token usage, so kagent's GenAI usage metrics stay empty for
  this harness.
- The adapter does not pass Skills or Agent Plugins to FreeHand yet.

## Local tests

`hack/local-cluster/README.md` runs the agent on a kind cluster with kagent and Substrate.

### Container smoke test

`hack/localbundle` writes a bootstrap bundle so the image starts without a controller:

```bash
DESC=$(go run ./hack/localbundle -data $PWD/.smoke/data -config config.json -card card.json)
docker run --rm -e KAGENT_BOOTSTRAP_JSON="$DESC" -v $PWD/.smoke/data:/data kagent-freehand:dev --check
```

`--check` validates the configuration and the FreeHand installation, writes the
FreeHand settings, and exits. Without it the container serves `/readyz` on 8081.
Turns still need a control plane for the TaskStore.

## License

MIT. See [LICENSE](LICENSE). The image also contains [FreeHand](https://github.com/microsoft/FreeHand), which Microsoft publishes under its own MIT license.
