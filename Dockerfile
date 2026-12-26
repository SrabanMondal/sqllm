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
ENV HOME=/home/nonroot
COPY --chown=nonroot:nonroot demo/california_schools-meta.sqlite demo/
COPY --chown=nonroot:nonroot demo/california_schools-examples.json demo/
COPY --chown=nonroot:nonroot demo/profiles/ /home/nonroot/.sqllm/profiles/
COPY --from=build /out/sqllm .
COPY /demo/california_schools-replay.json demo/
EXPOSE 8080
ENTRYPOINT ["/app/sqllm", "serve", "--profiles", "gemini,openrouter,nvidia", "--examples", "demo/california_schools-examples.json", "--fallback-replay", "demo/california_schools-replay.json", "--trust-proxy", "--addr", "0.0.0.0:8080"]
