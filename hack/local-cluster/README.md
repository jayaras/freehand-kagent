# Local cluster test

This guide runs the FreeHand harness on kind with the released kagent 1.0.1, Substrate
and gVisor. It uses a scripted model, so you need no API key.

## Cluster and kagent

```bash
export KUBECONFIG=$PWD/.smoke/kubeconfig
kind create cluster --name kagent --image kindest/node:v1.35.0 \
  --config <kagent checkout>/scripts/kind/kind-config.yaml   # enables the feature gates Substrate needs

# The Homebrew kagent CLI does not embed Substrate's chart version, so name it.
printf 'install:\n  kagent: {version: "1.0.1"}\n  substrate: {version: "1.0.0"}\n' > .smoke/kagent-cli.yaml
OPENAI_API_KEY=unused kagent --config .smoke/kagent-cli.yaml install --provider OpenAI
```

## Mock model and agent

`mock-llm.yaml` adds a scripted OpenAI Responses API and a `mock-llm` ModelConfig. Per turn:

| Prompt contains | The model |
| --- | --- |
| `second turn` | reports whether turn 1's output is in the history FreeHand sent |
| `sleep test` | runs `sleep 600`, for cancellation |
| anything else | runs `echo sandbox-proof; uname -srm; id -u; pwd`, then reports the output |

Its log records whether each request carried the Secret's key or kagent's placeholder.

```bash
kubectl apply -f hack/local-cluster/mock-llm.yaml
FREEHAND_IMAGE=<image@sha256:...> SNAPSHOT_LOCATION=s3://ate-snapshots/kagent/ \
  envsubst < examples/freehand-agent.yaml.tmpl | sed 's/default-model-config/mock-llm/' | kubectl apply -f -
kubectl port-forward -n kagent svc/kagent-controller 18083:8083 &
K="kagent --api-url http://localhost:18083 --gateway-url http://localhost:18083 -n kagent"
SID=$($K agent session create --agent freehand -o json | jq -r .session.id)
$K agent invoke --session "$SID" --task "check the sandbox"
$K agent invoke --session "$SID" --task "second turn: do you remember?"
```

Cancel through the A2A gateway with `CancelTask` on
`http://localhost:18083/agents/kagent/freehand`, sending `x-user-id: admin@kagent.dev`.

## A real model

`ollama.yaml` serves a small open model through Ollama's OpenAI-compatible API, which
exercises the `openai-chat` provider path that any self-hosted endpoint uses:

```bash
kubectl apply -f hack/local-cluster/ollama.yaml
kubectl exec -n kagent deploy/ollama -- ollama pull qwen3:1.7b
```

Point the Agent's `modelConfig` at `ollama-qwen`. `qwen3:1.7b` makes real bash tool calls;
`qwen2.5:1.5b` answers questions but writes tool calls out as text instead of making them.

## Unreleased images

To test a local build, run a `kind-registry` container on the kind network. Point the node's
containerd at it with `/etc/containerd/certs.d/localhost:5001/hosts.toml`. Add
`--localhost-registry-replacement=kind-registry:5000` to the `substrate-atelet` release's
`atelet.extraArgs`. Then push the image to `localhost:5001` and use the pushed digest.

## Logs

Actors run inside the worker pod (`kagent-default-*` in `kagent`). A failed turn logs
`FreeHand turn failed` with the provider's reason there.
