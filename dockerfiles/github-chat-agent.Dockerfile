FROM golang:1.26 AS builder
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/github-chat-agent/ cmd/github-chat-agent/
COPY pkg/githubchatagent/ pkg/githubchatagent/
COPY pkg/identity/identityapi/ pkg/identity/identityapi/
COPY pkg/identity/oidc/ pkg/identity/oidc/
COPY pkg/identity/sdk/ pkg/identity/sdk/
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /github-chat-agent ./cmd/github-chat-agent

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates bash coreutils passwd \
    && apt-get clean
COPY --from=builder /github-chat-agent /usr/local/bin/github-chat-agent
# The Sandbox injects the workload token as a root-owned, mode 0600 file.
USER 0:0
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/github-chat-agent"]
