FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ \
    ./cmd/tubisoft ./cmd/tubisoft-admin ./cmd/tubisoft-import-sqlite \
    && cp /usr/local/go/LICENSE /out/Go-LICENSE.txt

FROM scratch
COPY --from=build /out/tubisoft /out/tubisoft-admin /out/tubisoft-import-sqlite /
COPY --from=build /out/Go-LICENSE.txt /licenses/Go-LICENSE.txt
COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/
USER 10001:10001
EXPOSE 8080/tcp 30000/tcp 30000/udp 30001/tcp 30002/udp
ENTRYPOINT ["/tubisoft"]
