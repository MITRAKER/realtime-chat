# syntax=docker/dockerfile:1

# Build the frontend before compiling the single static server binary.
FROM node:24-alpine AS frontend
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM golang:1.27-alpine AS build
WORKDIR /src
# Download dependencies first, so this layer is cached until go.mod changes.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /src/web/assets/app ./web/assets/app
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/realtime-chat ./cmd/server

# Run stage: a minimal image with no shell or package manager (less to
# attack), running as an unprivileged user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/realtime-chat /realtime-chat
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/realtime-chat"]
