FROM golang:1.27-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -o /echobackend .

FROM alpine:latest

COPY --from=builder /echobackend /echobackend

EXPOSE 8080
ENTRYPOINT ["/echobackend"]
