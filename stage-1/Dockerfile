# Build: standard library only, so no module download is needed.
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/dispatch ./cmd/dispatch \
 && mkdir /out/data

# Run: one static binary and a data directory owned by an unprivileged user.
FROM scratch
COPY --from=build /out/dispatch /dispatch
COPY --from=build --chown=65534:65534 /out/data /data
USER 65534:65534
ENV PORT=8080 DATA_DIR=/data
# A volume keeps the journal on the host filesystem, across container restarts.
VOLUME ["/data"]
EXPOSE 8080
ENTRYPOINT ["/dispatch"]
