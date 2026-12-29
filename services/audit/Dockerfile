# Build context: repository root, e.g.
#   docker build -f services/audit/Dockerfile -t expense-platform/audit .
# Base images are pinned by digest; Dependabot proposes updates.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off GOFLAGS=-trimpath
# Dependencies first, so code changes do not invalidate the module cache layer.
COPY libs/platform/go.mod libs/platform/go.sum libs/platform/
COPY services/audit/go.mod services/audit/go.sum services/audit/
RUN --mount=type=cache,target=/root/go/pkg/mod cd services/audit && go mod download && go mod verify
COPY libs/platform/ libs/platform/
COPY services/audit/ services/audit/
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    cd services/audit && go build -ldflags="-s -w" -o /out/audit ./cmd/audit && go build -ldflags="-s -w" -o /out/migrate ./cmd/migrate

# distroless/static: no shell, no package manager, runs as uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/ /usr/local/bin/
USER 65532:65532
EXPOSE 8080 8081 9090
ENTRYPOINT ["/usr/local/bin/audit"]
