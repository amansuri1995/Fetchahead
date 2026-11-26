# Multi-stage build: a static binary on a distroless, non-root base image.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=none
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" -o /out/fetchahead ./cmd/fetchahead

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/fetchahead /fetchahead
USER nonroot:nonroot
EXPOSE 7070 7071
ENTRYPOINT ["/fetchahead"]
CMD ["--help"]
