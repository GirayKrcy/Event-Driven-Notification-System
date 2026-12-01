FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/server ./cmd/server \
 && CGO_ENABLED=0 go build -o /out/mockprovider ./cmd/mockprovider

FROM alpine:3.20
RUN apk add --no-cache ca-certificates wget
COPY --from=build /out/ /app/
EXPOSE 8080
ENTRYPOINT ["/app/server"]