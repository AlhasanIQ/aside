FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/AlhasanIQ/aside/internal/hub.Version=${VERSION}" \
    -o /out/aside ./cmd/aside && mkdir -m 700 /out/state

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/aside /usr/local/bin/aside
COPY --from=build --chown=nonroot:nonroot /out/state /state
ENV ASIDE_HOME=/state/hub
VOLUME /state
EXPOSE 7433
ENTRYPOINT ["/usr/local/bin/aside"]
CMD ["serve", "--listen", "0.0.0.0:7433", "--token-file", "/state/token"]
