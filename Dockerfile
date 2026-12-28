FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/app .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates && test "$(id -u nobody)" = 65534 && test "$(id -g nobody)" = 65534
COPY --from=build /out/app /app
COPY LICENSE LICENSE_SCOPE.md NOTICE /usr/share/licenses/tq-em-local/
COPY licenses /usr/share/licenses/tq-em-local
COPY --from=build /usr/local/go/LICENSE /usr/share/licenses/tq-em-local/go-toolchain-LICENSE.txt
COPY --from=build /usr/local/go/PATENTS /usr/share/licenses/tq-em-local/go-toolchain-PATENTS.txt
USER 65534:65534
EXPOSE 9001 8080
ENTRYPOINT ["/app"]
