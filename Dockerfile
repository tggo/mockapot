# mockapot as a deployed mock: docs/deploy.md
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /mockapot ./cmd/mockapot

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /mockapot /mockapot
# Stubs: mount or COPY into /mocks (mappings/, __files/, specs/, resources.json).
WORKDIR /mocks
EXPOSE 8080
USER nonroot
ENTRYPOINT ["/mockapot", "-addr", "0.0.0.0:8080", "-dir", "/mocks"]
CMD ["-serve"]
