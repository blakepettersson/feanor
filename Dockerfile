FROM golang:1.27 AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags "-X main.version=${VERSION}" -o /out/feanor ./cmd/feanor

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/feanor /feanor
COPY templates /templates
EXPOSE 8080
# Kubernetes `args` replace CMD, not ENTRYPOINT, so keep flags out of ENTRYPOINT.
ENTRYPOINT ["/feanor"]
CMD ["serve", "--transport", "http", "--addr", ":8080", "--templates", "/templates"]
