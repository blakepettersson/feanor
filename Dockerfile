FROM golang:1.27 AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags "-X main.version=${VERSION}" -o /out/forge ./cmd/forge

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/forge /forge
COPY templates /templates
EXPOSE 8080
# Kubernetes `args` replace CMD, not ENTRYPOINT, so keep flags out of ENTRYPOINT.
ENTRYPOINT ["/forge"]
CMD ["serve", "--transport", "http", "--addr", ":8080", "--templates", "/templates"]
