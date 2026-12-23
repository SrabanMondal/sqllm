# Stage 1: build
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod .
COPY go.sum .
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/sqllm ./cmd/sqllm

# Stage 2: run
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/sqllm .
COPY /demo/california_schools-replay.json demo/
EXPOSE 8080
ENTRYPOINT ["/app/sqllm", "serve", "--replay", "demo/california_schools-replay.json", "--addr", "0.0.0.0:8080"]
