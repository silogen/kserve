# SGLang Diffusion Deployment Example

Deploys a diffusion model on [SGLang Diffusion](https://docs.sglang.io/docs/sglang-diffusion)
behind the llm-d router, serving the OpenAI-compatible image endpoints
`POST /v1/images/generations` (text-to-image) and `POST /v1/images/edits`
(image-to-image), plus the video endpoints under `/v1/videos` for video models.

## Overview

Setting `spec.runtime: kserve-llm-sglang-diffusion` layers the SGLang Diffusion
overlay on the SGLang workload template (launching
`sglang serve --model-type diffusion` instead of the SGLang LLM server, with a
startup probe sized for large diffusion weights) and selects a load-only EPP
profile (`active-request-scorer` + `max-score-picker`). Diffusion exposes no
prefix-cache signal, so the text prefix-cache chain does not apply; the router
prefers the least-busy endpoint instead.

The container image comes from the `kserve-llm-sglang-diffusion`
ClusterServingRuntime. Create a namespaced ServingRuntime with the same name,
or set `spec.template.containers[].image`, to use a different SGLang build.

Arguments in `spec.template.containers[].args` of the `main` container are
forwarded to `sglang serve`; see the
[SGLang Diffusion CLI reference](https://docs.sglang.io/docs/sglang-diffusion/api/cli)
for the available flags.

## Limitations

- Single-node deployments only: `spec.worker` and `spec.prefill` are not
  supported for diffusion models.
- `spec.parallelism` is not mapped to SGLang Diffusion flags. Pass the GPU
  layout for the model (`--num-gpus`, `--tp-size`, `--sp-degree`, ...) in the
  container args.
- Base models only: `spec.model.lora` is not supported.
- Image endpoints (`/v1/images/...`) are routed through the scheduler. Other
  endpoints, including `/v1/videos`, reach the workload through the catch-all
  route without endpoint picking. SGLang Diffusion keeps video jobs in the
  process that accepted them, so serve video models with `replicas: 1`:
  with more replicas, polling a job can land on a replica that does not know it.
- Generated media and uploads are written to an `emptyDir` (the container's
  working directory, `/home`) and are lost when the pod restarts. Request
  images with `response_format: b64_json`, or point `--output-path` at a
  mounted volume.
- The served workload speaks plain HTTP, like the SGLang LLM template.
- NVIDIA GPUs are required by the default image.

## Prerequisites

- Kubernetes cluster with NVIDIA GPU nodes
- Model weights accessible via HuggingFace or PVC
- A HuggingFace token secret for gated models

## Examples

### Text-to-Image ([llm-inference-service-sglang-diffusion-t2i-gpu.yaml](llm-inference-service-sglang-diffusion-t2i-gpu.yaml))

Qwen-Image generation over the OpenAI-compatible images endpoint.

**Deployment:**

```bash
kubectl apply -f llm-inference-service-sglang-diffusion-t2i-gpu.yaml
```

**Verification:**

The controller publishes the service's path-based URL in `status.url`; no
gateway IP or port-forward is needed.

```bash
BASE_URL=$(kubectl get llminferenceservice sglang-diffusion-t2i \
  -o jsonpath='{.status.url}')

# Text-to-image (the response carries base64-encoded image data)
curl -s -X POST "${BASE_URL}/v1/images/generations" \
    -H 'Content-Type: application/json' \
    -d '{
        "model": "Qwen/Qwen-Image",
        "prompt": "A watercolor painting of the Golden Gate Bridge",
        "size": "1024x1024",
        "n": 1,
        "response_format": "b64_json"
    }' | jq -r '.data[0].b64_json' | base64 -d > image.png
```
