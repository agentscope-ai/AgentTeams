# syntax=docker/dockerfile:1

# Build stage: the module pins go 1.26.11; the base is pinned to the same
# patch level so the build never relies on GOTOOLCHAIN auto-fetch.
FROM golang:1.26.11 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/agentteams-service ./cmd/agentteams-service
# U5-2: the supervised task module binary. The kernel supervisor spawns it
# when AGENTTEAMS_SERVICE_TASKFORGE_SUPERVISED=true; the default
# AGENTTEAMS_SERVICE_TASKFORGE_BIN=taskforge resolves to this image path
# via PATH.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/taskforge ./cmd/taskforge
# Migration/import tools ship in the same image for the maintenance window
# (legacy project/room/ACL migration and resource import). They are not
# started by the service entrypoint; operators invoke them explicitly.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/legacy-corpus-merge ./cmd/legacy-corpus-merge
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/project-room-migrate ./cmd/project-room-migrate
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/project-acl-migrate ./cmd/project-acl-migrate
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/agentteams-import ./cmd/agentteams-import

# Runtime stage: static binary, non-root, no shell tooling.
FROM alpine:3.20
RUN apk add --no-cache ca-certificates \
    && adduser -D -u 10001 -h /nonexistent -s /sbin/nologin app
COPY --from=build /out/agentteams-service /usr/local/bin/agentteams-service
COPY --from=build /out/taskforge /usr/local/bin/taskforge
COPY --from=build /out/legacy-corpus-merge /usr/local/bin/legacy-corpus-merge
COPY --from=build /out/project-room-migrate /usr/local/bin/project-room-migrate
COPY --from=build /out/project-acl-migrate /usr/local/bin/project-acl-migrate
COPY --from=build /out/agentteams-import /usr/local/bin/agentteams-import
USER app
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/agentteams-service"]
