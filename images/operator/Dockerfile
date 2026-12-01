# The operator image (P03 T15; docs/design/operator.md "Identity and image"). Built by Cloud Build
# from the repository root (`images/operator/cloudbuild.yaml`); `podserve init` pins the built image
# by digest in the platform ConfigMap (D10). A static Go binary on distroless. VERSION is the CLI's
# version (the _VERSION build substitution), linked in with -X main.version so the operator reports
# it and the fetch Job's cache marker records it (F3).
#
# Base images by digest: golang:1.26, distroless/static-debian12:nonroot.
FROM golang@sha256:6e59e17a20f13c102e49d82dffab66d41cffe6c266b225d82794328aea859ab5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=${VERSION}" -o /podserve-operator ./cmd/podserve-operator
FROM gcr.io/distroless/static-debian12@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /podserve-operator /podserve-operator
USER nonroot:nonroot
ENTRYPOINT ["/podserve-operator"]
