FROM --platform=$BUILDPLATFORM golang:1-alpine AS app-builder
ARG TARGETOS TARGETARCH
WORKDIR /go/src/app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags '-s -w' -tags timetzdata -buildvcs=false -o /nirn-proxy .

FROM scratch
COPY --from=app-builder /nirn-proxy /nirn-proxy
# golang:alpine already carries the ca-certificates.
COPY --from=app-builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
EXPOSE 9000
EXPOSE 8080
ENTRYPOINT ["/nirn-proxy"]
