# Stage 1: Build
# The digest is pinned for reproducible builds and bumped by
# .github/workflows/base-update.yml when the 1.26-alpine image changes.
FROM golang:1.26-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS builder
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags="-s -w -X main.Version=${VERSION}" -o /inbox-guard .

# Stage 2: Minimal runtime
FROM scratch
COPY --from=builder /inbox-guard /inbox-guard
# Run as an unprivileged, numeric user; the image has no passwd entry and the
# process needs no writable filesystem.
USER 65534:65534
EXPOSE 3000 9090
ENTRYPOINT ["/inbox-guard"]
