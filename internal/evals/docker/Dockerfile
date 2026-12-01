# Builds the two documentation-variant images from the repository (build context = repository root).
# Both variants run the same binaries; the harness removes the PiG documentation from the without_docs run's home
# (internal/evals/harness_run.go) and the without_docs prompt loses its documentation section.
# Base images are pinned by digest of the tag written beside it (the multi-platform index), so a rebuilt tag cannot change
# the evaluator. Dependabot's docker ecosystem refreshes each digest; the Go release in the tag is .go-version
# (make compliance rejects any other), so a Go release moves with that pin, not with a digest refresh.
FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS builder
WORKDIR /src
# Build against the repository mount; only the staged binaries persist.
RUN --mount=type=bind,source=.,target=/src,rw \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /opt/pig-evals/pig ./cmd/pig \
    && CGO_ENABLED=0 go build -o /opt/pig-evals/pig-eval-extension ./cmd/pig-eval-extension \
    && CGO_ENABLED=0 go build -o /opt/pig-evals/pig-evals ./cmd/pig-evals

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS evaluator
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tmux coreutils \
    && rm -rf /var/lib/apt/lists/*
COPY --from=builder /opt/pig-evals /opt/pig-evals
# The runner starts as root so it can hold the evaluators. Before prompting the model, the harness starts the agent as
# UID 65532. Keep the runner (judges, fixtures, prompts) root-only so model tools and generated code cannot read it.
RUN chmod 0755 /opt/pig-evals /opt/pig-evals/pig /opt/pig-evals/pig-eval-extension \
    && chmod 0700 /opt/pig-evals/pig-evals \
    && mkdir -p /run/pi-eval-secrets /repo/packages/evals \
    && chmod 0700 /run/pi-eval-secrets
ENV PI_EVAL_PIG=/opt/pig-evals/pig PI_EVAL_EXTENSION=/opt/pig-evals/pig-eval-extension
WORKDIR /repo/packages/evals
ENTRYPOINT ["/opt/pig-evals/pig-evals", "entrypoint"]

FROM evaluator AS without_docs
ENV PI_EVAL_VARIANT=without_docs

FROM evaluator AS with_docs
ENV PI_EVAL_VARIANT=with_docs
