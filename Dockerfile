##
## Build
##

FROM golang:1.27-bookworm AS build

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY cmd cmd
COPY pkg pkg

RUN go build -o /air2hugo ./cmd/air2hugo
RUN go build -o /dyngo ./cmd/dyngo

##
## Deploy
##

FROM gcr.io/distroless/base-debian12

WORKDIR /

COPY --from=build /air2hugo /air2hugo
COPY --from=build /dyngo /dyngo

EXPOSE 8080

USER nonroot:nonroot

ENTRYPOINT ["/dyngo"]
