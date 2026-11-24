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
# With the default local provider this refuses to start: it listens on every
# interface, and `docker run -p 8080:8080` would publish it to the network.
# Give a github provider (deploy/k8s does), or, on your own machine, publish to
# localhost and mount a directory for the projects (plain files: the image has
# no git). It runs as a nonroot user, hence --user to write the mount:
#   mkdir -p out && docker run --user "$(id -u):$(id -g)" -p 127.0.0.1:8080:8080 \
#     -v "$PWD/out:/out" IMAGE serve --transport http --addr :8080 \
#     --templates /templates --out /out --allow-local-on-network
CMD ["serve", "--transport", "http", "--addr", ":8080", "--templates", "/templates"]
