# Built on the runner's own platform for both: Go compiles for the other one
# without emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
WORKDIR /src
COPY . .
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /out/mcp-chat-gateway .

# The program, and the certificate authorities it checks servers' certificates
# against.
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/mcp-chat-gateway /mcp-chat-gateway

# Any uid will do that can read its configuration.
USER 65532:65532
EXPOSE 8080

# Healthy while it answers, also without the model or a tool server.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --start-interval=1s --retries=3 \
    CMD ["/mcp-chat-gateway", "healthcheck"]
ENTRYPOINT ["/mcp-chat-gateway"]
