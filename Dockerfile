FROM golang:1.27 AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags "-X main.version=${VERSION}" -o /out/feanor ./cmd/feanor

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/feanor /feanor
EXPOSE 8080
# Kubernetes `args` replace CMD, not ENTRYPOINT, so keep flags out of ENTRYPOINT.
ENTRYPOINT ["/feanor"]
# The image holds no templates: a server serves template packages
# (--packages, a mounted packages file, as deploy/k8s does, or --template-ref),
# and needs a provider other than the default local one, since it
# listens on every interface. On your own machine, a mounted template
# directory and projects directory work too, published to localhost only
# (plain files: the image has no git; nonroot, hence --user for the mounts):
#   mkdir -p out && docker run --user "$(id -u):$(id -g)" -p 127.0.0.1:8080:8080 \
#     -v "$PWD/templates:/templates:ro" -v "$PWD/out:/out" IMAGE serve --transport http --addr :8080 \
#     --templates /templates --out /out --allow-local-on-network
# No trust mode by default: give --trust-policy (verify signatures) or
# --allow-unsigned yourself, as deploy/k8s does, so serving unverified
# packages is always a choice someone made. The packages file is where
# deploy/k8s mounts it; mount yours there, or pass --packages.
CMD ["serve", "--transport", "http", "--addr", ":8080", "--packages", "/etc/feanor/packages/packages.yaml", "--provider", "github"]
