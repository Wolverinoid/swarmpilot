FROM golang:1.27 AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/...

FROM gcr.io/distroless/static-debian12 AS manager
COPY --from=build /out/manager /app
HEALTHCHECK --interval=5s CMD ["/app", "healthcheck"]
ENTRYPOINT ["/app"]

# root: the agent talks to the Docker socket
FROM gcr.io/distroless/static-debian12 AS agent
COPY --from=build /out/agent /app
HEALTHCHECK --interval=5s CMD ["/app", "healthcheck"]
ENTRYPOINT ["/app"]
